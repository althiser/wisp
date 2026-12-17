//go:build windows

package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
		ok   bool
	}{
		{"0.5.4", "0.5.3", 1, true},
		{"v0.5.4", "0.5.3", 1, true},
		{"0.5.3", "0.5.3", 0, true},
		{"0.5.2", "0.5.3", -1, true},
		{"1.0.0", "0.9.9", 1, true},
		{"0.5.4", "0.5.4-rc.1", 1, true},
		{"0.5.4-rc.1", "0.5.4", -1, true},
	}
	for _, tc := range cases {
		got, ok := CompareVersions(tc.a, tc.b)
		if got != tc.want || ok != tc.ok {
			t.Errorf("CompareVersions(%q, %q) = (%d, %v), want (%d, %v)", tc.a, tc.b, got, ok, tc.want, tc.ok)
		}
	}
}

func TestCheckAndInstall(t *testing.T) {
	payload := []byte("fake-wisp-exe-payload-0.6.0")
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/wisp/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":     "v0.6.0",
				"html_url":     "https://github.com/acme/wisp/releases/tag/v0.6.0",
				"body":         "Bug fixes and improvements.",
				"published_at": time.Now().UTC().Format(time.RFC3339),
				"assets": []map[string]any{
					{"name": "WISP.exe", "browser_download_url": srv.URL + "/download/WISP.exe", "size": len(payload)},
					{"name": "SHA256SUMS.txt", "browser_download_url": srv.URL + "/download/SHA256SUMS.txt", "size": 80},
				},
			})
		case "/download/WISP.exe":
			_, _ = w.Write(payload)
		case "/download/SHA256SUMS.txt":
			_, _ = w.Write([]byte(hexSum + "  WISP.exe\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	launched := make(chan string, 1)
	m := New(Options{
		Root:           root,
		CurrentVersion: "0.5.3",
		Repo:           "acme/wisp",
		Mode:           "service",
		APIBase:        srv.URL,
		HTTPClient:     srv.Client(),
		Launch: func(exePath, resultFile string) error {
			launched <- exePath
			return nil
		},
	})
	defer m.Close()

	st, err := m.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if st.State != StateAvailable {
		t.Fatalf("State = %q, want %q", st.State, StateAvailable)
	}
	if st.Latest == nil || st.Latest.Version != "0.6.0" || st.Latest.AssetName != "WISP.exe" {
		t.Fatalf("Latest = %+v", st.Latest)
	}

	st, err = m.Install(context.Background())
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if st.State != StateDownloading {
		t.Fatalf("Install initial state = %q, want %q", st.State, StateDownloading)
	}

	select {
	case exe := <-launched:
		wantExe := filepath.Join(root, "updates", "wisp-0.6.0.exe")
		if exe != wantExe {
			t.Fatalf("launched exe = %q, want %q", exe, wantExe)
		}
		gotBytes, err := os.ReadFile(exe)
		if err != nil || string(gotBytes) != string(payload) {
			t.Fatalf("downloaded file mismatch: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for Launch; status = %+v", m.Status())
	}
}

func TestInstallChecksumMismatch(t *testing.T) {
	payload := []byte("tampered-payload")
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/wisp/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.6.0",
				"html_url": "https://github.com/acme/wisp/releases/tag/v0.6.0",
				"assets": []map[string]any{
					{"name": "WISP.exe", "browser_download_url": srv.URL + "/download/WISP.exe", "size": len(payload)},
					{"name": "SHA256SUMS.txt", "browser_download_url": srv.URL + "/download/SHA256SUMS.txt", "size": 80},
				},
			})
		case "/download/WISP.exe":
			_, _ = w.Write(payload)
		case "/download/SHA256SUMS.txt":
			_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000  WISP.exe\n"))
		}
	}))
	defer srv.Close()

	launched := false
	m := New(Options{
		Root:           t.TempDir(),
		CurrentVersion: "0.5.3",
		Repo:           "acme/wisp",
		Mode:           "service",
		APIBase:        srv.URL,
		HTTPClient:     srv.Client(),
		Launch: func(exePath, resultFile string) error {
			launched = true
			return nil
		},
	})
	defer m.Close()

	if _, err := m.Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if _, err := m.Install(context.Background()); err != nil {
		t.Fatalf("Install: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := m.Status()
		if st.State == StateFailed {
			if st.Error != "The downloaded file failed its SHA-256 integrity check and was discarded." {
				t.Fatalf("wrong failure: %s", st.Error)
			}
			if launched {
				t.Fatal("Launch was called despite checksum mismatch")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for failed state; got %+v", m.Status())
}
