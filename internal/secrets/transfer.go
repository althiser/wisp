package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Secrets export file (SPEC section 8, "Migration"). It carries values
// sealed with a key derived from a passphrase the user types; the
// passphrase is never stored. All integers little-endian:
//
//	0   "NXSX"            magic
//	4   uint8  version    = 1
//	5   uint8  kdf        = 1 (argon2id)
//	6   uint16 reserved   = 0
//	8   uint32 time       argon2id passes
//	12  uint32 memory     KiB
//	16  uint8  threads
//	17  uint8  saltLen    = 16
//	18  salt[16]
//	34  check[16]         HMAC-SHA256(checkKey, "nextserver passphrase check")[:16]
//	50  nonce[12]
//	62  AES-256-GCM(payload), additional data = bytes 0..61
//
// argon2id(passphrase, salt) gives 64 bytes: the first 32 are the AES key,
// the last 32 the check key. The check tells a wrong passphrase
// (ErrWrongPassphrase) from a damaged or altered file (ErrCorruptExport);
// the whole header is authenticated by GCM.
const (
	exportMagic      = "NXSX"
	ExportVersion    = 1
	exportHeaderSize = 62
	// MinPassphraseLength is the shortest passphrase Export accepts.
	MinPassphraseLength = 12
	maxExportPayload    = 32 << 20
)

// Default key derivation cost (about a quarter of a second, 64 MiB).
const (
	DefaultExportTime    = 3
	DefaultExportMemory  = 64 * 1024
	DefaultExportThreads = 4
)

// Export errors.
var (
	ErrWrongPassphrase = errors.New("the passphrase is wrong")
	ErrCorruptExport   = errors.New("the file is not a NextServer secrets export, or it is damaged")
	ErrExportVersion   = errors.New("the file was made by a newer NextServer")
	ErrWeakPassphrase  = fmt.Errorf("use a passphrase of at least %d characters", MinPassphraseLength)
)

// ExportParams are the key derivation settings (zero fields: defaults).
type ExportParams struct {
	Time, Memory uint32
	Threads      uint8
}

func (p ExportParams) withDefaults() ExportParams {
	if p.Time == 0 {
		p.Time = DefaultExportTime
	}
	if p.Memory == 0 {
		p.Memory = DefaultExportMemory
	}
	if p.Threads == 0 {
		p.Threads = DefaultExportThreads
	}
	return p
}

func deriveExportKeys(pass string, salt []byte, p ExportParams) (enc, check []byte) {
	k := argon2.IDKey([]byte(pass), salt, p.Time, p.Memory, p.Threads, 64)
	mac := hmac.New(sha256.New, k[32:])
	mac.Write([]byte("nextserver passphrase check"))
	return k[:32], mac.Sum(nil)[:16]
}

// CheckPassphrase returns ErrWeakPassphrase for a passphrase shorter than
// MinPassphraseLength characters.
func CheckPassphrase(pass string) error {
	if utf8.RuneCountInString(pass) < MinPassphraseLength {
		return ErrWeakPassphrase
	}
	return nil
}

// SealExport encrypts payload with the passphrase. The result is the whole
// file; nothing is written to disk.
func SealExport(payload []byte, pass string, p ExportParams) ([]byte, error) {
	if err := CheckPassphrase(pass); err != nil {
		return nil, err
	}
	if len(payload) > maxExportPayload {
		return nil, errors.New("the export is too large")
	}
	p = p.withDefaults()
	hdr := make([]byte, exportHeaderSize)
	copy(hdr, exportMagic)
	hdr[4], hdr[5] = ExportVersion, 1
	binary.LittleEndian.PutUint32(hdr[8:], p.Time)
	binary.LittleEndian.PutUint32(hdr[12:], p.Memory)
	hdr[16], hdr[17] = p.Threads, 16
	if _, err := rand.Read(hdr[18:34]); err != nil {
		return nil, err
	}
	if _, err := rand.Read(hdr[50:62]); err != nil {
		return nil, err
	}
	enc, check := deriveExportKeys(pass, hdr[18:34], p)
	copy(hdr[34:50], check)
	block, err := aes.NewCipher(enc)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Seal(hdr, hdr[50:62], payload, hdr), nil
}

// OpenExport decrypts a file made by SealExport. Errors: ErrCorruptExport
// (not an export, truncated, unreasonable settings, or altered),
// ErrExportVersion, ErrWrongPassphrase.
func OpenExport(file []byte, pass string) ([]byte, error) {
	if len(file) < exportHeaderSize+16 || string(file[:4]) != exportMagic {
		return nil, ErrCorruptExport
	}
	if file[4] != ExportVersion {
		if file[4] > ExportVersion {
			return nil, ErrExportVersion
		}
		return nil, ErrCorruptExport
	}
	if file[5] != 1 || file[17] != 16 || len(file) > maxExportPayload+exportHeaderSize+16 {
		return nil, ErrCorruptExport
	}
	p := ExportParams{Time: binary.LittleEndian.Uint32(file[8:]), Memory: binary.LittleEndian.Uint32(file[12:]), Threads: file[16]}
	// Bounds keep a crafted file from taking the machine down.
	if p.Time < 1 || p.Time > 16 || p.Memory < 8*1024 || p.Memory > 1024*1024 || p.Threads < 1 || p.Threads > 64 {
		return nil, ErrCorruptExport
	}
	hdr := file[:exportHeaderSize]
	enc, check := deriveExportKeys(pass, hdr[18:34], p)
	if !hmac.Equal(check, hdr[34:50]) {
		return nil, ErrWrongPassphrase
	}
	block, err := aes.NewCipher(enc)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	pt, err := gcm.Open(nil, hdr[50:62], file[exportHeaderSize:], hdr)
	if err != nil {
		return nil, ErrCorruptExport
	}
	return pt, nil
}
