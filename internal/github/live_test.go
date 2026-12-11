package github

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nextserver/internal/detect"
	"nextserver/internal/source"
)

func live(t *testing.T) {
	if os.Getenv("NEXTSERVER_LIVE_TESTS") != "1" {
		t.Skip("set NEXTSERVER_LIVE_TESTS=1 to talk to github.com")
	}
}

// TestLiveDeviceCode asks GitHub for a real device code with the
// compiled-in client ID and checks the answer's shape. The code is never
// polled, so it expires unused after 15 minutes.
func TestLiveDeviceCode(t *testing.T) {
	live(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dc, err := (&Client{}).StartDevice(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if dc.VerificationURI != "https://github.com/login/device" || len(dc.UserCode) != 9 || dc.UserCode[4] != '-' || dc.DeviceCode == "" {
		t.Fatalf("device code answer: uri %q, user code %q", dc.VerificationURI, dc.UserCode)
	}
	if dc.ExpiresIn < 10*time.Minute || dc.Interval < time.Second {
		t.Fatalf("expires in %v, interval %v", dc.ExpiresIn, dc.Interval)
	}
	t.Logf("device code issued: %s, expires in %v, interval %v (abandoned)", dc.VerificationURI, dc.ExpiresIn, dc.Interval)
}

// Public repository and commit used by TestLivePublicArchive (small,
// Next.js, pnpm).
const (
	livePublicRepo   = "https://github.com/vercel/nextjs-postgres-auth-starter"
	livePublicCommit = "fde8ecf1da9337223081f70cf88b420060039d6e"
)

// TestLivePublicArchive fetches a small public repository's archive at a
// pinned commit anonymously and runs inspection on it.
func TestLivePublicArchive(t *testing.T) {
	live(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	g := &source.GitHub{}
	spec, err := source.ParseGitHubURL(livePublicRepo, "")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	rev, err := g.ResolveCommit(ctx, spec, livePublicCommit)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "rel")
	res, err := g.Fetch(ctx, rev, dest, source.FetchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ref != livePublicCommit || res.Files == 0 {
		t.Fatalf("%+v", res)
	}
	det, err := detect.Detect(dest, "", detect.Overrides{PickApp: true})
	if err != nil {
		t.Fatal(err)
	}
	if det.Type != "nextjs" || det.Blocking() != nil {
		t.Fatalf("inspection: type %q, problems %+v", det.Type, det.Problems)
	}
	t.Logf("%s@%s (%q by %s): %d files, %d bytes in %s; inspected as %s with %s, install %q, build %q, start %q",
		strings.TrimPrefix(livePublicRepo, "https://github.com/"), livePublicCommit[:7], rev.Commit.Message, rev.Commit.Author,
		res.Files, res.Bytes, time.Since(t0).Round(time.Millisecond), det.Type, det.PackageManager, det.InstallCommand, det.BuildCommand, det.StartCommand)
}
