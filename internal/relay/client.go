package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"
)

// DeliveryError represents an SMTP relay failure with an SMTP status code.
type DeliveryError struct {
	Code      int
	Enhanced  string
	Message   string
	Permanent bool
	Err       error
}

// Error formats the delivery error for logging.
func (e *DeliveryError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("smtp %d %s: %s: %v", e.Code, e.Enhanced, e.Message, e.Err)
	}
	return fmt.Sprintf("smtp %d %s: %s", e.Code, e.Enhanced, e.Message)
}

// Unwrap returns the underlying error.
func (e *DeliveryError) Unwrap() error {
	return e.Err
}

// Forwarder sends accepted messages to an upstream smart-host.
type Forwarder interface {
	Send(ctx context.Context, from string, to []string, data []byte) error
}

// UpstreamClient delivers messages to the configured upstream SMTP smart-host.
type UpstreamClient struct {
	cfg Config
}

// NewUpstreamClient creates an UpstreamClient from cfg.
func NewUpstreamClient(cfg Config) *UpstreamClient {
	return &UpstreamClient{cfg: cfg}
}

// Send forwards a message to the configured upstream relay with bounded retries on transient errors.
func (u *UpstreamClient) Send(ctx context.Context, from string, to []string, data []byte) error {
	if u.cfg.RelayHost == "" {
		return &DeliveryError{
			Code:      451,
			Enhanced:  "4.3.5",
			Message:   "Upstream SMTP relay is not configured",
			Permanent: true,
		}
	}

	var lastErr error
	attempts := u.cfg.RetryAttempts
	if attempts < 1 {
		attempts = 1
	}

	for attempt := 1; attempt <= attempts; attempt++ {
		if ctx.Err() != nil {
			return &DeliveryError{
				Code:     421,
				Enhanced: "4.4.2",
				Message:  "Service shutting down",
				Err:      ctx.Err(),
			}
		}

		err := u.sendOnce(ctx, from, to, data)
		if err == nil {
			return nil
		}
		lastErr = err

		var deliveryErr *DeliveryError
		if errors.As(err, &deliveryErr) && deliveryErr.Permanent {
			return err
		}

		if attempt < attempts {
			timer := time.NewTimer(u.cfg.RetryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return &DeliveryError{
					Code:     421,
					Enhanced: "4.4.2",
					Message:  "Service shutting down",
					Err:      ctx.Err(),
				}
			case <-timer.C:
			}
		}
	}

	return lastErr
}

func (u *UpstreamClient) sendOnce(ctx context.Context, from string, to []string, data []byte) error {
	addr := net.JoinHostPort(u.cfg.RelayHost, u.cfg.RelayPort)
	dialer := &net.Dialer{Timeout: u.cfg.Timeout}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return &DeliveryError{
			Code:     451,
			Enhanced: "4.4.1",
			Message:  "Unable to connect to upstream relay",
			Err:      err,
		}
	}

	deadline := time.Now().Add(u.cfg.Timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = rawConn.SetDeadline(deadline)

	tlsCfg := &tls.Config{
		ServerName:         u.cfg.RelayHost,
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: u.cfg.ClientTLSInsecureSkip,
	}

	conn := rawConn
	tlsActive := false
	if u.cfg.ClientTLSLevel == TLSSMTPS {
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return &DeliveryError{
				Code:     451,
				Enhanced: "4.7.5",
				Message:  "Upstream TLS handshake failed",
				Err:      err,
			}
		}
		conn = tlsConn
		tlsActive = true
	}

	client, err := smtp.NewClient(conn, u.cfg.RelayHost)
	if err != nil {
		_ = conn.Close()
		return classifyUpstreamError(err, "Upstream SMTP greeting failed")
	}
	defer func() {
		_ = client.Close()
	}()

	if err := client.Hello(u.cfg.Host); err != nil {
		return classifyUpstreamError(err, "Upstream EHLO failed")
	}

	if u.cfg.ClientTLSLevel != TLSSMTPS && u.cfg.ClientTLSLevel != TLSNone {
		hasStartTLS, _ := client.Extension("STARTTLS")
		if hasStartTLS {
			if err := client.StartTLS(tlsCfg); err != nil {
				return &DeliveryError{
					Code:     451,
					Enhanced: "4.7.5",
					Message:  "Upstream STARTTLS failed",
					Err:      err,
				}
			}
			tlsActive = true
		} else if u.cfg.ClientTLSLevel == TLSEncrypt {
			return &DeliveryError{
				Code:      451,
				Enhanced:  "4.7.4",
				Message:   "Upstream relay does not support STARTTLS",
				Permanent: true,
			}
		}
	}

	if u.cfg.RelayUser != "" {
		allowUnencrypted := u.cfg.ClientTLSLevel == TLSNone || isLoopbackHost(u.cfg.RelayHost)
		if !tlsActive && !allowUnencrypted {
			return &DeliveryError{
				Code:      451,
				Enhanced:  "4.7.4",
				Message:   "Refusing SMTP authentication over unencrypted connection",
				Permanent: true,
			}
		}
		auth := selectSMTPAuth(client, u.cfg.RelayUser, u.cfg.RelayPass, allowUnencrypted)
		if err := client.Auth(auth); err != nil {
			return classifyUpstreamError(err, "Upstream SMTP authentication failed")
		}
	}

	if err := client.Mail(from); err != nil {
		return classifyUpstreamError(err, "Upstream rejected sender")
	}
	for _, rcpt := range to {
		if err := client.Rcpt(rcpt); err != nil {
			return classifyUpstreamError(err, "Upstream rejected recipient")
		}
	}

	wc, err := client.Data()
	if err != nil {
		return classifyUpstreamError(err, "Upstream rejected DATA")
	}
	if _, err := wc.Write(data); err != nil {
		_ = wc.Close()
		return classifyUpstreamError(err, "Failed writing message body to upstream")
	}
	if err := wc.Close(); err != nil {
		return classifyUpstreamError(err, "Upstream rejected message content")
	}

	_ = client.Quit()
	return nil
}

func classifyUpstreamError(err error, fallback string) error {
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		msg := sanitizeSingleLine(tpErr.Msg)
		if msg == "" {
			msg = fallback
		}
		if tpErr.Code >= 500 && tpErr.Code <= 599 {
			return &DeliveryError{
				Code:      tpErr.Code,
				Enhanced:  defaultEnhancedCode(msg, "5.0.0"),
				Message:   msg,
				Permanent: true,
				Err:       err,
			}
		}
		if tpErr.Code >= 400 && tpErr.Code <= 499 {
			return &DeliveryError{
				Code:     tpErr.Code,
				Enhanced: defaultEnhancedCode(msg, "4.0.0"),
				Message:  msg,
				Err:      err,
			}
		}
	}
	return &DeliveryError{
		Code:     451,
		Enhanced: "4.4.0",
		Message:  fallback,
		Err:      err,
	}
}

func defaultEnhancedCode(msg string, fallback string) string {
	fields := strings.Fields(msg)
	if len(fields) > 0 && isEnhancedStatusCode(fields[0]) {
		return ""
	}
	return fallback
}

func isEnhancedStatusCode(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	if parts[0] != "2" && parts[0] != "4" && parts[0] != "5" {
		return false
	}
	for _, p := range parts[1:] {
		if len(p) == 0 || len(p) > 3 {
			return false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
	}
	return true
}

func selectSMTPAuth(client *smtp.Client, username string, password string, allowUnencrypted bool) smtp.Auth {
	ok, param := client.Extension("AUTH")
	if ok {
		mechs := strings.Fields(strings.ToUpper(param))
		hasPlain := false
		hasLogin := false
		for _, m := range mechs {
			if m == "PLAIN" {
				hasPlain = true
			}
			if m == "LOGIN" {
				hasLogin = true
			}
		}
		if !hasPlain && hasLogin {
			return &loginAuth{
				username:         username,
				password:         password,
				allowUnencrypted: allowUnencrypted,
			}
		}
	}
	return &plainAuth{
		username:         username,
		password:         password,
		allowUnencrypted: allowUnencrypted,
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type plainAuth struct {
	username         string
	password         string
	allowUnencrypted bool
}

func (a *plainAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS && !a.allowUnencrypted {
		return "", nil, errors.New("unencrypted connection")
	}
	resp := []byte("\x00" + a.username + "\x00" + a.password)
	return "PLAIN", resp, nil
}

func (a *plainAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected server challenge for AUTH PLAIN")
	}
	return nil, nil
}

type loginAuth struct {
	username         string
	password         string
	allowUnencrypted bool
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS && !a.allowUnencrypted {
		return "", nil, errors.New("unencrypted connection")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
	switch {
	case strings.Contains(prompt, "username"):
		return []byte(a.username), nil
	case strings.Contains(prompt, "password"):
		return []byte(a.password), nil
	default:
		return nil, fmt.Errorf("unexpected AUTH LOGIN prompt %q", sanitizeSingleLine(string(fromServer)))
	}
}
