//go:build windows

package source

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLiveRepeatCopyBenchmark copies a generated tree shaped like a real
// project with a large art folder (18,000 small images, a few hundred
// source files) three times: cold, unchanged, and with 5 source files and 3
// images changed, and logs time, files copied and linked, and bytes
// written. The unchanged copy is also timed with every file copied, as
// before linking. Opt-in with NEXTSERVER_LIVE_TESTS=1 (about 300 MB in a
// temporary folder, removed afterwards).
func TestLiveRepeatCopyBenchmark(t *testing.T) {
	if os.Getenv("NEXTSERVER_LIVE_TESTS") != "1" {
		t.Skip("set NEXTSERVER_LIVE_TESTS=1 to copy a generated 300 MB tree")
	}
	src, root := t.TempDir(), t.TempDir()
	rng := rand.New(rand.NewPCG(1, 2))
	write := func(rel string, size int) {
		p := filepath.Join(src, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		b := make([]byte, size)
		for i := 0; i+8 <= len(b); i += 8 {
			v := rng.Uint64()
			for k := 0; k < 8; k++ {
				b[i+k] = byte(v >> (8 * k))
			}
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Now()
	const images = 18000
	for i := 0; i < images; i++ {
		ext := []string{".png", ".jpg", ".webp"}[i%3]
		write(fmt.Sprintf("tools/art/editions/%03d/%05d%s", i/200, i, ext), 8<<10+rng.IntN(16<<10))
	}
	for i := 0; i < 300; i++ {
		ext := []string{".ts", ".tsx", ".json", ".css", ".svg"}[i%5]
		write(fmt.Sprintf("src/mod%02d/file%03d%s", i/20, i, ext), 1<<10+rng.IntN(12<<10))
	}
	write("package.json", 600)
	write("pnpm-lock.yaml", 200<<10)
	t.Logf("generated %d files in %s", images+302, time.Since(t0).Round(time.Millisecond))

	run := func(name, prev string, opt FetchOptions) string {
		start := time.Now()
		res, dest := copyRelease(t, root, name, src, prev, opt)
		t.Logf("%-28s %8s  copied %6d files (%7.1f MB written), linked %6d files (%7.1f MB)", name,
			time.Since(start).Round(time.Millisecond), res.Files-res.Linked, float64(res.Bytes-res.LinkedBytes)/(1<<20),
			res.Linked, float64(res.LinkedBytes)/(1<<20))
		return dest
	}
	r1 := run("1 cold", "", FetchOptions{})
	r2 := run("2 unchanged", r1, FetchOptions{})
	run("2 unchanged, copy every file", r1, FetchOptions{CopyAll: true})
	for i := 0; i < 5; i++ {
		write(fmt.Sprintf("src/mod%02d/file%03d.ts", i, i*20), 2<<10)
	}
	for i := 0; i < 3; i++ {
		write(fmt.Sprintf("tools/art/editions/%03d/%05d.png", i, i*201-(i*201)%3), 20<<10)
	}
	run("3 changed 5 src + 3 images", r2, FetchOptions{})
}
