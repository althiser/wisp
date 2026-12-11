package apitest

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"testing"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/auth"
)

// TestDevServer serves the embedded UI and the API against the fake
// backend until interrupted. It runs only when NEXTSERVER_DEV_ADDR is set,
// for example:
//
//	NEXTSERVER_DEV_ADDR=127.0.0.1:7080 go test ./internal/api/apitest -run TestDevServer -timeout 0 -v
//
// With NEXTSERVER_DEV_UI set to a folder (such as web/dist), that folder is
// served instead of the embedded bundle. The password store is in memory,
// so first-run setup appears on every start.
func TestDevServer(t *testing.T) {
	addr := os.Getenv("NEXTSERVER_DEV_ADDR")
	if addr == "" {
		t.Skip("set NEXTSERVER_DEV_ADDR to run the development server")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a, err := auth.New(ctx, NewStore(), auth.Options{Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	fake := New(Options{})
	defer fake.Close()
	opts := api.Options{Version: "0.1.0-dev"}
	if dir := os.Getenv("NEXTSERVER_DEV_UI"); dir != "" {
		opts.UI = devUI(dir)
	}
	h := api.New(fake, a, log, opts)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	srv.RegisterOnShutdown(h.Close)
	go srv.Serve(ln)
	t.Logf("serving on http://%s", ln.Addr())
	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(sctx)
}
