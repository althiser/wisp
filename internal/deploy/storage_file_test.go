//go:build windows

package deploy

import (
	"path/filepath"
	"testing"
)

// A file setting without an extension must never get a folder in its place.
func TestStorageFoldersFileWithoutExtension(t *testing.T) {
	storage := filepath.Join(t.TempDir(), "storage")
	got := StorageFolders(storage, map[string]string{
		"APP_SECRETS_FILE": filepath.Join(storage, "secrets", "app_secrets"),
		"TOP_FILE":         filepath.Join(storage, "app_secrets"),
		"ASSET_DIR":        filepath.Join(storage, "assets"),
	})
	want := []string{filepath.Join(storage, "assets"), filepath.Join(storage, "secrets")}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
