// Command smtprelay runs a minimal non-root SMTP smart-host relay server.
package main

import (
	"context"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata"

	"github.com/eea/eea.docker.postfix/internal/relay"
)

func main() {
	cfg, err := relay.LoadConfigFromEnv()
	if err != nil {
		slog.New(slog.NewJSONHandler(os.Stdout, nil)).Error("configuration error", "error", err)
		os.Exit(1)
	}

	logger := newLogger(cfg.LogFormat)
	if cfg.RelayHost == "" {
		logger.Warn("MTP_RELAY is not set; incoming messages will be rejected with 451")
	}

	ln, err := net.Listen(cfg.ListenNetwork, cfg.ListenAddr)
	if err != nil {
		logger.Error("failed to bind SMTP listener", "network", cfg.ListenNetwork, "addr", cfg.ListenAddr, "error", err)
		os.Exit(1)
	}

	logger.Info("smtp relay listening",
		"addr", ln.Addr().String(),
		"host", cfg.Host,
		"relay_host", cfg.RelayHost,
		"relay_port", cfg.RelayPort,
		"client_tls", string(cfg.ClientTLSLevel),
		"server_tls", string(cfg.ServerTLSLevel),
		"max_message_size", cfg.MaxMessageSize,
	)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := relay.NewServer(cfg, relay.NewUpstreamClient(cfg), logger)
	if err := srv.Serve(ctx, ln); err != nil {
		logger.Error("smtp relay exited with error", "error", err)
		os.Exit(1)
	}
	logger.Info("smtp relay stopped")
}

func newLogger(format string) *slog.Logger {
	if format == "text" {
		return slog.New(slog.NewTextHandler(os.Stdout, nil))
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, nil))
}
