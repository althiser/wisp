//go:build windows

package svc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"

	"nextserver/internal/paths"
)

// File access masks used by the plan (same values as spike S8).
const (
	MaskFull     uint32 = 0x1F01FF // F
	MaskModify   uint32 = 0x1301BF // M: read, write, execute, delete; no WRITE_DAC/WRITE_OWNER
	MaskRX       uint32 = 0x1200A9 // RX
	MaskReadAttr uint32 = 0x1000A0 // FILE_READ_ATTRIBUTES | FILE_TRAVERSE | SYNCHRONIZE (Node's lstat)
)

// Inheritance values for Rule.Inherit (same bits as ACE flags).
const (
	InheritNone = uint32(windows.NO_INHERITANCE)
	InheritAll  = uint32(windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT) // (OI)(CI)
)

// ExeName is the executable's file name inside the install root.
const ExeName = "nextserver.exe"

const (
	sidSystem = "S-1-5-18"
	sidAdmins = "S-1-5-32-544"
	sidUsers  = "S-1-5-32-545" // BUILTIN\Users: in every site account's token
)

// Protection makes Path's DACL protected (no inheritance from its parent)
// with exactly Full (full control, inheritable) as its explicit entries,
// plus, when KeepServiceSIDs is set, any explicit entry of a service SID
// (S-1-5-80-*: the site grants), so re-applying the base never drops sites.
type Protection struct {
	Path            string
	Full            []*windows.SID
	KeepServiceSIDs bool
}

// Rule sets (or, with Remove, revokes) the explicit allow entry of SID on
// Path. Applying a Rule replaces every explicit entry of that SID on Path.
type Rule struct {
	Path    string
	SID     *windows.SID
	Mask    uint32
	Inherit uint32
	Remove  bool
}

func (r Rule) String() string {
	if r.Remove {
		return fmt.Sprintf("%s: remove %s", r.Path, r.SID)
	}
	inh := "this object only"
	if r.Inherit == InheritAll {
		inh = "(OI)(CI)"
	}
	return fmt.Sprintf("%s: %s %s %s", r.Path, r.SID, maskName(r.Mask), inh)
}

// maskName names the plan's masks.
func maskName(m uint32) string {
	switch m {
	case MaskFull:
		return "F"
	case MaskModify:
		return "M"
	case MaskRX:
		return "RX"
	case MaskReadAttr:
		return "ReadAttr+Traverse"
	}
	return fmt.Sprintf("0x%x", m)
}

// BasePlan is the root lockdown (S8's verified plan): the root does not
// inherit from its parent and grants SYSTEM and Administrators full control;
// data\ is additionally protected so nothing granted on the root later can
// reach it. extraFull (tests only: the unelevated test user) is added to both.
func BasePlan(l paths.Layout, extraFull ...*windows.SID) []Protection {
	full := append([]*windows.SID{mustSID(sidSystem), mustSID(sidAdmins)}, extraFull...)
	return []Protection{
		{Path: l.Root(), Full: full, KeepServiceSIDs: true},
		{Path: l.DataDir(), Full: full},
	}
}

// SitePlan grants one site account what it needs and nothing else:
// Read+Execute on the root and on sites\ (this folder only — no inheritance —
// so Node's lstat and esbuild/Vite's ancestor ReadDir both work without
// exposing any other folder), Modify on sites\<site>\ (inheritable) and
// Read+Execute on the executable (the worker runs it). Read access to
// tools\ comes from [ToolsPlan], once for all sites. data\, logs\, backups\
// and other sites get nothing.
func SitePlan(l paths.Layout, site string, sid *windows.SID) []Rule {
	return []Rule{
		{Path: l.Root(), SID: sid, Mask: MaskRX, Inherit: InheritNone},
		{Path: l.SitesDir(), SID: sid, Mask: MaskRX, Inherit: InheritNone},
		{Path: l.SiteDir(site), SID: sid, Mask: MaskModify, Inherit: InheritAll},
		{Path: filepath.Join(l.Root(), ExeName), SID: sid, Mask: MaskRX, Inherit: InheritNone},
	}
}

// ToolsPlan grants the built-in Users group Read+Execute on tools\
// (inheritable). The tools are public downloads (Node, pnpm, the shutdown
// shim), so one grant serves every site account, and adding a site never
// re-walks the tools tree.
func ToolsPlan(l paths.Layout) []Rule {
	return []Rule{{Path: l.ToolsDir(), SID: mustSID(sidUsers), Mask: MaskRX, Inherit: InheritAll}}
}

// UsersSID is the built-in Users group (S-1-5-32-545).
func UsersSID() *windows.SID { return mustSID(sidUsers) }

// AdministratorsSID is the built-in Administrators group (S-1-5-32-544).
func AdministratorsSID() *windows.SID { return mustSID(sidAdmins) }

// RemoveSitePlan revokes everything SitePlan granted.
func RemoveSitePlan(l paths.Layout, site string, sid *windows.SID) []Rule {
	rs := SitePlan(l, site, sid)
	for i := range rs {
		rs[i].Remove = true
	}
	return rs
}

// ApplyProtections applies each Protection idempotently.
func ApplyProtections(ps []Protection) error {
	for _, p := range ps {
		if err := applyProtection(p); err != nil {
			return err
		}
	}
	return nil
}

// ApplyRules applies each rule idempotently: nothing is written when the
// DACL already matches, so re-applying never re-propagates through large
// trees such as tools\. Grant rules need the path to exist (create the site
// folders first); Remove rules skip missing paths.
func ApplyRules(rules []Rule) error {
	for _, r := range rules {
		if err := applyRule(r); err != nil {
			return err
		}
	}
	return nil
}

// aclMu serialises read-modify-write DACL updates across concurrent
// PrepareSite / PreparePostgres / PrepareTunnel calls, which all touch
// shared paths (the install root, sites\ and nextserver.exe).
var aclMu sync.Mutex

// aclWritten is called before every DACL write (local: without propagation
// to children); tests use it to prove idempotency.
var aclWritten = func(path string, local bool) {}

type ace struct {
	typ   uint8
	flags uint8
	mask  uint32
	sid   *windows.SID
}

const aceInherited = 0x10

func readDACL(path string) (*windows.SECURITY_DESCRIPTOR, *windows.ACL, []ace, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return nil, nil, nil, fmt.Errorf("read permissions of %s: %w", path, err)
		}
		return nil, nil, nil, wrapErr("reading the permissions of "+path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read permissions of %s: %w", path, err)
	}
	var out []ace
	if dacl != nil {
		for i := uint16(0); i < dacl.AceCount; i++ {
			var a *windows.ACCESS_ALLOWED_ACE
			if err := windows.GetAce(dacl, uint32(i), &a); err != nil {
				return nil, nil, nil, fmt.Errorf("read permissions of %s: entry %d: %w", path, i, err)
			}
			e := ace{typ: a.Header.AceType, flags: a.Header.AceFlags, mask: uint32(a.Mask)}
			if e.typ == windows.ACCESS_ALLOWED_ACE_TYPE || e.typ == windows.ACCESS_DENIED_ACE_TYPE {
				e.sid, _ = (*windows.SID)(unsafe.Pointer(&a.SidStart)).Copy()
			}
			out = append(out, e)
		}
	}
	return sd, dacl, out, nil
}

func explicitAccess(sid *windows.SID, mask, inherit uint32, mode windows.ACCESS_MODE) windows.EXPLICIT_ACCESS {
	return windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.ACCESS_MASK(mask),
		AccessMode:        mode,
		Inheritance:       inherit,
		Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_UNKNOWN,
			TrusteeValue: windows.TrusteeValueFromSID(sid)},
	}
}

func applyRule(r Rule) error {
	aclMu.Lock()
	defer aclMu.Unlock()
	if r.SID == nil || !r.SID.IsValid() {
		return fmt.Errorf("permissions for %s: invalid account SID", r.Path)
	}
	sd, dacl, aces, err := readDACL(r.Path)
	if err != nil {
		if r.Remove && (errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND)) {
			return nil
		}
		return err
	}
	ctl, _, err := sd.Control()
	if err != nil {
		return fmt.Errorf("read permissions of %s: %w", r.Path, err)
	}
	var mine []ace
	for _, a := range aces {
		if a.flags&aceInherited == 0 && a.sid != nil && a.sid.Equals(r.SID) {
			mine = append(mine, a)
		}
	}
	var ea windows.EXPLICIT_ACCESS
	if r.Remove {
		if len(mine) == 0 {
			return nil
		}
		ea = explicitAccess(r.SID, 0, InheritNone, windows.REVOKE_ACCESS)
	} else {
		if len(mine) == 1 && mine[0].typ == windows.ACCESS_ALLOWED_ACE_TYPE && mine[0].mask == r.Mask &&
			uint32(mine[0].flags&0x0F) == r.Inherit {
			return nil
		}
		ea = explicitAccess(r.SID, r.Mask, r.Inherit, windows.SET_ACCESS)
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{ea}, dacl)
	if err != nil {
		return fmt.Errorf("permissions for %s: build entries: %w", r.Path, err)
	}
	// An entry that children do not inherit (and that replaces only such
	// entries) changes nothing below the path, so it is written without the
	// tree walk SetNamedSecurityInfo always does; on the install root that
	// walk would visit every file of every site.
	local := r.Inherit&InheritAll == 0
	for _, a := range mine {
		if a.flags&uint8(InheritAll) != 0 {
			local = false
		}
	}
	aclWritten(r.Path, local)
	if local {
		err = setDACLHere(r.Path, acl, ctl)
	} else {
		err = windows.SetNamedSecurityInfo(r.Path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	}
	if err != nil {
		return wrapErr("changing the permissions of "+r.Path, err)
	}
	return nil
}

// setDACLHere writes dacl to path only, keeping the DACL's protected and
// auto-inherited flags from ctl and not touching anything below path.
func setDACLHere(path string, dacl *windows.ACL, ctl windows.SECURITY_DESCRIPTOR_CONTROL) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.WRITE_DAC,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	sd, err := windows.NewSecurityDescriptor()
	if err != nil {
		return err
	}
	if err := sd.SetDACL(dacl, true, false); err != nil {
		return err
	}
	// AUTO_INHERIT_REQ asks the system to keep the DACL marked as
	// auto-inherited (the "AI" flag) as it was before.
	const bits = windows.SE_DACL_PROTECTED | windows.SE_DACL_AUTO_INHERITED | windows.SE_DACL_AUTO_INHERIT_REQ
	set := ctl & (windows.SE_DACL_PROTECTED | windows.SE_DACL_AUTO_INHERITED)
	if ctl&windows.SE_DACL_AUTO_INHERITED != 0 {
		set |= windows.SE_DACL_AUTO_INHERIT_REQ
	}
	if err := sd.SetControl(bits, set); err != nil {
		return err
	}
	return windows.SetKernelObjectSecurity(h, windows.DACL_SECURITY_INFORMATION, sd)
}

func isServiceSID(s *windows.SID) bool {
	return s != nil && strings.HasPrefix(s.String(), "S-1-5-80-")
}

func applyProtection(p Protection) error {
	aclMu.Lock()
	defer aclMu.Unlock()
	sd, _, aces, err := readDACL(p.Path)
	if err != nil {
		return err
	}
	ctl, _, err := sd.Control()
	if err != nil {
		return fmt.Errorf("read permissions of %s: %w", p.Path, err)
	}
	var keep []ace
	ok := ctl&windows.SE_DACL_PROTECTED != 0
	found := make([]int, len(p.Full))
	for _, a := range aces {
		if a.flags&aceInherited != 0 {
			ok = false // a protected DACL has no inherited entries
			continue
		}
		matched := false
		for i, f := range p.Full {
			if a.sid != nil && a.sid.Equals(f) {
				matched = true
				if a.typ == windows.ACCESS_ALLOWED_ACE_TYPE && a.mask == MaskFull && uint32(a.flags&0x0F) == InheritAll {
					found[i]++
				} else {
					ok = false
				}
			}
		}
		if matched {
			continue
		}
		if p.KeepServiceSIDs && a.typ == windows.ACCESS_ALLOWED_ACE_TYPE && isServiceSID(a.sid) {
			keep = append(keep, a)
			continue
		}
		ok = false // an unexpected explicit entry: rewrite without it
	}
	for _, n := range found {
		if n != 1 {
			ok = false
		}
	}
	if ok {
		return nil
	}
	var ents []windows.EXPLICIT_ACCESS
	for _, f := range p.Full {
		ents = append(ents, explicitAccess(f, MaskFull, InheritAll, windows.GRANT_ACCESS))
	}
	for _, a := range keep {
		ents = append(ents, explicitAccess(a.sid, a.mask, uint32(a.flags&0x0F), windows.GRANT_ACCESS))
	}
	acl, err := windows.ACLFromEntries(ents, nil)
	if err != nil {
		return fmt.Errorf("permissions for %s: build entries: %w", p.Path, err)
	}
	aclWritten(p.Path, false)
	if err := windows.SetNamedSecurityInfo(p.Path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		return wrapErr("locking down "+p.Path, err)
	}
	return nil
}

// DescribeDACL returns path's DACL as SDDL ("D:P(A;OICI;FA;;;SY)...").
func DescribeDACL(path string) (string, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return "", fmt.Errorf("read permissions of %s: %w", path, err)
	}
	return sd.String(), nil
}

// SecureInstallRoot applies the whole install-folder plan: the
// Administrators group becomes the owner of the root and of data\ and
// everything in it (so an account that created them earlier, for example in
// console mode, keeps no owner's right to change their permissions), then
// [BasePlan] and [ToolsPlan]. It creates the base folders first, is
// idempotent and needs administrator rights.
func SecureInstallRoot(l paths.Layout) error {
	if err := requireAdmin("locking down the install folder " + l.Root()); err != nil {
		return err
	}
	if err := l.EnsureBase(); err != nil {
		return err
	}
	admins := mustSID(sidAdmins)
	if err := SetOwner(l.Root(), admins); err != nil {
		return err
	}
	err := filepath.WalkDir(l.DataDir(), func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return SetOwner(p, admins)
	})
	if err != nil {
		return err
	}
	if err := ApplyProtections(BasePlan(l)); err != nil {
		return err
	}
	return ApplyRules(ToolsPlan(l))
}

// ownerWritten is called before every owner change; tests use it.
var ownerWritten = func(path string) {}

// SetOwner makes sid the owner of path (that object only, nothing below
// it). Nothing is written when sid already is the owner. Making a group the
// owner needs administrator rights; an account may always make itself the
// owner of an object it may change.
func SetOwner(path string, sid *windows.SID) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return wrapErr("reading the owner of "+path, err)
	}
	if cur, _, err := sd.Owner(); err == nil && cur != nil && cur.Equals(sid) {
		return nil
	}
	ownerWritten(path)
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, sid, nil, nil, nil); err != nil {
		return wrapErr("changing the owner of "+path, err)
	}
	return nil
}

// PrepareSite creates the site's folders (paths.Layout.EnsureSite) and
// applies SitePlan. It is idempotent and cheap when nothing changed.
func PrepareSite(l paths.Layout, site string, sid *windows.SID) error {
	if err := l.EnsureBase(); err != nil {
		return err
	}
	if err := l.EnsureSite(site); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(l.Root(), ExeName)); err != nil {
		// Console or test roots may not hold the exe; grant the rest.
		rules := SitePlan(l, site, sid)
		return ApplyRules(rules[:len(rules)-1])
	}
	return ApplyRules(SitePlan(l, site, sid))
}

func mustSID(s string) *windows.SID {
	sid, err := windows.StringToSid(s)
	if err != nil {
		panic(err) // constant input
	}
	return sid
}
