package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func envLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestLoadConfigDefaultsAndOverrides(t *testing.T) {
	cfg, err := LoadConfig(envLookup(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ListenAddr != ":2525" {
		t.Fatalf("expected :2525, got %q", cfg.ListenAddr)
	}
	if cfg.ListenNetwork != "tcp" {
		t.Fatalf("expected tcp, got %q", cfg.ListenNetwork)
	}
	if cfg.MaxMessageSize != defaultMaxMessageSize {
		t.Fatalf("expected %d, got %d", defaultMaxMessageSize, cfg.MaxMessageSize)
	}
	if cfg.ClientTLSLevel != TLSMay {
		t.Fatalf("expected may without auth, got %q", cfg.ClientTLSLevel)
	}

	authCfg, err := LoadConfig(envLookup(map[string]string{
		"MTP_HOST":          "mail.example.org",
		"MTP_RELAY":         "relay.example.org",
		"MTP_PORT":          "8587",
		"MTP_USER":          "relayuser",
		"MTP_PASS":          "s3cr3t",
		"MTP_INTERFACES":    "localhost",
		"MTP_PROTOCOLS":     "ipv4",
		"MTP_MS_SIZE_LIMIT": "5242880",
		"MTP_RELAY_DOMAINS": "example.org, .sub.example.net",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if authCfg.ClientTLSLevel != TLSEncrypt {
		t.Fatalf("expected encrypt with auth, got %q", authCfg.ClientTLSLevel)
	}
	if authCfg.ListenAddr != "127.0.0.1:2525" || authCfg.ListenNetwork != "tcp4" {
		t.Fatalf("unexpected listen config: %s %s", authCfg.ListenNetwork, authCfg.ListenAddr)
	}
	if authCfg.MaxMessageSize != 5242880 {
		t.Fatalf("expected 5242880, got %d", authCfg.MaxMessageSize)
	}
	if len(authCfg.RelayDomains) != 2 || authCfg.RelayDomains[1] != ".sub.example.net" {
		t.Fatalf("unexpected relay domains: %v", authCfg.RelayDomains)
	}

	smtpsCfg, err := LoadConfig(envLookup(map[string]string{
		"MTP_RELAY": "relay.example.org",
		"MTP_PORT":  "465",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if smtpsCfg.ClientTLSLevel != TLSSMTPS {
		t.Fatalf("expected smtps on port 465, got %q", smtpsCfg.ClientTLSLevel)
	}
}

func TestLoadConfigValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "user without pass",
			env:  map[string]string{"MTP_USER": "onlyuser"},
		},
		{
			name: "pass without user",
			env:  map[string]string{"MTP_PASS": "onlypass"},
		},
		{
			name: "bad listen port",
			env:  map[string]string{"MTP_LISTEN_PORT": "99999"},
		},
		{
			name: "bad relay port",
			env:  map[string]string{"MTP_RELAY": "relay.example.org", "MTP_PORT": "abc"},
		},
		{
			name: "bad size limit",
			env:  map[string]string{"MTP_MS_SIZE_LIMIT": "-1"},
		},
		{
			name: "bad protocol",
			env:  map[string]string{"MTP_PROTOCOLS": "sctp"},
		},
		{
			name: "bad allowed networks",
			env:  map[string]string{"MTP_ALLOWED_NETWORKS": "not-a-cidr"},
		},
		{
			name: "server tls without certs",
			env:  map[string]string{"SMTPD_TLS_SECURITY_LEVEL": "encrypt"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadConfig(envLookup(tc.env)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

type receivedMessage struct {
	from     string
	to       []string
	body     string
	authUsed string
	usedTLS  bool
}

type mockUpstreamOptions struct {
	tlsConfig       *tls.Config
	implicitTLS     bool
	advertiseTLS    bool
	authMechanisms  string
	expectedUser    string
	expectedPass    string
	failFirstCount  int32
	failCode        int
	failMsg         string
	rejectPermanent bool
}

type mockUpstream struct {
	ln       net.Listener
	opts     mockUpstreamOptions
	mu       sync.Mutex
	messages []receivedMessage
	attempts atomic.Int32
}

func startMockUpstream(t *testing.T, opts mockUpstreamOptions) *mockUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock upstream: %v", err)
	}
	m := &mockUpstream{ln: ln, opts: opts}
	go m.serve()
	t.Cleanup(func() {
		_ = ln.Close()
	})
	return m
}

func (m *mockUpstream) hostPort() (string, string) {
	host, port, _ := net.SplitHostPort(m.ln.Addr().String())
	return host, port
}

func (m *mockUpstream) serve() {
	for {
		conn, err := m.ln.Accept()
		if err != nil {
			return
		}
		go m.handle(conn)
	}
}

func (m *mockUpstream) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	attempt := m.attempts.Add(1)

	usedTLS := false
	if m.opts.implicitTLS && m.opts.tlsConfig != nil {
		tlsConn := tls.Server(conn, m.opts.tlsConfig)
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		conn = tlsConn
		usedTLS = true
	}

	tp := textproto.NewConn(conn)
	_ = tp.PrintfLine("220 mock-upstream ESMTP")

	var (
		from     string
		to       []string
		authUsed string
	)

	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		cmd, arg := splitCommand(line)
		switch cmd {
		case "EHLO":
			lines := []string{"250-mock-upstream"}
			if m.opts.advertiseTLS && !usedTLS {
				lines = append(lines, "250-STARTTLS")
			}
			if m.opts.authMechanisms != "" {
				lines = append(lines, "250-AUTH "+m.opts.authMechanisms)
			}
			lines = append(lines, "250 SIZE 10485760")
			_ = tp.PrintfLine("%s", strings.Join(lines, "\r\n"))

		case "STARTTLS":
			_ = tp.PrintfLine("220 Ready to start TLS")
			tlsConn := tls.Server(conn, m.opts.tlsConfig)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			tp = textproto.NewConn(conn)
			usedTLS = true

		case "AUTH":
			fields := strings.Fields(arg)
			if len(fields) == 0 {
				_ = tp.PrintfLine("501 missing mechanism")
				continue
			}
			mech := strings.ToUpper(fields[0])
			switch mech {
			case "PLAIN":
				if len(fields) < 2 {
					_ = tp.PrintfLine("501 missing payload")
					continue
				}
				raw, err := base64.StdEncoding.DecodeString(fields[1])
				if err != nil {
					_ = tp.PrintfLine("535 bad base64")
					continue
				}
				parts := bytes.Split(raw, []byte{0})
				if len(parts) != 3 || string(parts[1]) != m.opts.expectedUser || string(parts[2]) != m.opts.expectedPass {
					_ = tp.PrintfLine("535 5.7.8 Authentication failed")
					continue
				}
				authUsed = "PLAIN"
				_ = tp.PrintfLine("235 2.7.0 Authentication successful")

			case "LOGIN":
				_ = tp.PrintfLine("334 %s", base64.StdEncoding.EncodeToString([]byte("Username:")))
				uLine, err := tp.ReadLine()
				if err != nil {
					return
				}
				uBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(uLine))
				if err != nil {
					_ = tp.PrintfLine("535 bad username")
					continue
				}
				_ = tp.PrintfLine("334 %s", base64.StdEncoding.EncodeToString([]byte("Password:")))
				pLine, err := tp.ReadLine()
				if err != nil {
					return
				}
				pBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pLine))
				if err != nil {
					_ = tp.PrintfLine("535 bad password")
					continue
				}
				if string(uBytes) != m.opts.expectedUser || string(pBytes) != m.opts.expectedPass {
					_ = tp.PrintfLine("535 5.7.8 Authentication failed")
					continue
				}
				authUsed = "LOGIN"
				_ = tp.PrintfLine("235 2.7.0 Authentication successful")

			default:
				_ = tp.PrintfLine("504 unsupported mechanism")
			}

		case "MAIL":
			addr, _, _ := parseMailFrom(arg)
			from = addr
			to = nil
			_ = tp.PrintfLine("250 Ok")

		case "RCPT":
			addr, _ := parseRcptTo(arg)
			to = append(to, addr)
			if m.opts.rejectPermanent {
				_ = tp.PrintfLine("550 5.1.1 User unknown")
				continue
			}
			_ = tp.PrintfLine("250 Ok")

		case "DATA":
			if attempt <= m.opts.failFirstCount {
				_ = tp.PrintfLine("%d %s", m.opts.failCode, m.opts.failMsg)
				continue
			}
			_ = tp.PrintfLine("354 Send data")
			body, err := tp.ReadDotBytes()
			if err != nil {
				return
			}
			m.mu.Lock()
			m.messages = append(m.messages, receivedMessage{
				from:     from,
				to:       append([]string(nil), to...),
				body:     string(body),
				authUsed: authUsed,
				usedTLS:  usedTLS,
			})
			m.mu.Unlock()
			_ = tp.PrintfLine("250 2.0.0 Queued")

		case "QUIT":
			_ = tp.PrintfLine("221 Bye")
			return

		default:
			_ = tp.PrintfLine("500 Unknown command")
		}
	}
}

func makeSelfSignedTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}
}

func startTestRelay(t *testing.T, env map[string]string) (string, *syncBuffer, context.CancelFunc) {
	t.Helper()
	cfg, err := LoadConfig(envLookup(env))
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen relay: %v", err)
	}
	logBuf := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, nil))
	srv := NewServer(cfg, NewUpstreamClient(cfg), logger)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return ln.Addr().String(), logBuf, cancel
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRelayPlaintextDotStuffingAndLogging(t *testing.T) {
	upstream := startMockUpstream(t, mockUpstreamOptions{})
	uHost, uPort := upstream.hostPort()

	relayAddr, logBuf, _ := startTestRelay(t, map[string]string{
		"MTP_HOST":                "relay-test.local",
		"MTP_RELAY":               uHost,
		"MTP_PORT":                uPort,
		"SMTP_TLS_SECURITY_LEVEL": "none",
	})

	conn, err := net.DialTimeout("tcp", relayAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer func() { _ = conn.Close() }()

	tp := textproto.NewConn(conn)
	if _, _, err := tp.ReadResponse(220); err != nil {
		t.Fatalf("expected 220 banner: %v", err)
	}
	if _, err := tp.Cmd("HELO client.local"); err != nil {
		t.Fatalf("HELO cmd: %v", err)
	}
	if _, _, err := tp.ReadResponse(250); err != nil {
		t.Fatalf("HELO resp: %v", err)
	}
	if _, err := tp.Cmd("MAIL FROM: sender@example.com"); err != nil {
		t.Fatalf("MAIL cmd: %v", err)
	}
	if _, _, err := tp.ReadResponse(250); err != nil {
		t.Fatalf("MAIL resp: %v", err)
	}
	if _, err := tp.Cmd("RCPT TO: recipient@example.org"); err != nil {
		t.Fatalf("RCPT cmd: %v", err)
	}
	if _, _, err := tp.ReadResponse(250); err != nil {
		t.Fatalf("RCPT resp: %v", err)
	}
	if _, err := tp.Cmd("DATA"); err != nil {
		t.Fatalf("DATA cmd: %v", err)
	}
	if _, _, err := tp.ReadResponse(354); err != nil {
		t.Fatalf("DATA resp: %v", err)
	}

	rawMsg := "From: sender@example.com\r\n" +
		"Subject: Folded\r\n" +
		" Subject Line\r\n" +
		"\r\n" +
		"Hello body SECRET_BODY_TOKEN\r\n" +
		"..leading-dot\r\n" +
		"...double-dot\r\n" +
		".\r\n"
	if _, err := io.WriteString(conn, rawMsg); err != nil {
		t.Fatalf("write data: %v", err)
	}
	if _, _, err := tp.ReadResponse(250); err != nil {
		t.Fatalf("DATA final resp: %v", err)
	}

	if _, err := tp.Cmd("QUIT"); err != nil {
		t.Fatalf("QUIT cmd: %v", err)
	}
	if _, _, err := tp.ReadResponse(221); err != nil {
		t.Fatalf("QUIT resp: %v", err)
	}

	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if len(upstream.messages) != 1 {
		t.Fatalf("expected 1 message upstream, got %d", len(upstream.messages))
	}
	got := upstream.messages[0]
	if got.from != "sender@example.com" || len(got.to) != 1 || got.to[0] != "recipient@example.org" {
		t.Fatalf("unexpected envelope: from=%q to=%v", got.from, got.to)
	}
	if !strings.Contains(got.body, "\n.leading-dot\n..double-dot\n") {
		t.Fatalf("dot unstuffing/restuffing mismatch, got body:\n%q", got.body)
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "Folded Subject Line") {
		t.Fatalf("expected subject in stdout logs, got: %s", logs)
	}
	if strings.Contains(logs, "SECRET_BODY_TOKEN") {
		t.Fatalf("message body leaked into logs: %s", logs)
	}
}

func TestRelayStartTLSAuthPlainAndLogin(t *testing.T) {
	tlsCfg := makeSelfSignedTLSConfig(t)
	cases := []struct {
		name     string
		mechs    string
		expected string
	}{
		{name: "PLAIN", mechs: "PLAIN LOGIN", expected: "PLAIN"},
		{name: "LOGIN fallback", mechs: "LOGIN", expected: "LOGIN"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := startMockUpstream(t, mockUpstreamOptions{
				tlsConfig:      tlsCfg,
				advertiseTLS:   true,
				authMechanisms: tc.mechs,
				expectedUser:   "smtpuser",
				expectedPass:   "SUPER_SECRET_PASSWORD",
			})
			uHost, uPort := upstream.hostPort()

			relayAddr, logBuf, _ := startTestRelay(t, map[string]string{
				"MTP_HOST":                      "relay-tls.local",
				"MTP_RELAY":                     uHost,
				"MTP_PORT":                      uPort,
				"MTP_USER":                      "smtpuser",
				"MTP_PASS":                      "SUPER_SECRET_PASSWORD",
				"SMTP_TLS_SECURITY_LEVEL":       "encrypt",
				"SMTP_TLS_INSECURE_SKIP_VERIFY": "true",
			})

			err := smtp.SendMail(relayAddr, nil, "app@example.org", []string{"user@example.com"}, []byte("Subject: TLS Auth\r\n\r\nBody\r\n"))
			if err != nil {
				t.Fatalf("SendMail failed: %v", err)
			}

			upstream.mu.Lock()
			defer upstream.mu.Unlock()
			if len(upstream.messages) != 1 {
				t.Fatalf("expected 1 upstream message, got %d", len(upstream.messages))
			}
			got := upstream.messages[0]
			if !got.usedTLS {
				t.Fatalf("expected STARTTLS to be used")
			}
			if got.authUsed != tc.expected {
				t.Fatalf("expected auth %s, got %s", tc.expected, got.authUsed)
			}
			if strings.Contains(logBuf.String(), "SUPER_SECRET_PASSWORD") {
				t.Fatalf("password leaked into logs")
			}
		})
	}
}

func TestRelayImplicitSMTPS(t *testing.T) {
	tlsCfg := makeSelfSignedTLSConfig(t)
	upstream := startMockUpstream(t, mockUpstreamOptions{
		tlsConfig:      tlsCfg,
		implicitTLS:    true,
		authMechanisms: "PLAIN",
		expectedUser:   "smtpsuser",
		expectedPass:   "smtpspass",
	})
	uHost, uPort := upstream.hostPort()

	relayAddr, _, _ := startTestRelay(t, map[string]string{
		"MTP_HOST":                      "relay-smtps.local",
		"MTP_RELAY":                     uHost,
		"MTP_PORT":                      uPort,
		"MTP_USER":                      "smtpsuser",
		"MTP_PASS":                      "smtpspass",
		"SMTP_TLS_SECURITY_LEVEL":       "smtps",
		"SMTP_TLS_INSECURE_SKIP_VERIFY": "true",
	})

	if err := smtp.SendMail(relayAddr, nil, "from@example.org", []string{"to@example.org"}, []byte("Subject: SMTPS\r\n\r\nhi\r\n")); err != nil {
		t.Fatalf("SendMail over smtps failed: %v", err)
	}

	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if len(upstream.messages) != 1 || !upstream.messages[0].usedTLS {
		t.Fatalf("expected 1 implicit TLS message")
	}
}

func TestRelayEncryptFailsClosedWithoutStartTLS(t *testing.T) {
	upstream := startMockUpstream(t, mockUpstreamOptions{
		advertiseTLS:   false,
		authMechanisms: "PLAIN",
		expectedUser:   "u",
		expectedPass:   "p",
	})
	uHost, uPort := upstream.hostPort()

	relayAddr, _, _ := startTestRelay(t, map[string]string{
		"MTP_RELAY":               uHost,
		"MTP_PORT":                uPort,
		"MTP_USER":                "u",
		"MTP_PASS":                "p",
		"SMTP_TLS_SECURITY_LEVEL": "encrypt",
	})

	err := smtp.SendMail(relayAddr, nil, "a@example.org", []string{"b@example.org"}, []byte("Subject: Test\r\n\r\nhi\r\n"))
	if err == nil || !strings.Contains(err.Error(), "451") {
		t.Fatalf("expected 451 STARTTLS error, got: %v", err)
	}
	if upstream.attempts.Load() != 1 {
		t.Fatalf("expected no retry on permanent TLS policy error, got %d attempts", upstream.attempts.Load())
	}
}

func TestRelayTransientRetryAndPermanentNoRetry(t *testing.T) {
	t.Run("retries transient 4xx", func(t *testing.T) {
		upstream := startMockUpstream(t, mockUpstreamOptions{
			failFirstCount: 1,
			failCode:       450,
			failMsg:        "4.2.1 Try again",
		})
		uHost, uPort := upstream.hostPort()

		relayAddr, _, _ := startTestRelay(t, map[string]string{
			"MTP_RELAY":               uHost,
			"MTP_PORT":                uPort,
			"MTP_RETRY_ATTEMPTS":      "2",
			"MTP_RETRY_DELAY":         "10ms",
			"SMTP_TLS_SECURITY_LEVEL": "none",
		})

		if err := smtp.SendMail(relayAddr, nil, "a@example.org", []string{"b@example.org"}, []byte("Subject: Retry\r\n\r\nok\r\n")); err != nil {
			t.Fatalf("expected retry to succeed, got: %v", err)
		}
		if upstream.attempts.Load() != 2 {
			t.Fatalf("expected 2 attempts, got %d", upstream.attempts.Load())
		}
	})

	t.Run("does not retry permanent 5xx", func(t *testing.T) {
		upstream := startMockUpstream(t, mockUpstreamOptions{
			rejectPermanent: true,
		})
		uHost, uPort := upstream.hostPort()

		relayAddr, _, _ := startTestRelay(t, map[string]string{
			"MTP_RELAY":               uHost,
			"MTP_PORT":                uPort,
			"MTP_RETRY_ATTEMPTS":      "3",
			"MTP_RETRY_DELAY":         "10ms",
			"SMTP_TLS_SECURITY_LEVEL": "none",
		})

		err := smtp.SendMail(relayAddr, nil, "a@example.org", []string{"bad@example.org"}, []byte("Subject: Perm\r\n\r\nfail\r\n"))
		if err == nil || !strings.Contains(err.Error(), "550") {
			t.Fatalf("expected 550 error, got: %v", err)
		}
		if upstream.attempts.Load() != 1 {
			t.Fatalf("expected 1 attempt on 550, got %d", upstream.attempts.Load())
		}
	})
}

func TestRelayUnconfiguredReturns451(t *testing.T) {
	relayAddr, _, _ := startTestRelay(t, map[string]string{})
	err := smtp.SendMail(relayAddr, nil, "a@example.org", []string{"b@example.org"}, []byte("Subject: None\r\n\r\nbody\r\n"))
	if err == nil || !strings.Contains(err.Error(), "451") {
		t.Fatalf("expected 451 when MTP_RELAY is unset, got: %v", err)
	}
}

func TestRelaySizeLimitAndRelayDomainsAndClientACL(t *testing.T) {
	t.Run("enforces message size limit in MAIL SIZE and DATA", func(t *testing.T) {
		upstream := startMockUpstream(t, mockUpstreamOptions{})
		uHost, uPort := upstream.hostPort()
		relayAddr, _, _ := startTestRelay(t, map[string]string{
			"MTP_RELAY":               uHost,
			"MTP_PORT":                uPort,
			"MTP_MS_SIZE_LIMIT":       "64",
			"SMTP_TLS_SECURITY_LEVEL": "none",
		})

		conn, err := net.DialTimeout("tcp", relayAddr, 5*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		tp := textproto.NewConn(conn)
		_, _, _ = tp.ReadResponse(220)

		_, _ = tp.Cmd("EHLO client.local")
		_, msg, err := tp.ReadResponse(250)
		if err != nil || !strings.Contains(msg, "SIZE 64") {
			t.Fatalf("expected SIZE 64 in EHLO, got err=%v msg=%q", err, msg)
		}

		_, _ = tp.Cmd("MAIL FROM:<a@example.org> SIZE=128")
		if _, _, err := tp.ReadResponse(552); err != nil {
			t.Fatalf("expected 552 for SIZE=128: %v", err)
		}

		_, _ = tp.Cmd("MAIL FROM:<a@example.org>")
		_, _, _ = tp.ReadResponse(250)
		_, _ = tp.Cmd("RCPT TO:<b@example.org>")
		_, _, _ = tp.ReadResponse(250)
		_, _ = tp.Cmd("DATA")
		_, _, _ = tp.ReadResponse(354)
		_, _ = io.WriteString(conn, "Subject: Big\r\n\r\n"+strings.Repeat("x", 100)+"\r\n.\r\n")
		if _, _, err := tp.ReadResponse(552); err != nil {
			t.Fatalf("expected 552 on oversized DATA: %v", err)
		}

		_, _ = tp.Cmd("NOOP")
		if _, _, err := tp.ReadResponse(250); err != nil {
			t.Fatalf("expected session to stay usable after 552: %v", err)
		}
	})

	t.Run("enforces MTP_RELAY_DOMAINS", func(t *testing.T) {
		upstream := startMockUpstream(t, mockUpstreamOptions{})
		uHost, uPort := upstream.hostPort()
		relayAddr, _, _ := startTestRelay(t, map[string]string{
			"MTP_RELAY":               uHost,
			"MTP_PORT":                uPort,
			"MTP_RELAY_DOMAINS":       "allowed.org, .sub.example.eu",
			"SMTP_TLS_SECURITY_LEVEL": "none",
		})

		if err := smtp.SendMail(relayAddr, nil, "a@example.org", []string{"u@blocked.com"}, []byte("Subject: x\r\n\r\nhi\r\n")); err == nil || !strings.Contains(err.Error(), "554") {
			t.Fatalf("expected 554 for blocked domain, got: %v", err)
		}
		if err := smtp.SendMail(relayAddr, nil, "a@example.org", []string{"u@allowed.org", "v@team.sub.example.eu"}, []byte("Subject: ok\r\n\r\nhi\r\n")); err != nil {
			t.Fatalf("expected allowed domains to succeed, got: %v", err)
		}
	})

	t.Run("rejects client outside MTP_ALLOWED_NETWORKS", func(t *testing.T) {
		relayAddr, _, _ := startTestRelay(t, map[string]string{
			"MTP_ALLOWED_NETWORKS": "10.0.0.0/8",
		})
		conn, err := net.DialTimeout("tcp", relayAddr, 5*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		tp := textproto.NewConn(conn)
		if _, _, err := tp.ReadResponse(554); err != nil {
			t.Fatalf("expected 554 access denied, got: %v", err)
		}
	})
}

func TestRelayMaxConnectionsAndProtocolCommands(t *testing.T) {
	relayAddr, _, _ := startTestRelay(t, map[string]string{
		"MTP_MAX_CONNECTIONS": "1",
	})

	c1, err := net.DialTimeout("tcp", relayAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer func() { _ = c1.Close() }()
	tp1 := textproto.NewConn(c1)
	if _, _, err := tp1.ReadResponse(220); err != nil {
		t.Fatalf("c1 banner: %v", err)
	}

	c2, err := net.DialTimeout("tcp", relayAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer func() { _ = c2.Close() }()
	tp2 := textproto.NewConn(c2)
	if _, _, err := tp2.ReadResponse(421); err != nil {
		t.Fatalf("expected 421 on second connection, got: %v", err)
	}

	_, _ = tp1.Cmd("VRFY admin@example.org")
	if _, _, err := tp1.ReadResponse(252); err != nil {
		t.Fatalf("expected 252 for VRFY: %v", err)
	}

	_, _ = tp1.Cmd("DATA")
	if _, _, err := tp1.ReadResponse(503); err != nil {
		t.Fatalf("expected 503 for DATA before MAIL: %v", err)
	}

	_, _ = tp1.Cmd("MAIL FROM:<>")
	if _, _, err := tp1.ReadResponse(250); err != nil {
		t.Fatalf("expected 250 for empty reverse path: %v", err)
	}

	_, _ = tp1.Cmd("RSET")
	if _, _, err := tp1.ReadResponse(250); err != nil {
		t.Fatalf("expected 250 for RSET: %v", err)
	}

	_, _ = tp1.Cmd("RCPT TO:<user@example.org>")
	if _, _, err := tp1.ReadResponse(503); err != nil {
		t.Fatalf("expected 503 after RSET: %v", err)
	}

	_, _ = tp1.Cmd("QUIT")
	_, _, _ = tp1.ReadResponse(221)
}

func TestReadLineLimitedRejectsOversizedCommand(t *testing.T) {
	r := bufio.NewReader(strings.NewReader(strings.Repeat("A", maxCommandLineBytes+10) + "\r\n"))
	if _, err := readLineLimited(r, maxCommandLineBytes); err != errLineTooLong {
		t.Fatalf("expected errLineTooLong, got: %v", err)
	}
}

func TestFormatBannerSanitizesInjection(t *testing.T) {
	cfg, err := LoadConfig(envLookup(map[string]string{
		"MTP_HOST":   "mail.example.org\r\nINJECTED",
		"MTP_BANNER": "hello\r\n250 fake",
	}))
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if strings.ContainsAny(cfg.Host, "\r\n") || strings.ContainsAny(cfg.Banner, "\r\n") {
		t.Fatalf("CRLF not sanitized: host=%q banner=%q", cfg.Host, cfg.Banner)
	}
	if !strings.HasPrefix(fmt.Sprintf("220 %s", cfg.Banner), "220 hello") {
		t.Fatalf("unexpected banner: %q", cfg.Banner)
	}
}

func TestRelayInboundStartTLSEncrypt(t *testing.T) {
	tlsCfg := makeSelfSignedTLSConfig(t)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsCfg.Certificates[0].Certificate[0]})
	keyDER, err := x509.MarshalECPrivateKey(tlsCfg.Certificates[0].PrivateKey.(*ecdsa.PrivateKey))
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := os.WriteFile(certPath, certPEM, 0600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	upstream := startMockUpstream(t, mockUpstreamOptions{})
	uHost, uPort := upstream.hostPort()

	relayAddr, _, _ := startTestRelay(t, map[string]string{
		"MTP_RELAY":                uHost,
		"MTP_PORT":                 uPort,
		"SMTP_TLS_SECURITY_LEVEL":  "none",
		"SMTPD_TLS_SECURITY_LEVEL": "encrypt",
		"SMTPD_TLS_CERT_FILE":      certPath,
		"SMTPD_TLS_KEY_FILE":       keyPath,
	})

	c, err := smtp.Dial(relayAddr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()

	if err := c.Hello("client.local"); err != nil {
		t.Fatalf("hello: %v", err)
	}
	if err := c.Mail("a@example.org"); err == nil || !strings.Contains(err.Error(), "530") {
		t.Fatalf("expected 530 before STARTTLS, got: %v", err)
	}
	if err := c.StartTLS(&tls.Config{ServerName: "localhost", InsecureSkipVerify: true}); err != nil {
		t.Fatalf("starttls: %v", err)
	}
	if err := c.Mail("a@example.org"); err != nil {
		t.Fatalf("mail after starttls: %v", err)
	}
	if err := c.Rcpt("b@example.org"); err != nil {
		t.Fatalf("rcpt: %v", err)
	}
	wc, err := c.Data()
	if err != nil {
		t.Fatalf("data: %v", err)
	}
	_, _ = io.WriteString(wc, "Subject: Inbound TLS\r\n\r\nencrypted\r\n")
	if err := wc.Close(); err != nil {
		t.Fatalf("close data: %v", err)
	}
	_ = c.Quit()

	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if len(upstream.messages) != 1 {
		t.Fatalf("expected 1 message upstream, got %d", len(upstream.messages))
	}
}
