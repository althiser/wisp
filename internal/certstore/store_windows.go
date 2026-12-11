//go:build windows

package certstore

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	crypt32                               = windows.NewLazySystemDLL("crypt32.dll")
	procCertGetCertificateContextProperty = crypt32.NewProc("CertGetCertificateContextProperty")
)

const (
	certKeyProvInfoPropID  = 2  // CERT_KEY_PROV_INFO_PROP_ID
	certFriendlyNamePropID = 11 // CERT_FRIENDLY_NAME_PROP_ID
	hcceLocalMachine       = 1  // HCCE_LOCAL_MACHINE
)

func openStore(s Store) (windows.Handle, error) {
	name := s.Name
	if name == "" {
		name = "My"
	}
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	loc := uint32(windows.CERT_SYSTEM_STORE_LOCAL_MACHINE)
	if s.Location == CurrentUser {
		loc = windows.CERT_SYSTEM_STORE_CURRENT_USER
	}
	h, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM_W, 0, 0,
		loc|windows.CERT_STORE_READONLY_FLAG|windows.CERT_STORE_OPEN_EXISTING_FLAG, uintptr(unsafe.Pointer(n)))
	if err != nil {
		return 0, fmt.Errorf("open the %s certificate store: %w", s, err)
	}
	return h, nil
}

func encoded(ctx *windows.CertContext) []byte {
	return append([]byte(nil), unsafe.Slice(ctx.EncodedCert, ctx.Length)...)
}

func property(ctx *windows.CertContext, id uint32) ([]byte, bool) {
	var size uint32
	r, _, _ := procCertGetCertificateContextProperty.Call(uintptr(unsafe.Pointer(ctx)), uintptr(id), 0, uintptr(unsafe.Pointer(&size)))
	if r == 0 {
		return nil, false
	}
	if size == 0 {
		return nil, true
	}
	buf := make([]byte, size)
	r, _, _ = procCertGetCertificateContextProperty.Call(uintptr(unsafe.Pointer(ctx)), uintptr(id), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r == 0 {
		return nil, false
	}
	return buf[:size], true
}

func describeContext(ctx *windows.CertContext) (Cert, bool) {
	leaf, err := x509.ParseCertificate(encoded(ctx))
	if err != nil {
		return Cert{}, false
	}
	c := Describe(leaf)
	_, c.HasKey = property(ctx, certKeyProvInfoPropID)
	if fn, ok := property(ctx, certFriendlyNamePropID); ok && len(fn) >= 2 {
		u := unsafe.Slice((*uint16)(unsafe.Pointer(&fn[0])), len(fn)/2)
		c.FriendlyName = windows.UTF16ToString(u)
	}
	return c, true
}

// List returns every certificate in the store that Go can parse.
func List(s Store) ([]Cert, error) {
	h, err := openStore(s)
	if err != nil {
		return nil, err
	}
	defer windows.CertCloseStore(h, 0)
	var out []Cert
	var ctx *windows.CertContext
	for {
		ctx, err = windows.CertEnumCertificatesInStore(h, ctx)
		if err != nil || ctx == nil {
			break
		}
		if c, ok := describeContext(ctx); ok {
			out = append(out, c)
		}
	}
	return out, nil
}

// find returns a duplicated context of the certificate with thumbprint
// (free it with CertFreeCertificateContext).
func find(s Store, thumbprint string) (*windows.CertContext, error) {
	want := NormalizeThumbprint(thumbprint)
	h, err := openStore(s)
	if err != nil {
		return nil, err
	}
	defer windows.CertCloseStore(h, 0)
	var ctx *windows.CertContext
	for {
		ctx, err = windows.CertEnumCertificatesInStore(h, ctx)
		if err != nil || ctx == nil {
			return nil, ErrNotFound
		}
		if Thumbprint(unsafe.Slice(ctx.EncodedCert, ctx.Length)) == want {
			dup := windows.CertDuplicateCertificateContext(ctx)
			windows.CertFreeCertificateContext(ctx) // ends the enumeration
			return dup, nil
		}
	}
}

// Load returns the certificate with thumbprint as a tls.Certificate: the
// leaf and the intermediate certificates Windows builds a chain with (the
// machine's stores for LocalMachine; the root is left out), and a
// crypto.Signer that signs with the key where it is (CNG, NCrypt). A key
// marked non-exportable works. The signer's handle is freed when the
// certificate is garbage collected.
func Load(s Store, thumbprint string) (*tls.Certificate, error) {
	ctx, err := find(s, thumbprint)
	if err != nil {
		return nil, err
	}
	defer windows.CertFreeCertificateContext(ctx)
	leaf, err := x509.ParseCertificate(encoded(ctx))
	if err != nil {
		return nil, fmt.Errorf("read the certificate: %w", err)
	}
	signer, err := newSigner(ctx, leaf.PublicKey)
	if err != nil {
		return nil, err
	}
	chain := [][]byte{leaf.Raw}
	if inter, err := chainOf(s, ctx); err == nil {
		chain = append(chain, inter...)
	}
	return &tls.Certificate{Certificate: chain, PrivateKey: signer, Leaf: leaf}, nil
}

// chainOf builds ctx's chain with Windows and returns the certificates
// between the leaf and the root (the root, if self-signed, is left out:
// clients have it or do not trust it anyway).
func chainOf(s Store, ctx *windows.CertContext) ([][]byte, error) {
	engine := windows.Handle(0)
	if s.Location == LocalMachine {
		engine = hcceLocalMachine
	}
	para := windows.CertChainPara{}
	para.Size = uint32(unsafe.Sizeof(para))
	var chain *windows.CertChainContext
	if err := windows.CertGetCertificateChain(engine, ctx, nil, ctx.Store, &para, 0, 0, &chain); err != nil {
		return nil, err
	}
	defer windows.CertFreeCertificateChain(chain)
	if chain.ChainCount == 0 || chain.Chains == nil {
		return nil, errors.New("no chain")
	}
	simple := unsafe.Slice(chain.Chains, chain.ChainCount)[0]
	if simple == nil || simple.NumElements == 0 {
		return nil, errors.New("empty chain")
	}
	elems := unsafe.Slice(simple.Elements, simple.NumElements)
	var out [][]byte
	for i, el := range elems {
		if i == 0 || el == nil || el.CertContext == nil {
			continue
		}
		if i == len(elems)-1 && el.TrustStatus.InfoStatus&windows.CERT_TRUST_IS_SELF_SIGNED != 0 {
			break
		}
		out = append(out, encoded(el.CertContext))
	}
	return out, nil
}
