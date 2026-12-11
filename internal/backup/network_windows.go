//go:build windows

package backup

import (
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The calls spike S7 proved from a service: NetUseEnum to find an existing
// connection, WNetAddConnection2W deviceless with flags 0 (never
// remembered, never interactive), WNetCancelConnection2W without force.
var (
	modMpr                     = windows.NewLazySystemDLL("mpr.dll")
	modNetapi                  = windows.NewLazySystemDLL("netapi32.dll")
	procWNetAddConnection2W    = modMpr.NewProc("WNetAddConnection2W")
	procWNetCancelConnection2W = modMpr.NewProc("WNetCancelConnection2W")
	procWNetGetLastErrorW      = modMpr.NewProc("WNetGetLastErrorW")
	procNetUseEnum             = modNetapi.NewProc("NetUseEnum")
)

const (
	resourceTypeDisk  = 1
	maxPreferredLen   = 0xFFFFFFFF
	errMoreData       = 234
	useOK             = 0
	nerrSuccess       = 0
	cancelNoForce     = 0
	connectNoFlags    = 0
	netUseLevelOne    = 1
	lastErrorTextSize = 512
)

// netResource is NETRESOURCEW.
type netResource struct {
	Scope       uint32
	Type        uint32
	DisplayType uint32
	Usage       uint32
	LocalName   *uint16
	RemoteName  *uint16
	Comment     *uint16
	Provider    *uint16
}

// useInfo1 is USE_INFO_1.
type useInfo1 struct {
	Local    *uint16
	Remote   *uint16
	Password *uint16
	Status   uint32
	AsgType  uint32
	RefCount uint32
	UseCount uint32
}

func defaultConnector() Connector { return WNet{} }

func defaultDriveType(root string) uint32 { return DriveType(root) }

// WNet is the real Connector.
type WNet struct{}

// Connect implements Connector.
func (WNet) Connect(share, user, password string) (func() error, error) {
	if hasConnection(share) {
		return func() error { return nil }, nil
	}
	remote, err := windows.UTF16PtrFromString(share)
	if err != nil {
		return nil, err
	}
	u, err := windows.UTF16PtrFromString(user)
	if err != nil {
		return nil, err
	}
	p, err := windows.UTF16PtrFromString(password)
	if err != nil {
		return nil, err
	}
	nr := netResource{Type: resourceTypeDisk, RemoteName: remote}
	r, _, _ := procWNetAddConnection2W.Call(uintptr(unsafe.Pointer(&nr)), uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(u)), connectNoFlags)
	if r != 0 {
		ne := &NetError{Op: "connect " + share, Code: uint32(r)}
		if r == errExtended {
			ne.Text = lastNetError()
		}
		return nil, ne
	}
	return func() error {
		r, _, _ := procWNetCancelConnection2W.Call(uintptr(unsafe.Pointer(remote)), 0, cancelNoForce)
		if r != 0 {
			return &NetError{Op: "disconnect " + share, Code: uint32(r)}
		}
		return nil
	}, nil
}

// hasConnection reports whether this logon session already has a working
// connection to share (NetUseEnum level 1).
func hasConnection(share string) bool {
	var buf *byte
	var read, total, resume uint32
	r, _, _ := procNetUseEnum.Call(0, netUseLevelOne, uintptr(unsafe.Pointer(&buf)), maxPreferredLen,
		uintptr(unsafe.Pointer(&read)), uintptr(unsafe.Pointer(&total)), uintptr(unsafe.Pointer(&resume)))
	if buf != nil {
		defer windows.NetApiBufferFree(buf)
	}
	if (r != nerrSuccess && r != errMoreData) || buf == nil {
		return false
	}
	uses := unsafe.Slice((*useInfo1)(unsafe.Pointer(buf)), read)
	for _, u := range uses {
		if u.Remote != nil && strings.EqualFold(windows.UTF16PtrToString(u.Remote), share) && u.Status == useOK {
			return true
		}
	}
	return false
}

func lastNetError() string {
	var code uint32
	text := make([]uint16, lastErrorTextSize)
	name := make([]uint16, 128)
	r, _, _ := procWNetGetLastErrorW.Call(uintptr(unsafe.Pointer(&code)), uintptr(unsafe.Pointer(&text[0])), uintptr(len(text)),
		uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)))
	if r != 0 {
		return ""
	}
	return strings.TrimSpace(windows.UTF16ToString(text))
}

// DriveType is GetDriveType for a root such as `D:\`.
func DriveType(root string) uint32 {
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return driveUnknown
	}
	return windows.GetDriveType(p)
}
