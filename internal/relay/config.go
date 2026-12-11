// Package relay implements a lightweight non-root SMTP smart-host relay.
package relay

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultListenPort      = "2525"
	defaultRelayPort       = "587"
	defaultMaxMessageSize  = 10 * 1024 * 1024
	defaultTimeout         = 30 * time.Second
	defaultRetryAttempts   = 2
	defaultRetryDelay      = 2 * time.Second
	defaultMaxConnections  = 100
	defaultMaxRecipients   = 100
	defaultAllowedNetworks = "127.0.0.0/8,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fc00::/7"
)

// TLSLevel controls TLS negotiation for SMTP client or server sessions.
type TLSLevel string

const (
	TLSNone    TLSLevel = "none"
	TLSMay     TLSLevel = "may"
	TLSEncrypt TLSLevel = "encrypt"
	TLSSMTPS   TLSLevel = "smtps"
)

// Config holds runtime settings parsed from MTP_* and SMTP_* environment variables.
type Config struct {
	ListenNetwork         string
	ListenAddr            string
	Host                  string
	Banner                string
	RelayHost             string
	RelayPort             string
	RelayUser             string
	RelayPass             string
	RelayDomains          []string
	AllowedNetworks       []netip.Prefix
	MaxMessageSize        int64
	MaxConnections        int
	MaxRecipients         int
	Timeout               time.Duration
	RetryAttempts         int
	RetryDelay            time.Duration
	ClientTLSLevel        TLSLevel
	ClientTLSInsecureSkip bool
	ServerTLSLevel        TLSLevel
	ServerTLSConfig       *tls.Config
	LogFormat             string
}

// LoadConfigFromEnv parses relay configuration using os.LookupEnv.
func LoadConfigFromEnv() (Config, error) {
	return LoadConfig(os.LookupEnv)
}

// LoadConfig parses relay configuration using the provided lookup function.
func LoadConfig(lookup func(string) (string, bool)) (Config, error) {
	get := func(key string) string {
		v, _ := lookup(key)
		return strings.TrimSpace(v)
	}

	host := sanitizeSingleLine(get("MTP_HOST"))
	if host == "" {
		h, err := os.Hostname()
		if err != nil || strings.TrimSpace(h) == "" {
			host = "localhost"
		} else {
			host = sanitizeSingleLine(h)
		}
	}

	banner := sanitizeSingleLine(get("MTP_BANNER"))
	if banner == "" {
		banner = host + " ESMTP"
	}

	listenPort := get("MTP_LISTEN_PORT")
	if listenPort == "" {
		listenPort = defaultListenPort
	}
	if err := validatePort(listenPort); err != nil {
		return Config{}, fmt.Errorf("invalid MTP_LISTEN_PORT: %w", err)
	}

	listenNetwork, err := parseListenNetwork(get("MTP_PROTOCOLS"))
	if err != nil {
		return Config{}, fmt.Errorf("invalid MTP_PROTOCOLS: %w", err)
	}

	listenHost := parseListenInterface(get("MTP_INTERFACES"), listenNetwork)
	listenAddr := net.JoinHostPort(listenHost, listenPort)

	relayHost := sanitizeSingleLine(get("MTP_RELAY"))
	relayPort := get("MTP_PORT")
	if relayHost != "" {
		if relayPort == "" {
			relayPort = defaultRelayPort
		}
		if err := validatePort(relayPort); err != nil {
			return Config{}, fmt.Errorf("invalid MTP_PORT: %w", err)
		}
	} else if relayPort != "" {
		if err := validatePort(relayPort); err != nil {
			return Config{}, fmt.Errorf("invalid MTP_PORT: %w", err)
		}
	}

	relayUser := get("MTP_USER")
	relayPass, _ := lookup("MTP_PASS")
	if (relayUser == "") != (relayPass == "") {
		return Config{}, errors.New("MTP_USER and MTP_PASS must both be set or both be empty")
	}

	maxSize := int64(defaultMaxMessageSize)
	if rawSize := get("MTP_MS_SIZE_LIMIT"); rawSize != "" {
		parsed, err := strconv.ParseInt(rawSize, 10, 64)
		if err != nil || parsed <= 0 {
			return Config{}, fmt.Errorf("invalid MTP_MS_SIZE_LIMIT %q: must be a positive integer", rawSize)
		}
		maxSize = parsed
	}

	maxConns := defaultMaxConnections
	if rawConns := get("MTP_MAX_CONNECTIONS"); rawConns != "" {
		parsed, err := strconv.Atoi(rawConns)
		if err != nil || parsed <= 0 {
			return Config{}, fmt.Errorf("invalid MTP_MAX_CONNECTIONS %q: must be a positive integer", rawConns)
		}
		maxConns = parsed
	}

	maxRecipients := defaultMaxRecipients
	if rawRcpt := get("MTP_MAX_RECIPIENTS"); rawRcpt != "" {
		parsed, err := strconv.Atoi(rawRcpt)
		if err != nil || parsed <= 0 {
			return Config{}, fmt.Errorf("invalid MTP_MAX_RECIPIENTS %q: must be a positive integer", rawRcpt)
		}
		maxRecipients = parsed
	}

	timeout, err := parseDurationOrSeconds(get("MTP_TIMEOUT"), defaultTimeout)
	if err != nil {
		return Config{}, fmt.Errorf("invalid MTP_TIMEOUT: %w", err)
	}

	retryAttempts := defaultRetryAttempts
	if rawAttempts := get("MTP_RETRY_ATTEMPTS"); rawAttempts != "" {
		parsed, err := strconv.Atoi(rawAttempts)
		if err != nil || parsed < 1 {
			return Config{}, fmt.Errorf("invalid MTP_RETRY_ATTEMPTS %q: must be >= 1", rawAttempts)
		}
		retryAttempts = parsed
	}

	retryDelay, err := parseDurationOrSeconds(get("MTP_RETRY_DELAY"), defaultRetryDelay)
	if err != nil {
		return Config{}, fmt.Errorf("invalid MTP_RETRY_DELAY: %w", err)
	}

	rawNetworks := get("MTP_ALLOWED_NETWORKS")
	if rawNetworks == "" {
		rawNetworks = defaultAllowedNetworks
	}
	allowedNetworks, err := parseAllowedNetworks(rawNetworks)
	if err != nil {
		return Config{}, fmt.Errorf("invalid MTP_ALLOWED_NETWORKS: %w", err)
	}

	relayDomains := parseDomainList(get("MTP_RELAY_DOMAINS"))

	clientTLSLevel, err := parseClientTLSLevel(get("SMTP_TLS_SECURITY_LEVEL"), relayPort, relayUser != "")
	if err != nil {
		return Config{}, fmt.Errorf("invalid SMTP_TLS_SECURITY_LEVEL: %w", err)
	}

	insecureSkip, err := parseBool(get("SMTP_TLS_INSECURE_SKIP_VERIFY"))
	if err != nil {
		return Config{}, fmt.Errorf("invalid SMTP_TLS_INSECURE_SKIP_VERIFY: %w", err)
	}

	serverTLSLevel, err := parseServerTLSLevel(get("SMTPD_TLS_SECURITY_LEVEL"))
	if err != nil {
		return Config{}, fmt.Errorf("invalid SMTPD_TLS_SECURITY_LEVEL: %w", err)
	}

	var serverTLSCfg *tls.Config
	if serverTLSLevel != TLSNone {
		certFile := get("SMTPD_TLS_CERT_FILE")
		keyFile := get("SMTPD_TLS_KEY_FILE")
		if certFile == "" || keyFile == "" {
			return Config{}, errors.New("SMTPD_TLS_CERT_FILE and SMTPD_TLS_KEY_FILE are required when SMTPD_TLS_SECURITY_LEVEL is enabled")
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return Config{}, fmt.Errorf("failed to load server TLS certificate: %w", err)
		}
		serverTLSCfg = &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		}
	}

	logFormat := strings.ToLower(get("MTP_LOG_FORMAT"))
	if logFormat == "" {
		logFormat = "json"
	}
	if logFormat != "json" && logFormat != "text" {
		return Config{}, fmt.Errorf("invalid MTP_LOG_FORMAT %q: expected json or text", logFormat)
	}

	return Config{
		ListenNetwork:         listenNetwork,
		ListenAddr:            listenAddr,
		Host:                  host,
		Banner:                banner,
		RelayHost:             relayHost,
		RelayPort:             relayPort,
		RelayUser:             relayUser,
		RelayPass:             relayPass,
		RelayDomains:          relayDomains,
		AllowedNetworks:       allowedNetworks,
		MaxMessageSize:        maxSize,
		MaxConnections:        maxConns,
		MaxRecipients:         maxRecipients,
		Timeout:               timeout,
		RetryAttempts:         retryAttempts,
		RetryDelay:            retryDelay,
		ClientTLSLevel:        clientTLSLevel,
		ClientTLSInsecureSkip: insecureSkip,
		ServerTLSLevel:        serverTLSLevel,
		ServerTLSConfig:       serverTLSCfg,
		LogFormat:             logFormat,
	}, nil
}

func validatePort(raw string) error {
	p, err := strconv.Atoi(raw)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("port %q must be between 1 and 65535", raw)
	}
	return nil
}

func parseListenNetwork(raw string) (string, error) {
	norm := strings.ToLower(strings.ReplaceAll(raw, " ", ""))
	switch norm {
	case "", "all", "ipv4,ipv6", "ipv6,ipv4":
		return "tcp", nil
	case "ipv4":
		return "tcp4", nil
	case "ipv6":
		return "tcp6", nil
	default:
		return "", fmt.Errorf("unsupported value %q", raw)
	}
}

func parseListenInterface(raw string, network string) string {
	switch strings.ToLower(raw) {
	case "", "all", "0.0.0.0", "::":
		if network == "tcp4" {
			return "0.0.0.0"
		}
		if network == "tcp6" {
			return "::"
		}
		return ""
	case "localhost", "loopback-only":
		if network == "tcp6" {
			return "::1"
		}
		return "127.0.0.1"
	default:
		return raw
	}
}

func parseDurationOrSeconds(raw string, fallback time.Duration) (time.Duration, error) {
	if raw == "" {
		return fallback, nil
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0, fmt.Errorf("value %q must be positive", raw)
		}
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("value %q must be a positive duration", raw)
	}
	return d, nil
}

func parseAllowedNetworks(raw string) ([]netip.Prefix, error) {
	tokens := splitList(raw)
	if len(tokens) == 0 {
		return nil, errors.New("at least one network CIDR is required")
	}
	prefixes := make([]netip.Prefix, 0, len(tokens))
	for _, token := range tokens {
		if strings.Contains(token, "/") {
			p, err := netip.ParsePrefix(token)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q: %w", token, err)
			}
			prefixes = append(prefixes, p)
			continue
		}
		addr, err := netip.ParseAddr(token)
		if err != nil {
			return nil, fmt.Errorf("invalid IP %q: %w", token, err)
		}
		addr = addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return prefixes, nil
}

func parseDomainList(raw string) []string {
	tokens := splitList(raw)
	domains := make([]string, 0, len(tokens))
	for _, token := range tokens {
		d := strings.ToLower(strings.TrimSpace(token))
		if d != "" {
			domains = append(domains, d)
		}
	}
	return domains
}

func parseClientTLSLevel(raw string, relayPort string, hasAuth bool) (TLSLevel, error) {
	switch strings.ToLower(raw) {
	case "":
		if relayPort == "465" {
			return TLSSMTPS, nil
		}
		if hasAuth {
			return TLSEncrypt, nil
		}
		return TLSMay, nil
	case "none":
		return TLSNone, nil
	case "may":
		return TLSMay, nil
	case "encrypt", "verify", "secure":
		return TLSEncrypt, nil
	case "smtps":
		return TLSSMTPS, nil
	default:
		return "", fmt.Errorf("unsupported value %q", raw)
	}
}

func parseServerTLSLevel(raw string) (TLSLevel, error) {
	switch strings.ToLower(raw) {
	case "", "none":
		return TLSNone, nil
	case "may":
		return TLSMay, nil
	case "encrypt":
		return TLSEncrypt, nil
	default:
		return "", fmt.Errorf("unsupported value %q", raw)
	}
}

func parseBool(raw string) (bool, error) {
	if raw == "" {
		return false, nil
	}
	return strconv.ParseBool(raw)
}

func splitList(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == ';'
	})
}

func sanitizeSingleLine(s string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 || (r < 0x20 && r != '\t') {
			return ' '
		}
		return r
	}, s)
	return strings.TrimSpace(cleaned)
}
