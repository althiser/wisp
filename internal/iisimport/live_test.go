//go:build windows

package iisimport

import (
	"encoding/json"
	"os"
	"testing"

	"nextserver/internal/iis"
	"nextserver/internal/proc"
)

// TestLiveIIS scans this server's real IIS and PM2 (read only) and runs
// "appcmd list site" for each site. It runs only when IIS is installed and
// NEXTSERVER_LIVE_IIS=1; nothing in IIS or PM2 is changed.
func TestLiveIIS(t *testing.T) {
	if os.Getenv("NEXTSERVER_LIVE_IIS") != "1" {
		t.Skip("set NEXTSERVER_LIVE_IIS=1 to scan this server's IIS")
	}
	if _, err := os.Stat(iis.DefaultPath()); err != nil {
		t.Skip("IIS isn't installed here: ", err)
	}
	st := New(Options{}).Scan()
	if st.State != StateOK {
		t.Fatalf("scan: %+v", st)
	}
	b, _ := json.MarshalIndent(st, "", "  ")
	t.Logf("scan:\n%s", b)
	root := os.Getenv("SystemRoot")
	if _, err := os.Stat(AppcmdPath(root)); err != nil {
		t.Skip("appcmd isn't installed: ", err)
	}
	for _, p := range st.Sites {
		spec := AppcmdSpec(root, "list", "site", SiteArg(p.Site), "/text:state")
		out := &buffer{}
		spec.Stdout = out
		res, err := proc.Run(t.Context(), proc.NewDirect(nil), spec)
		if err != nil || res.Code != 0 {
			t.Errorf("appcmd list site %s: %v (exit %d) %s", p.Site, err, res.Code, out)
			continue
		}
		t.Logf("%s (%s): %s", p.Site, p.Kind, out)
	}
}

type buffer struct{ b []byte }

func (w *buffer) Write(p []byte) (int, error) { w.b = append(w.b, p...); return len(p), nil }
func (w *buffer) String() string              { return string(w.b) }
