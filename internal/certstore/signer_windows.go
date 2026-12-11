//go:build windows

package certstore

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"encoding/asn1"
	"errors"
	"fmt"
	"io"
	"math/big"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ncrypt               = windows.NewLazySystemDLL("ncrypt.dll")
	procNCryptSignHash   = ncrypt.NewProc("NCryptSignHash")
	procNCryptFreeObject = ncrypt.NewProc("NCryptFreeObject")
)

const (
	bcryptPadPKCS1   = 0x2  // BCRYPT_PAD_PKCS1
	bcryptPadPSS     = 0x8  // BCRYPT_PAD_PSS
	ncryptSilentFlag = 0x40 // NCRYPT_SILENT_FLAG
)

type pkcs1PaddingInfo struct {
	algID *uint16
}

type pssPaddingInfo struct {
	algID *uint16
	salt  uint32
}

// signer signs with a CNG key handle. It never sees the key itself.
type signer struct {
	h   uintptr // NCRYPT_KEY_HANDLE
	pub crypto.PublicKey
}

// newSigner opens ctx's private key through CNG. Windows does not show any
// prompt (silent) and the key never leaves the key storage provider.
func newSigner(ctx *windows.CertContext, pub crypto.PublicKey) (*signer, error) {
	switch pub.(type) {
	case *rsa.PublicKey, *ecdsa.PublicKey:
	default:
		return nil, fmt.Errorf("the certificate's key type (%T) is not supported; use an RSA or ECDSA certificate", pub)
	}
	var h windows.Handle
	var spec uint32
	var mustFree bool
	err := windows.CryptAcquireCertificatePrivateKey(ctx,
		windows.CRYPT_ACQUIRE_ONLY_NCRYPT_KEY_FLAG|windows.CRYPT_ACQUIRE_SILENT_FLAG, nil, &h, &spec, &mustFree)
	if err != nil {
		return nil, fmt.Errorf("open the certificate's private key: %w", err)
	}
	if spec != windows.CERT_NCRYPT_KEY_SPEC {
		if mustFree {
			windows.CryptReleaseContext(h, 0)
		}
		return nil, errors.New("the certificate's private key is not a CNG key")
	}
	s := &signer{h: uintptr(h), pub: pub}
	if mustFree {
		runtime.AddCleanup(s, func(h uintptr) { procNCryptFreeObject.Call(h) }, s.h)
	}
	return s, nil
}

func (s *signer) Public() crypto.PublicKey { return s.pub }

func hashAlg(h crypto.Hash) (*uint16, error) {
	var name string
	switch h {
	case crypto.SHA1:
		name = "SHA1"
	case crypto.SHA256:
		name = "SHA256"
	case crypto.SHA384:
		name = "SHA384"
	case crypto.SHA512:
		name = "SHA512"
	default:
		return nil, fmt.Errorf("hash %v is not supported", h)
	}
	return windows.UTF16PtrFromString(name)
}

// Sign implements crypto.Signer: RSA PKCS #1 v1.5 and PSS, and ECDSA
// (returned ASN.1-encoded as Go expects).
func (s *signer) Sign(_ io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	if len(digest) == 0 {
		return nil, errors.New("empty digest")
	}
	var padding unsafe.Pointer
	var flags uint32 = ncryptSilentFlag
	var keep any
	switch s.pub.(type) {
	case *rsa.PublicKey:
		alg, err := hashAlg(opts.HashFunc())
		if err != nil {
			return nil, err
		}
		if pss, ok := opts.(*rsa.PSSOptions); ok {
			salt := pss.SaltLength
			if salt == rsa.PSSSaltLengthEqualsHash || salt == rsa.PSSSaltLengthAuto {
				salt = opts.HashFunc().Size()
			}
			p := &pssPaddingInfo{algID: alg, salt: uint32(salt)}
			padding, keep, flags = unsafe.Pointer(p), p, flags|bcryptPadPSS
		} else {
			p := &pkcs1PaddingInfo{algID: alg}
			padding, keep, flags = unsafe.Pointer(p), p, flags|bcryptPadPKCS1
		}
	case *ecdsa.PublicKey:
	}
	sig, err := s.signHash(padding, digest, flags)
	runtime.KeepAlive(keep)
	if err != nil {
		return nil, err
	}
	if _, ok := s.pub.(*ecdsa.PublicKey); ok {
		half := len(sig) / 2
		r, ss := new(big.Int).SetBytes(sig[:half]), new(big.Int).SetBytes(sig[half:])
		return asn1.Marshal(struct{ R, S *big.Int }{r, ss})
	}
	return sig, nil
}

func (s *signer) signHash(padding unsafe.Pointer, digest []byte, flags uint32) ([]byte, error) {
	var size uint32
	r, _, _ := procNCryptSignHash.Call(s.h, uintptr(padding), uintptr(unsafe.Pointer(&digest[0])), uintptr(len(digest)),
		0, 0, uintptr(unsafe.Pointer(&size)), uintptr(flags))
	if r != 0 {
		return nil, fmt.Errorf("sign with the certificate's key: %w", syscall.Errno(r))
	}
	sig := make([]byte, size)
	r, _, _ = procNCryptSignHash.Call(s.h, uintptr(padding), uintptr(unsafe.Pointer(&digest[0])), uintptr(len(digest)),
		uintptr(unsafe.Pointer(&sig[0])), uintptr(size), uintptr(unsafe.Pointer(&size)), uintptr(flags))
	runtime.KeepAlive(s)
	if r != 0 {
		return nil, fmt.Errorf("sign with the certificate's key: %w", syscall.Errno(r))
	}
	return sig[:size], nil
}
