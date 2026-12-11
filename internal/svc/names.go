//go:build windows

package svc

import (
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows"

	"nextserver/internal/paths"
)

// ControlServiceName is the LocalSystem control service.
const ControlServiceName = "NextServer"

// WorkerPrefix starts every per-site worker service name. Site names are
// lower-case letters, digits and single inner hyphens (paths.ValidateSiteName),
// so prefix+site is unique, valid as a service name and reversible.
const WorkerPrefix = "NextServer-site-"

// WorkerServiceName returns the worker service name for site.
func WorkerServiceName(site string) (string, error) {
	if err := paths.ValidateSiteName(site); err != nil {
		return "", err
	}
	return WorkerPrefix + site, nil
}

// SiteFromWorkerServiceName reverses WorkerServiceName. Service names are
// case-insensitive, so the prefix is matched without case.
func SiteFromWorkerServiceName(name string) (string, bool) {
	if len(name) <= len(WorkerPrefix) || !strings.EqualFold(name[:len(WorkerPrefix)], WorkerPrefix) {
		return "", false
	}
	site := strings.ToLower(name[len(WorkerPrefix):])
	if paths.ValidateSiteName(site) != nil {
		return "", false
	}
	return site, true
}

// WorkerAccount is the virtual account a site's worker runs as.
func WorkerAccount(site string) (string, error) {
	n, err := WorkerServiceName(site)
	if err != nil {
		return "", err
	}
	return `NT SERVICE\` + n, nil
}

// ServiceSIDString computes the service SID of a service name before the
// service exists: S-1-5-80- followed by SHA-1(UTF-16LE(upper(name))) as five
// little-endian DWORDs (verified against sc showsid in spike S8).
func ServiceSIDString(name string) string {
	u := utf16.Encode([]rune(strings.ToUpper(name)))
	b := make([]byte, len(u)*2)
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[i*2:], c)
	}
	h := sha1.Sum(b)
	var sb strings.Builder
	sb.WriteString("S-1-5-80")
	for i := 0; i < 5; i++ {
		fmt.Fprintf(&sb, "-%d", binary.LittleEndian.Uint32(h[i*4:]))
	}
	return sb.String()
}

// SiteSIDString returns the SID string of site's worker account.
func SiteSIDString(site string) (string, error) {
	n, err := WorkerServiceName(site)
	if err != nil {
		return "", err
	}
	return ServiceSIDString(n), nil
}

// ServiceSID is ServiceSIDString as a SID.
func ServiceSID(name string) (*windows.SID, error) {
	return windows.StringToSid(ServiceSIDString(name))
}

// SiteSID returns the SID of site's worker account.
func SiteSID(site string) (*windows.SID, error) {
	n, err := WorkerServiceName(site)
	if err != nil {
		return nil, err
	}
	return ServiceSID(n)
}
