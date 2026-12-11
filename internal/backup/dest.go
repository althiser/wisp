package backup

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Destination is a checked backup folder: a local folder ("D:\Backups") or
// a network folder ("\\nas\backups\site").
type Destination struct {
	Path    string // cleaned
	Network bool
	Server  string // network: the server name, lower case (the sign-in key)
	Share   string // network: \\server\share, what is connected
}

// Drive types (GetDriveType).
const (
	driveUnknown   = 0
	driveNoRootDir = 1
	driveRemovable = 2
	driveFixed     = 3
	driveRemote    = 4
	driveCDROM     = 5
	driveRAMDisk   = 6
)

var (
	serverRE  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,252}[A-Za-z0-9])?$`)
	badNameRE = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)
)

// ParseDestination checks raw. driveType reports the type of a drive root
// ("D:\") as the service sees it. The message is one plain sentence for
// the user; "" means ok.
func ParseDestination(raw string, driveType func(root string) uint32) (Destination, string) {
	p := strings.TrimSpace(raw)
	switch {
	case p == "":
		return Destination{}, "Enter a folder."
	case len(p) > 1000:
		return Destination{}, "Use a shorter folder path."
	case strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`):
		return Destination{}, `Use a normal folder path, like D:\Backups or \\server\folder.`
	case strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, `//`):
		return parseNetwork(p)
	}
	p = strings.ReplaceAll(p, "/", `\`)
	vol := filepath.VolumeName(p)
	if len(vol) != 2 || vol[1] != ':' || !filepath.IsAbs(p) {
		return Destination{}, `Use a full folder path, like D:\Backups.`
	}
	for _, part := range strings.Split(p[3:], `\`) {
		if part == "" {
			continue
		}
		if part == "." || part == ".." || badNameRE.MatchString(part) || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return Destination{}, `A folder name can't contain < > : " / \ | ? * or end with a dot or space.`
		}
	}
	letter := strings.ToUpper(vol)
	switch driveType(letter + `\`) {
	case driveFixed, driveRemovable, driveRAMDisk:
	case driveRemote:
		return Destination{}, letter + ` is a mapped network drive, which the NextServer service can't see. Use its network path instead, like \\server\folder.`
	case driveCDROM:
		return Destination{}, letter + " is a CD or DVD drive. Choose a folder on a disk."
	default:
		return Destination{}, `NextServer can't see drive ` + letter + `. If it's a mapped network drive, use its network path instead, like \\server\folder; if it's a USB disk, plug it in.`
	}
	return Destination{Path: filepath.Clean(letter + p[2:])}, ""
}

func parseNetwork(p string) (Destination, string) {
	p = strings.ReplaceAll(p, "/", `\`)
	parts := strings.Split(strings.TrimRight(p[2:], `\`), `\`)
	const shape = `Use a network folder like \\server\folder.`
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return Destination{}, shape
	}
	if !serverRE.MatchString(parts[0]) {
		return Destination{}, "The server name can only have letters, digits, dots and hyphens."
	}
	for _, part := range parts[1:] {
		if part == "" || part == "." || part == ".." || badNameRE.MatchString(part) || strings.HasSuffix(part, " ") {
			return Destination{}, shape
		}
	}
	server := strings.ToLower(parts[0])
	return Destination{
		Path:    `\\` + parts[0] + `\` + strings.Join(parts[1:], `\`),
		Network: true,
		Server:  server,
		Share:   `\\` + parts[0] + `\` + parts[1],
	}, ""
}

// ServerOf returns the lower-case server name of a network path, or "".
func ServerOf(path string) string {
	d, msg := parseNetwork(strings.TrimSpace(path))
	if msg != "" || !strings.HasPrefix(strings.TrimSpace(path), `\\`) {
		return ""
	}
	return d.Server
}

// CheckServer returns the message for a bad server name, or "".
func CheckServer(server string) string {
	if !serverRE.MatchString(server) {
		return "The server name can only have letters, digits, dots and hyphens."
	}
	return ""
}

func equalPath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// parseDestination is ParseDestination with this manager's drive check.
func (m *Manager) parseDestination(raw string) (Destination, string) {
	return ParseDestination(raw, m.o.DriveType)
}
