package source

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFolderFingerprint(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("package.json", `{"name":"app"}`)
	write("_server/server.js", "console.log('v1')")
	write(".gitignore", "ignored.txt\ndist/\n.env\n")
	write("dist/index.html", "<h1>v1</h1>")
	write(".env", "FOO=1")

	f := &Folder{}
	ctx := context.Background()

	fp1, err := f.Fingerprint(ctx, dir, FingerprintOptions{})
	if err != nil {
		t.Fatalf("Fingerprint: %v", err)
	}
	if len(fp1) != 16 || fp1[0] != 'm' {
		t.Fatalf("unexpected fingerprint format: %q", fp1)
	}

	// Unchanged folder produces identical fingerprint.
	fp2, err := f.Fingerprint(ctx, dir, FingerprintOptions{})
	if err != nil {
		t.Fatalf("Fingerprint 2: %v", err)
	}
	if fp1 != fp2 {
		t.Fatalf("expected stable fingerprint, got %q != %q", fp1, fp2)
	}

	// Ignored folders, .log files, and .gitignore'd files do not change fingerprint.
	write("node_modules/pkg/index.js", "module.exports = 1")
	write(".next/cache/a.bin", "cache")
	write(".git/HEAD", "ref: refs/heads/main")
	write("debug.log", "log line")
	write("ignored.txt", "secret")
	write("dist/index.html", "<h1>v2</h1>")
	fp3, err := f.Fingerprint(ctx, dir, FingerprintOptions{})
	if err != nil {
		t.Fatalf("Fingerprint 3: %v", err)
	}
	if fp1 != fp3 {
		t.Fatalf("ignored files changed fingerprint: %q != %q", fp1, fp3)
	}

	// Keep overrides .gitignore (used for prebuilt static sites).
	fpKeep1, err := f.Fingerprint(ctx, dir, FingerprintOptions{Keep: []string{"dist"}})
	if err != nil {
		t.Fatalf("Fingerprint keep 1: %v", err)
	}
	write("dist/index.html", "<h1>v3 - longer</h1>")
	fpKeep2, err := f.Fingerprint(ctx, dir, FingerprintOptions{Keep: []string{"dist"}})
	if err != nil {
		t.Fatalf("Fingerprint keep 2: %v", err)
	}
	if fpKeep1 == fpKeep2 {
		t.Fatal("kept folder change did not change fingerprint")
	}

	// .env files are included even when listed in .gitignore.
	write(".env", "FOO=22")
	fp4, err := f.Fingerprint(ctx, dir, FingerprintOptions{})
	if err != nil {
		t.Fatalf("Fingerprint 4: %v", err)
	}
	if fp4 == fp3 {
		t.Fatal(".env change did not change fingerprint")
	}

	// Modifying an app file changes the fingerprint (even with same size if mtime advances).
	srv := filepath.Join(dir, "_server", "server.js")
	write("_server/server.js", "console.log('v2')")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(srv, future, future); err != nil {
		t.Fatal(err)
	}
	fp5, err := f.Fingerprint(ctx, dir, FingerprintOptions{})
	if err != nil {
		t.Fatalf("Fingerprint 5: %v", err)
	}
	if fp5 == fp4 {
		t.Fatal("app file modification did not change fingerprint")
	}

	// Missing folder returns CodeNotFound.
	_, err = f.Fingerprint(ctx, filepath.Join(dir, "nope"), FingerprintOptions{})
	if se, ok := AsError(err); !ok || se.Code != CodeNotFound {
		t.Fatalf("expected CodeNotFound, got %v", err)
	}
}
