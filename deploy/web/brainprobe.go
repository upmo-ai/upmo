//go:build ignore

package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/upmo-ai/upmo/internal/platform/httpserver"
	"github.com/upmo-ai/upmo/pkg/brain"
)

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"version":"v9.9.9-brain"}`)
	})
	httpserver.Health(mux, nil)

	srv := httpserver.NewGuarded(brain.DefaultListenAddr, mux)
	if err := httpserver.ConfigureTLS(srv, os.Getenv("UPMO_TLS_CERT_FILE"), os.Getenv("UPMO_TLS_KEY_FILE"), true); err != nil {
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := httpserver.Run(ctx, srv, 2*time.Second, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		os.Exit(1)
	}
}
