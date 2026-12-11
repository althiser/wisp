package secrets

import (
	"bytes"
	"errors"
	"testing"
)

var fastParams = ExportParams{Time: 1, Memory: 8 * 1024, Threads: 1}

func TestExportRoundTrip(t *testing.T) {
	payload := []byte(`{"sites":[{"name":"shop","env":{"API_KEY":"s3cret"}}]}`)
	file, err := SealExport(payload, "correct horse battery", fastParams)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(file, []byte("s3cret")) || bytes.Contains(file, []byte("API_KEY")) {
		t.Fatal("the export contains plain text")
	}
	if string(file[:4]) != "NXSX" || file[4] != ExportVersion {
		t.Fatalf("header %x", file[:8])
	}
	got, err := OpenExport(file, "correct horse battery")
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("%q %v", got, err)
	}
	// Two exports of the same data differ (fresh salt and nonce).
	file2, _ := SealExport(payload, "correct horse battery", fastParams)
	if bytes.Equal(file, file2) {
		t.Fatal("identical exports")
	}
}

func TestExportErrors(t *testing.T) {
	if _, err := SealExport([]byte("x"), "short", fastParams); !errors.Is(err, ErrWeakPassphrase) {
		t.Fatalf("weak: %v", err)
	}
	file, _ := SealExport([]byte(`{"a":1}`), "correct horse battery", fastParams)
	if _, err := OpenExport(file, "correct horse batterY"); !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	for name, mutate := range map[string]func([]byte) []byte{
		"body":      func(b []byte) []byte { b[len(b)-20] ^= 1; return b },
		"nonce":     func(b []byte) []byte { b[55] ^= 1; return b },
		"reserved":  func(b []byte) []byte { b[6] = 9; return b },
		"truncated": func(b []byte) []byte { return b[:70] },
		"magic":     func(b []byte) []byte { b[0] = 'X'; return b },
		"kdf cost":  func(b []byte) []byte { b[8] = 200; return b },
		"empty":     func(b []byte) []byte { return nil },
		"text":      func(b []byte) []byte { return []byte("API_KEY=hello\n") },
	} {
		b := mutate(append([]byte{}, file...))
		_, err := OpenExport(b, "correct horse battery")
		if name == "kdf cost" {
			if !errors.Is(err, ErrCorruptExport) {
				t.Fatalf("%s: %v", name, err)
			}
			continue
		}
		if !errors.Is(err, ErrCorruptExport) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	newer := append([]byte{}, file...)
	newer[4] = ExportVersion + 1
	if _, err := OpenExport(newer, "correct horse battery"); !errors.Is(err, ErrExportVersion) {
		t.Fatalf("version: %v", err)
	}
}
