//go:build windows

package postgres

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"nextserver/internal/tools"
)

func TestExtensionsIn(t *testing.T) {
	dir := t.TempDir()
	if got := extensionsIn(tools.Postgres{Dir: dir}); got != nil {
		t.Fatalf("no folder: %v", got)
	}
	ext := filepath.Join(dir, "share", "extension")
	os.MkdirAll(ext, 0o755)
	for _, f := range []string{"plpgsql.control", "pgcrypto.control", "pgcrypto--1.3.sql", "UUID-OSSP.control"} {
		os.WriteFile(filepath.Join(ext, f), nil, 0o644)
	}
	got := extensionsIn(tools.Postgres{Dir: dir})
	if !slices.Equal(got, []string{"pgcrypto", "plpgsql", "uuid-ossp"}) {
		t.Fatalf("extensions %v", got)
	}
	if ManagedMajor() != 18 {
		t.Fatalf("major %d", ManagedMajor())
	}
}
