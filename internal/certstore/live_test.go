//go:build windows

package certstore

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestLiveNonExportableKey creates self-signed certificates with
// non-exportable keys in CurrentUser\My (no administrator rights needed),
// finds each through List, loads it and completes TLS 1.2 and TLS 1.3
// handshakes and an HTTP/2 request signed by the key in place. The
// certificates and keys are deleted afterwards.
//
// Opt in with NEXTSERVER_LIVE_CERTSTORE=1.
func TestLiveNonExportableKey(t *testing.T) {
	if os.Getenv("NEXTSERVER_LIVE_CERTSTORE") != "1" {
		t.Skip("set NEXTSERVER_LIVE_CERTSTORE=1 to run")
	}
	cases := []struct {
		name string
		args string
	}{
		{"rsa-cng", `-KeyAlgorithm RSA -KeyLength 2048 -Provider 'Microsoft Software Key Storage Provider'`},
		{"ecdsa-cng", `-KeyAlgorithm ECDSA_nistP256 -Provider 'Microsoft Software Key Storage Provider'`},
		// An older CryptoAPI provider, as many IIS certificates have.
		{"rsa-legacy-csp", `-KeyAlgorithm RSA -KeyLength 2048 -KeySpec KeyExchange -Provider 'Microsoft Enhanced RSA and AES Cryptographic Provider'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := fmt.Sprintf("nextserver-live-%s-%d.test", tc.name, time.Now().UnixNano()%1e6)
			script := fmt.Sprintf(`$c = New-SelfSignedCertificate -DnsName '%s' -CertStoreLocation Cert:\CurrentUser\My -KeyExportPolicy NonExportable -NotAfter (Get-Date).AddDays(2) %s; $c.Thumbprint`, host, tc.args)
			out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
			if err != nil {
				t.Fatalf("New-SelfSignedCertificate: %v\n%s", err, out)
			}
			thumb := NormalizeThumbprint(strings.TrimSpace(lastLine(string(out))))
			if len(thumb) != 40 {
				t.Fatalf("unexpected thumbprint output %q", out)
			}
			t.Cleanup(func() {
				exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command",
					fmt.Sprintf(`Remove-Item -Path Cert:\CurrentUser\My\%s -DeleteKey`, thumb)).Run()
			})
			store := Store{Location: CurrentUser, Name: "My"}
			all, err := List(store)
			if err != nil {
				t.Fatal(err)
			}
			us := Usable(all, host, time.Now())
			if len(us) != 1 || us[0].Thumbprint != thumb {
				t.Fatalf("usable for %s = %+v, want %s", host, us, thumb)
			}
			cert, err := Load(store, thumb)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			pool := x509.NewCertPool()
			pool.AddCert(cert.Leaf)
			for _, v := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
				handshake(t, cert, pool, host, v)
			}
		})
	}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

func handshake(t *testing.T, cert *tls.Certificate, pool *x509.CertPool, host string, version uint16) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.Proto) }),
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if h.ServerName != host {
				return nil, fmt.Errorf("no certificate for %q", h.ServerName)
			}
			return cert, nil
		}},
	}
	go srv.ServeTLS(ln, "", "")
	defer srv.Close()
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: host, MinVersion: version, MaxVersion: version}, ForceAttemptHTTP2: true}
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://"+ln.Addr().String()+"/", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("TLS %x handshake: %v", version, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.TLS == nil || resp.TLS.Version != version || string(body) != "HTTP/2.0" {
		t.Fatalf("TLS %x: state %+v body %q", version, resp.TLS, body)
	}
	t.Logf("TLS %x with %s: %s, cipher %s", version, host, body, tls.CipherSuiteName(resp.TLS.CipherSuite))
}
