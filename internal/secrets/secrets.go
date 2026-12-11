//go:build windows

package secrets

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	keySize        = 32
	fileMagic      = "NXSK"
	fileVersion    = 1
	wrapDPAPIUser  = 1
	wrapPassphrase = 2 // reserved: passphrase-wrapped export (not implemented yet)
	headerSize     = 12
	cipherVersion  = 1
	nonceSize      = 12
	maxPayload     = 1 << 16
)

// dpapiEntropy is fixed secondary entropy so a DPAPI blob made by another
// program for the same account cannot be substituted for our key file.
const dpapiEntropy = "NextServer data key v1"

// ErrDecrypt is returned when a ciphertext fails authentication: wrong key,
// wrong associated data, or tampering.
var ErrDecrypt = errors.New("secrets: decryption failed (wrong key or tampered data)")

// ErrKeyFile wraps failures to read or parse the key file.
var ErrKeyFile = errors.New("secrets: bad key file")

// Box encrypts and decrypts values with the data key. It is safe for
// concurrent use.
type Box struct {
	aead cipher.AEAD
}

// NewBox returns a Box for a raw 32-byte key.
func NewBox(key []byte) (*Box, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("secrets: key must be %d bytes, got %d", keySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secrets: create cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("secrets: create GCM: %w", err)
	}
	return &Box{aead: aead}, nil
}

func additional(aad []byte) []byte {
	return append([]byte{cipherVersion}, aad...)
}

// Seal encrypts plaintext, binding it to aad (which may be nil).
func (b *Box) Seal(plaintext, aad []byte) ([]byte, error) {
	out := make([]byte, 1+nonceSize, 1+nonceSize+len(plaintext)+b.aead.Overhead())
	out[0] = cipherVersion
	if _, err := rand.Read(out[1 : 1+nonceSize]); err != nil {
		return nil, fmt.Errorf("secrets: generate nonce: %w", err)
	}
	return b.aead.Seal(out, out[1:1+nonceSize], plaintext, additional(aad)), nil
}

// Open decrypts a value produced by Seal with the same aad.
func (b *Box) Open(ciphertext, aad []byte) ([]byte, error) {
	if len(ciphertext) < 1+nonceSize+b.aead.Overhead() {
		return nil, ErrDecrypt
	}
	if ciphertext[0] != cipherVersion {
		return nil, fmt.Errorf("secrets: unsupported ciphertext version %d", ciphertext[0])
	}
	pt, err := b.aead.Open(nil, ciphertext[1:1+nonceSize], ciphertext[1+nonceSize:], additional(aad))
	if err != nil {
		return nil, ErrDecrypt
	}
	return pt, nil
}

// LoadOrCreate returns a Box for the key in path, generating and storing a
// new key if the file does not exist. The parent folder must exist.
func LoadOrCreate(path string) (*Box, error) {
	key, err := loadKey(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := createKeyFile(path); err != nil {
			return nil, err
		}
		key, err = loadKey(path)
	}
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return NewBox(key)
}

// shareRetry bounds how long loadKey waits out a sharing violation on the
// key file.
var shareRetry = 3 * time.Second

// readKeyFile reads the key file, sharing delete access and retrying while
// another handle blocks it. Both happen for real on Windows: the creator's
// MoveFileEx holds the file open with DELETE access for a moment after the
// rename, so a second process (or goroutine) that opens it without
// FILE_SHARE_DELETE in that window gets ERROR_SHARING_VIOLATION; antivirus and
// the indexer can briefly open a new file exclusively.
func readKeyFile(path string) ([]byte, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(shareRetry)
	wait := 5 * time.Millisecond
	for {
		h, err := windows.CreateFile(p, windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err == nil {
			f := os.NewFile(uintptr(h), path)
			defer f.Close()
			return io.ReadAll(io.LimitReader(f, headerSize+maxPayload+1))
		}
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
		}
		busy := errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
		if !busy || time.Now().After(deadline) {
			return nil, &os.PathError{Op: "open", Path: path, Err: err}
		}
		time.Sleep(wait)
		if wait < 100*time.Millisecond {
			wait *= 2
		}
	}
}

func loadKey(path string) ([]byte, error) {
	raw, err := readKeyFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: read %s: %w", ErrKeyFile, path, err)
	}
	if len(raw) < headerSize || string(raw[:4]) != fileMagic {
		return nil, fmt.Errorf("%w: %s is not a NextServer key file", ErrKeyFile, path)
	}
	if raw[4] != fileVersion {
		return nil, fmt.Errorf("%w: %s has unsupported version %d", ErrKeyFile, path, raw[4])
	}
	n := binary.LittleEndian.Uint32(raw[8:12])
	if int(n) != len(raw)-headerSize {
		return nil, fmt.Errorf("%w: %s is truncated", ErrKeyFile, path)
	}
	payload := raw[headerSize:]
	switch raw[5] {
	case wrapDPAPIUser:
		key, err := dpapiUnprotect(payload)
		if err != nil {
			return nil, fmt.Errorf("%w: unwrap %s with DPAPI (was it created by another account or machine?): %v", ErrKeyFile, path, err)
		}
		if len(key) != keySize {
			clear(key)
			return nil, fmt.Errorf("%w: %s holds a %d-byte key", ErrKeyFile, path, len(key))
		}
		return key, nil
	case wrapPassphrase:
		return nil, fmt.Errorf("%w: %s is passphrase-wrapped; import it first", ErrKeyFile, path)
	default:
		return nil, fmt.Errorf("%w: %s uses unknown wrapping %d", ErrKeyFile, path, raw[5])
	}
}

func createKeyFile(path string) error {
	key := make([]byte, keySize)
	defer clear(key)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("secrets: generate data key: %w", err)
	}
	wrapped, err := dpapiProtect(key)
	if err != nil {
		return fmt.Errorf("secrets: wrap data key with DPAPI: %w", err)
	}
	if len(wrapped) > maxPayload {
		return fmt.Errorf("secrets: DPAPI blob unexpectedly large (%d bytes)", len(wrapped))
	}
	var buf bytes.Buffer
	buf.WriteString(fileMagic)
	buf.Write([]byte{fileVersion, wrapDPAPIUser, 0, 0})
	binary.Write(&buf, binary.LittleEndian, uint32(len(wrapped)))
	buf.Write(wrapped)

	sa, err := keyFileSecurity()
	if err != nil {
		return err
	}
	var rnd [8]byte
	rand.Read(rnd[:])
	tmp := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.%x.tmp", filepath.Base(path), rnd))
	if err := writeNewFile(tmp, buf.Bytes(), sa); err != nil {
		return fmt.Errorf("secrets: write %s: %w", tmp, err)
	}
	// MoveFileEx without REPLACE_EXISTING fails if another process created the
	// key first; theirs wins and ours is discarded. The DACL travels with the file.
	from, _ := windows.UTF16PtrFromString(tmp)
	to, _ := windows.UTF16PtrFromString(path)
	if err := windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH); err != nil {
		os.Remove(tmp)
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
			return nil
		}
		return fmt.Errorf("secrets: install key file %s: %w", path, err)
	}
	return nil
}

func writeNewFile(path string, data []byte, sa *windows.SecurityAttributes) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, sa, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), path)
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}

// KeyFileDACL returns the SDDL DACL applied to the key file: protected (no
// inheritance), full control for SYSTEM, Administrators and the running
// account only.
func KeyFileDACL() (string, error) {
	sid, err := currentUserSID()
	if err != nil {
		return "", err
	}
	d := "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	if s := sid.String(); s != "S-1-5-18" && s != "S-1-5-32-544" {
		d += "(A;;FA;;;" + s + ")"
	}
	return d, nil
}

func keyFileSecurity() (*windows.SecurityAttributes, error) {
	sddl, err := KeyFileDACL()
	if err != nil {
		return nil, err
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, fmt.Errorf("secrets: build key file security descriptor: %w", err)
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	return sa, nil
}

func currentUserSID() (*windows.SID, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("secrets: read current account: %w", err)
	}
	return tu.User.Sid.Copy()
}

func blob(b []byte) *windows.DataBlob {
	if len(b) == 0 {
		return &windows.DataBlob{}
	}
	return &windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
}

func dpapiProtect(plain []byte) ([]byte, error) {
	entropy := []byte(dpapiEntropy)
	var out windows.DataBlob
	// Flags: UI_FORBIDDEN only. Never CRYPTPROTECT_LOCAL_MACHINE.
	if err := windows.CryptProtectData(blob(plain), nil, blob(entropy), 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return bytes.Clone(unsafe.Slice(out.Data, out.Size)), nil
}

func dpapiUnprotect(wrapped []byte) ([]byte, error) {
	entropy := []byte(dpapiEntropy)
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(blob(wrapped), nil, blob(entropy), 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	s := unsafe.Slice(out.Data, out.Size)
	key := bytes.Clone(s)
	clear(s)
	return key, nil
}
