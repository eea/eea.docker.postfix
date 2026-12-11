package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxCommandLineBytes = 4096
	maxDataLineBytes    = 100000
	maxBadCommands      = 20
	maxSubjectRunes     = 256
	drainExtraBytes     = 1024 * 1024
)

var (
	errLineTooLong    = errors.New("line exceeds maximum allowed length")
	errMessageTooBig  = errors.New("message exceeds maximum allowed size")
	errDrainExceeded  = errors.New("oversized message exceeded drain limit")
	errSyntax         = errors.New("invalid SMTP address syntax")
	errInvalidSizeVal = errors.New("invalid SIZE parameter")
)

// Server accepts incoming SMTP connections and forwards messages through a Forwarder.
type Server struct {
	cfg       Config
	forwarder Forwarder
	logger    *slog.Logger
	sem       chan struct{}
	wg        sync.WaitGroup
}

// NewServer constructs an SMTP relay Server with the given config, forwarder, and logger.
func NewServer(cfg Config, forwarder Forwarder, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	maxConns := cfg.MaxConnections
	if maxConns < 1 {
		maxConns = defaultMaxConnections
	}
	return &Server{
		cfg:       cfg,
		forwarder: forwarder,
		logger:    logger,
		sem:       make(chan struct{}, maxConns),
	}
}

// Serve accepts connections on ln until ctx is cancelled, then drains active sessions.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				s.waitDrain(s.cfg.Timeout)
				return nil
			}
			s.logger.Warn("accept failed", "error", err)
			continue
		}

		select {
		case s.sem <- struct{}{}:
			s.wg.Add(1)
			go func(c net.Conn) {
				defer s.wg.Done()
				defer func() { <-s.sem }()
				s.handleConn(ctx, c)
			}(conn)
		default:
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			_, _ = io.WriteString(conn, "421 4.7.0 Too many concurrent connections\r\n")
			_ = conn.Close()
			s.logger.Warn("rejected connection: max concurrent connections reached", "remote", conn.RemoteAddr().String())
		}
	}
}

func (s *Server) waitDrain(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		s.logger.Warn("shutdown drain timed out with active connections")
	}
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer func() {
		_ = conn.Close()
	}()

	clientAddr, ok := parseRemoteAddr(conn.RemoteAddr())
	remoteStr := conn.RemoteAddr().String()
	if !ok || !s.isAllowedClient(clientAddr) {
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(conn, "554 5.7.1 Client host rejected: Access denied\r\n")
		s.logger.Warn("rejected client outside allowed networks", "client", remoteStr)
		return
	}

	reader := bufio.NewReaderSize(conn, 8192)
	writer := bufio.NewWriterSize(conn, 4096)

	writeLine := func(line string) error {
		_ = conn.SetWriteDeadline(time.Now().Add(s.cfg.Timeout))
		if _, err := writer.WriteString(line + "\r\n"); err != nil {
			return err
		}
		return writer.Flush()
	}

	if err := writeLine("220 " + s.cfg.Banner); err != nil {
		return
	}

	var (
		tlsActive   bool
		hasMailFrom bool
		mailFrom    string
		rcptTo      []string
		badCommands int
	)

	resetTx := func() {
		hasMailFrom = false
		mailFrom = ""
		rcptTo = nil
	}

	recordBadCommand := func(reply string) bool {
		badCommands++
		if badCommands >= maxBadCommands {
			_ = writeLine("421 4.7.0 Too many errors")
			return true
		}
		return writeLine(reply) != nil
	}

	for {
		_ = conn.SetReadDeadline(time.Now().Add(s.cfg.Timeout))
		line, err := readLineLimited(reader, maxCommandLineBytes)
		if err != nil {
			if errors.Is(err, errLineTooLong) {
				_ = writeLine("500 5.5.2 Line too long")
			}
			return
		}

		cmd, arg := splitCommand(line)
		switch cmd {
		case "HELO":
			if strings.TrimSpace(arg) == "" {
				if recordBadCommand("501 5.5.4 Syntax: HELO hostname") {
					return
				}
				continue
			}
			resetTx()
			if err := writeLine("250 " + s.cfg.Host); err != nil {
				return
			}

		case "EHLO":
			if strings.TrimSpace(arg) == "" {
				if recordBadCommand("501 5.5.4 Syntax: EHLO hostname") {
					return
				}
				continue
			}
			resetTx()
			lines := []string{
				"250-" + s.cfg.Host,
				fmt.Sprintf("250-SIZE %d", s.cfg.MaxMessageSize),
				"250-8BITMIME",
				"250-SMTPUTF8",
			}
			if s.cfg.ServerTLSConfig != nil && !tlsActive {
				lines = append(lines, "250-STARTTLS")
			}
			lines = append(lines, "250 ENHANCEDSTATUSCODES")
			if err := writeLine(strings.Join(lines, "\r\n")); err != nil {
				return
			}

		case "STARTTLS":
			if s.cfg.ServerTLSConfig == nil {
				if recordBadCommand("502 5.5.1 STARTTLS not supported") {
					return
				}
				continue
			}
			if tlsActive {
				if recordBadCommand("503 5.5.1 TLS already active") {
					return
				}
				continue
			}
			if err := writeLine("220 2.0.0 Ready to start TLS"); err != nil {
				return
			}
			tlsConn := tls.Server(conn, s.cfg.ServerTLSConfig)
			_ = tlsConn.SetDeadline(time.Now().Add(s.cfg.Timeout))
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				s.logger.Warn("inbound TLS handshake failed", "client", clientAddr.String(), "error", err)
				return
			}
			conn = tlsConn
			reader = bufio.NewReaderSize(conn, 8192)
			writer = bufio.NewWriterSize(conn, 4096)
			tlsActive = true
			resetTx()

		case "MAIL":
			if s.cfg.ServerTLSLevel == TLSEncrypt && !tlsActive {
				if recordBadCommand("530 5.7.0 Must issue a STARTTLS command first") {
					return
				}
				continue
			}
			addr, sizeParam, err := parseMailFrom(arg)
			if err != nil {
				if errors.Is(err, errInvalidSizeVal) {
					if recordBadCommand("501 5.5.4 Invalid SIZE parameter") {
						return
					}
					continue
				}
				if recordBadCommand("501 5.1.7 Syntax: MAIL FROM:<address>") {
					return
				}
				continue
			}
			if sizeParam > s.cfg.MaxMessageSize {
				if err := writeLine("552 5.3.4 Message size exceeds fixed maximum message size"); err != nil {
					return
				}
				continue
			}
			hasMailFrom = true
			mailFrom = addr
			rcptTo = nil
			if err := writeLine("250 2.1.0 Ok"); err != nil {
				return
			}

		case "RCPT":
			if s.cfg.ServerTLSLevel == TLSEncrypt && !tlsActive {
				if recordBadCommand("530 5.7.0 Must issue a STARTTLS command first") {
					return
				}
				continue
			}
			if !hasMailFrom {
				if recordBadCommand("503 5.5.1 Need MAIL command") {
					return
				}
				continue
			}
			addr, err := parseRcptTo(arg)
			if err != nil {
				if recordBadCommand("501 5.1.3 Syntax: RCPT TO:<address>") {
					return
				}
				continue
			}
			if len(rcptTo) >= s.cfg.MaxRecipients {
				if err := writeLine("452 4.5.3 Too many recipients"); err != nil {
					return
				}
				continue
			}
			if !s.isAllowedRecipientDomain(addr) {
				s.logger.Warn("rejected recipient domain", "client", clientAddr.String(), "recipient", addr)
				if err := writeLine("554 5.7.1 Relay access denied"); err != nil {
					return
				}
				continue
			}
			rcptTo = append(rcptTo, addr)
			if err := writeLine("250 2.1.5 Ok"); err != nil {
				return
			}

		case "DATA":
			if s.cfg.ServerTLSLevel == TLSEncrypt && !tlsActive {
				if recordBadCommand("530 5.7.0 Must issue a STARTTLS command first") {
					return
				}
				continue
			}
			if !hasMailFrom || len(rcptTo) == 0 {
				if recordBadCommand("503 5.5.1 Need MAIL and RCPT before DATA") {
					return
				}
				continue
			}
			if err := writeLine("354 End data with <CR><LF>.<CR><LF>"); err != nil {
				return
			}

			_ = conn.SetReadDeadline(time.Now().Add(s.cfg.Timeout))
			data, err := readData(reader, s.cfg.MaxMessageSize)
			if err != nil {
				resetTx()
				if errors.Is(err, errMessageTooBig) {
					s.logger.Warn("rejected oversized message", "client", clientAddr.String(), "from", mailFrom, "limit", s.cfg.MaxMessageSize)
					if writeErr := writeLine("552 5.3.4 Message size exceeds fixed maximum message size"); writeErr != nil {
						return
					}
					continue
				}
				if errors.Is(err, errDrainExceeded) {
					_ = writeLine("552 5.3.4 Message size exceeds fixed maximum message size")
				}
				return
			}

			start := time.Now()
			subject := extractSubject(data)
			from := mailFrom
			recipients := append([]string(nil), rcptTo...)
			resetTx()

			sendErr := s.forwarder.Send(ctx, from, recipients, data)
			durationMs := time.Since(start).Milliseconds()

			if sendErr != nil {
				code, enhanced, msg := formatDeliveryError(sendErr)
				s.logger.Error("mail relay failed",
					"client", clientAddr.String(),
					"from", from,
					"recipients", len(recipients),
					"size", len(data),
					"subject", subject,
					"duration_ms", durationMs,
					"smtp_code", code,
					"error", sendErr.Error(),
				)
				reply := fmt.Sprintf("%d %s", code, msg)
				if enhanced != "" {
					reply = fmt.Sprintf("%d %s %s", code, enhanced, msg)
				}
				if err := writeLine(reply); err != nil {
					return
				}
				continue
			}

			s.logger.Info("mail relayed",
				"client", clientAddr.String(),
				"from", from,
				"recipients", len(recipients),
				"size", len(data),
				"subject", subject,
				"duration_ms", durationMs,
			)
			if err := writeLine("250 2.0.0 Ok"); err != nil {
				return
			}

		case "RSET":
			resetTx()
			if err := writeLine("250 2.0.0 Ok"); err != nil {
				return
			}

		case "NOOP":
			if err := writeLine("250 2.0.0 Ok"); err != nil {
				return
			}

		case "VRFY":
			if s.cfg.ServerTLSLevel == TLSEncrypt && !tlsActive {
				if recordBadCommand("530 5.7.0 Must issue a STARTTLS command first") {
					return
				}
				continue
			}
			if err := writeLine("252 2.5.0 Cannot VRFY user, but will accept message and attempt delivery"); err != nil {
				return
			}

		case "QUIT":
			_ = writeLine("221 2.0.0 Bye")
			return

		default:
			if recordBadCommand("500 5.5.2 Command not recognized") {
				return
			}
		}
	}
}

func (s *Server) isAllowedClient(addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, prefix := range s.cfg.AllowedNetworks {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func (s *Server) isAllowedRecipientDomain(addr string) bool {
	if len(s.cfg.RelayDomains) == 0 {
		return true
	}
	at := strings.LastIndex(addr, "@")
	if at < 0 || at == len(addr)-1 {
		return false
	}
	domain := strings.ToLower(addr[at+1:])
	for _, allowed := range s.cfg.RelayDomains {
		if strings.HasPrefix(allowed, ".") {
			if strings.HasSuffix(domain, allowed) || domain == allowed[1:] {
				return true
			}
		} else if domain == allowed {
			return true
		}
	}
	return false
}

func parseRemoteAddr(addr net.Addr) (netip.Addr, bool) {
	if addr == nil {
		return netip.Addr{}, false
	}
	if tcpAddr, ok := addr.(*net.TCPAddr); ok {
		parsed, ok := netip.AddrFromSlice(tcpAddr.IP)
		if !ok {
			return netip.Addr{}, false
		}
		return parsed.Unmap(), true
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		host = addr.String()
	}
	parsed, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return parsed.Unmap(), true
}

func readLineLimited(r *bufio.Reader, limit int) (string, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return "", err
		}
		if len(buf)+len(chunk) > limit {
			return "", errLineTooLong
		}
		buf = append(buf, chunk...)
		if !isPrefix {
			return string(buf), nil
		}
	}
}

func readData(r *bufio.Reader, maxSize int64) ([]byte, error) {
	var out bytes.Buffer
	var total int64
	oversized := false
	drainLimit := maxSize + drainExtraBytes

	for {
		line, err := readLineLimited(r, maxDataLineBytes)
		if err != nil {
			return nil, err
		}
		if line == "." {
			if oversized {
				return nil, errMessageTooBig
			}
			return out.Bytes(), nil
		}
		if strings.HasPrefix(line, "..") {
			line = line[1:]
		}
		lineLen := int64(len(line) + 2)
		total += lineLen
		if total > maxSize {
			oversized = true
			if total > drainLimit {
				return nil, errDrainExceeded
			}
			continue
		}
		out.WriteString(line)
		out.WriteString("\r\n")
	}
}

func splitCommand(line string) (string, string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", ""
	}
	idx := strings.IndexAny(trimmed, " \t")
	if idx < 0 {
		return strings.ToUpper(trimmed), ""
	}
	return strings.ToUpper(trimmed[:idx]), strings.TrimSpace(trimmed[idx+1:])
}

func parseMailFrom(arg string) (string, int64, error) {
	rest, ok := trimPrefixFold(arg, "FROM:")
	if !ok {
		return "", 0, errSyntax
	}
	addr, params, err := parsePathAndParams(strings.TrimSpace(rest), true)
	if err != nil {
		return "", 0, err
	}
	var sizeVal int64
	for _, p := range params {
		k, v, found := strings.Cut(p, "=")
		if !found {
			continue
		}
		if strings.EqualFold(k, "SIZE") {
			parsed, err := strconv.ParseInt(v, 10, 64)
			if err != nil || parsed < 0 {
				return "", 0, errInvalidSizeVal
			}
			sizeVal = parsed
		}
	}
	return addr, sizeVal, nil
}

func parseRcptTo(arg string) (string, error) {
	rest, ok := trimPrefixFold(arg, "TO:")
	if !ok {
		return "", errSyntax
	}
	addr, _, err := parsePathAndParams(strings.TrimSpace(rest), false)
	if err != nil {
		return "", err
	}
	at := strings.LastIndex(addr, "@")
	if at <= 0 || at >= len(addr)-1 {
		return "", errSyntax
	}
	return addr, nil
}

func parsePathAndParams(raw string, allowEmpty bool) (string, []string, error) {
	if raw == "" {
		return "", nil, errSyntax
	}
	var addr string
	var tail string
	if strings.HasPrefix(raw, "<") {
		end := strings.IndexByte(raw, '>')
		if end < 0 {
			return "", nil, errSyntax
		}
		addr = raw[1:end]
		tail = strings.TrimSpace(raw[end+1:])
	} else {
		fields := strings.Fields(raw)
		if len(fields) == 0 {
			return "", nil, errSyntax
		}
		addr = fields[0]
		if len(fields) > 1 {
			tail = strings.Join(fields[1:], " ")
		}
	}

	if addr == "" {
		if !allowEmpty {
			return "", nil, errSyntax
		}
		return "", strings.Fields(tail), nil
	}
	if !isSafeAddress(addr) {
		return "", nil, errSyntax
	}
	return addr, strings.Fields(tail), nil
}

func isSafeAddress(addr string) bool {
	for i := 0; i < len(addr); i++ {
		c := addr[i]
		if c <= 0x20 || c == 0x7f || c == '<' || c == '>' {
			return false
		}
	}
	return true
}

func trimPrefixFold(s string, prefix string) (string, bool) {
	if len(s) < len(prefix) {
		return "", false
	}
	if !strings.EqualFold(s[:len(prefix)], prefix) {
		return "", false
	}
	return s[len(prefix):], true
}

func extractSubject(data []byte) string {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 4096), maxDataLineBytes)
	var subjectParts []string
	inSubject := false
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			break
		}
		if inSubject {
			if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
				subjectParts = append(subjectParts, strings.TrimSpace(line))
				continue
			}
			break
		}
		if rest, ok := trimPrefixFold(line, "Subject:"); ok {
			inSubject = true
			subjectParts = append(subjectParts, strings.TrimSpace(rest))
		}
	}
	subject := sanitizeSingleLine(strings.Join(subjectParts, " "))
	runes := []rune(subject)
	if len(runes) > maxSubjectRunes {
		return string(runes[:maxSubjectRunes])
	}
	return subject
}

func formatDeliveryError(err error) (int, string, string) {
	var dErr *DeliveryError
	if errors.As(err, &dErr) {
		msg := sanitizeSingleLine(dErr.Message)
		if msg == "" {
			msg = "Upstream delivery failed"
		}
		return dErr.Code, dErr.Enhanced, msg
	}
	return 451, "4.4.0", "Upstream delivery failed"
}
