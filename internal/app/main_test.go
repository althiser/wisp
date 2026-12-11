//go:build windows

package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"testing"

	"nextserver/internal/worker"
)

// TestMain lets this test binary be the site helper of HelperRuntime: the
// helpers mode of the live test starts "<test binary> worker --site ...
// --pipe ...".
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "worker" {
		_, pipe, err := worker.ParseWorkerArgs(os.Args[2:])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
		if err := worker.Serve(context.Background(), pipe, log); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}
