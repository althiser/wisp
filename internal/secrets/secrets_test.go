//go:build windows

package secrets

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestSealOpenRoundTripAndAAD(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	b, err := NewBox(key)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := b.Seal([]byte("hunter2"), []byte("env/1/PASSWORD"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, []byte("hunter2")) {
		t.Fatal("ciphertext contains plaintext")
	}
	pt, err := b.Open(ct, []byte("env/1/PASSWORD"))
	if err != nil || string(pt) != "hunter2" {
		t.Fatalf("open: %q %v", pt, err)
	}
	ct2, _ := b.Seal([]byte("hunter2"), []byte("env/1/PASSWORD"))
	if bytes.Equal(ct, ct2) {
		t.Fatal("nonce reuse: identical ciphertexts")
	}
	if _, err := b.Open(ct, []byte("env/2/PASSWORD")); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong AAD: want ErrDecrypt, got %v", err)
	}
	empty, _ := b.Seal(nil, nil)
	if pt, err := b.Open(empty, nil); err != nil || len(pt) != 0 {
		t.Fatalf("empty: %v %v", pt, err)
	}
}

func TestTamperDetection(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	b, _ := NewBox(key)
	ct, _ := b.Seal([]byte("some secret value"), nil)
	for i := 1; i < len(ct); i++ { // every byte after the version byte
		bad := bytes.Clone(ct)
		bad[i] ^= 0x01
		if _, err := b.Open(bad, nil); !errors.Is(err, ErrDecrypt) {
			t.Fatalf("flip at %d not detected: %v", i, err)
		}
	}
	if _, err := b.Open(ct[:len(ct)-1], nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("truncation not detected: %v", err)
	}
	bad := bytes.Clone(ct)
	bad[0] = 9
	if _, err := b.Open(bad, nil); err == nil {
		t.Fatal("unknown version accepted")
	}
}

func TestWrongKeyFails(t *testing.T) {
	k1, k2 := make([]byte, 32), make([]byte, 32)
	rand.Read(k1)
	rand.Read(k2)
	b1, _ := NewBox(k1)
	b2, _ := NewBox(k2)
	ct, _ := b1.Seal([]byte("x"), nil)
	if _, err := b2.Open(ct, nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("want ErrDecrypt, got %v", err)
	}
	if _, err := NewBox(k1[:16]); err == nil {
		t.Fatal("short key accepted")
	}
}

func TestLoadOrCreatePersistsKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.key")
	b1, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	ct, _ := b1.Seal([]byte("persist me"), []byte("aad"))
	b2, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := b2.Open(ct, []byte("aad")); err != nil || string(pt) != "persist me" {
		t.Fatalf("reloaded key differs: %q %v", pt, err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw[:4]) != fileMagic || raw[4] != fileVersion || raw[5] != wrapDPAPIUser {
		t.Fatalf("bad header % x", raw[:12])
	}
	// The raw key must not appear in the file: unwrap and search for it.
	key, err := loadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, key) {
		t.Fatal("key stored in plain text")
	}
}

func TestConcurrentCreateAgrees(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.key")
	const n = 8
	boxes := make([]*Box, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); boxes[i], errs[i] = LoadOrCreate(path) }(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	ct, _ := boxes[0].Seal([]byte("same"), nil)
	for i := 1; i < n; i++ {
		if _, err := boxes[i].Open(ct, nil); err != nil {
			t.Fatalf("box %d has a different key: %v", i, err)
		}
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*.tmp"))
	if len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

// TestLoadWaitsOutSharingViolation holds the key file open exclusively (as
// an antivirus scan or the creator's rename can for a moment) and checks that
// a load waits for it instead of failing.
func TestLoadWaitsOutSharingViolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.key")
	b1, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := windows.UTF16PtrFromString(path)
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.DELETE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(200 * time.Millisecond)
		windows.CloseHandle(h)
		close(released)
	}()
	b2, err := LoadOrCreate(path)
	<-released
	if err != nil {
		t.Fatalf("load during exclusive open: %v", err)
	}
	ct, _ := b1.Seal([]byte("x"), nil)
	if _, err := b2.Open(ct, nil); err != nil {
		t.Fatal("different key after retry")
	}

	// A handle that is never released still fails, with the real cause.
	h, err = windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	old := shareRetry
	shareRetry = 100 * time.Millisecond
	defer func() { shareRetry = old }()
	if _, err := LoadOrCreate(path); !errors.Is(err, ErrKeyFile) || !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("want ErrKeyFile wrapping a sharing violation, got %v", err)
	}
}

func TestCorruptKeyFile(t *testing.T) {
	dir := t.TempDir()
	cases := map[string][]byte{
		"magic":     []byte("XXXX\x01\x01\x00\x00\x00\x00\x00\x00"),
		"version":   []byte("NXSK\x09\x01\x00\x00\x00\x00\x00\x00"),
		"truncated": []byte("NXSK\x01\x01\x00\x00\x10\x00\x00\x00abc"),
		"dpapi":     []byte("NXSK\x01\x01\x00\x00\x03\x00\x00\x00abc"),
		"wrap":      []byte("NXSK\x01\x07\x00\x00\x00\x00\x00\x00"),
		"short":     []byte("NX"),
	}
	for name, data := range cases {
		p := filepath.Join(dir, name+".key")
		os.WriteFile(p, data, 0o600)
		if _, err := LoadOrCreate(p); !errors.Is(err, ErrKeyFile) {
			t.Errorf("%s: want ErrKeyFile, got %v", name, err)
		}
	}
}

func TestKeyFileACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.key")
	if _, err := LoadOrCreate(path); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	ctl, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	if ctl&windows.SE_DACL_PROTECTED == 0 {
		t.Fatal("DACL is not protected (inherits from parent)")
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			t.Fatalf("unexpected ACE type %d", ace.Header.AceType)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		got = append(got, sid.String())
	}
	me, _ := currentUserSID()
	want := []string{"S-1-5-18", "S-1-5-32-544"}
	if s := me.String(); s != "S-1-5-18" {
		want = append(want, s)
	}
	sort.Strings(got)
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("ACEs %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("ACEs %v, want %v", got, want)
		}
	}
}
