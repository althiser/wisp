//go:build windows

package app

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"nextserver/internal/api"
	"nextserver/internal/secrets"
)

func seal(t *testing.T, v any, pass string) []byte {
	t.Helper()
	b, _ := json.Marshal(v)
	f, err := secrets.SealExport(b, pass, secrets.ExportParams{Time: 1, Memory: 8 * 1024, Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func fieldOf(t *testing.T, err error) string {
	t.Helper()
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Code != api.CodeInvalidInput {
		t.Fatalf("err %v", err)
	}
	for k := range ae.Fields {
		return k
	}
	return ""
}

func TestOpenImport(t *testing.T) {
	const pass = "correct horse battery"
	p := exportPayload{Format: exportFormat, Version: 1, Sites: []exportSite{{Name: "shop", Env: map[string]string{"A": "1"}}}, GitHubToken: "github_pat_x"}
	file := seal(t, p, pass)
	got, err := openImport(file, pass)
	if err != nil || got.Sites[0].Env["A"] != "1" || got.GitHubToken != "github_pat_x" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := openImport(file, "wrong horse battery"); fieldOf(t, err) != "passphrase" {
		t.Fatal("wrong passphrase")
	}
	bad := append([]byte{}, file...)
	bad[len(bad)-1] ^= 1
	if _, err := openImport(bad, pass); fieldOf(t, err) != "file" {
		t.Fatal("tampered")
	}
	if _, err := openImport(seal(t, map[string]any{"format": "other"}, pass), pass); fieldOf(t, err) != "file" {
		t.Fatal("foreign payload")
	}
	_, err = openImport(seal(t, exportPayload{Format: exportFormat, Version: 2}, pass), pass)
	var ae *api.Error
	if !errors.As(err, &ae) || !strings.Contains(ae.Fields["file"], "newer") {
		t.Fatalf("version: %v", err)
	}
}

func TestDiffVars(t *testing.T) {
	add, over, same := diffVars(map[string]string{"A": "1", "B": "2", "X": "9"}, map[string]string{"A": "1", "B": "3", "C": "4"})
	if strings.Join(add, ",") != "C" || strings.Join(over, ",") != "B" || strings.Join(same, ",") != "A" {
		t.Fatalf("%v %v %v", add, over, same)
	}
}
