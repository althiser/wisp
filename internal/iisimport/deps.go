// Package iisimport makes the read-only plan of Import from IIS (SPEC
// section 18): for each IIS site, what NextServer would make of it, from
// applicationHost.config, the site's web.config (package iis) and PM2's
// dump.pm2 files. Nothing here changes IIS or PM2 or runs a command; the
// engine runs the few commands Switch over needs (commands.go builds them).
package iisimport

import (
	"io/fs"
	"os"
	"time"

	"nextserver/internal/detect"
)

// FS is the file system the scan reads (tests use a map).
type FS interface {
	ReadFile(name string) ([]byte, error)
	Stat(name string) (fs.FileInfo, error)
	ReadDir(name string) ([]fs.DirEntry, error)
}

// OSFS reads the real file system.
type OSFS struct{}

func (OSFS) ReadFile(name string) ([]byte, error)       { return os.ReadFile(name) }
func (OSFS) Stat(name string) (fs.FileInfo, error)      { return os.Stat(name) }
func (OSFS) ReadDir(name string) ([]fs.DirEntry, error) { return os.ReadDir(name) }

// Inspector inspects a code folder the way Add site does (package detect).
type Inspector func(srcDir, rootDir string) (detect.Result, error)

// DetectInspector is the default Inspector.
func DetectInspector(srcDir, rootDir string) (detect.Result, error) {
	return detect.Detect(srcDir, rootDir, detect.Overrides{PickApp: rootDir == ""})
}

// Cert is a certificate in the Windows store, as the plan shows it.
type Cert struct {
	Subject  string
	Issuer   string
	NotAfter time.Time
	Names    []string
	// Usable: valid now with a private key NextServer can open.
	Usable  bool
	Problem string // why not, one sentence
}

// Options say where and how the scan reads. Every field has a default
// except SitesPort.
type Options struct {
	// ConfigPath is applicationHost.config (default iis.DefaultPath()).
	ConfigPath string
	FS         FS
	// Getenv expands %NAME% in physical paths (default os.Getenv).
	Getenv func(string) string
	// Roots are where PM2 homes are looked for (default C:\Users and the
	// machine's PM2_HOME from MachineEnv).
	Roots *Roots
	// MachineEnv is this server's own environment, upper-case names
	// (default: none, so nothing is dropped as "machine").
	MachineEnv func() map[string]string
	// Listeners returns the processes listening on a TCP port (default:
	// none).
	Listeners func(port int) []Listener
	Inspect   Inspector
	// Certificate looks a thumbprint up in Local Computer, Personal
	// (default: not checked).
	Certificate func(thumbprint string) (Cert, bool, error)
	// Provided reports the setting names NextServer sets itself
	// (default detect.ProvidedEnv).
	Provided func(string) bool
	// SitesPort is NextServer's plain HTTP sites port; SitesAddress the
	// address it binds ("" all).
	SitesPort    int
	SitesAddress string
	// MachinePath is the machine PATH, where pm2 is looked for when it is
	// not in the user's npm folder (default from MachineEnv).
	MachinePath string
}

func (o *Options) defaults() {
	if o.FS == nil {
		o.FS = OSFS{}
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Inspect == nil {
		o.Inspect = DetectInspector
	}
	if o.Provided == nil {
		o.Provided = detect.ProvidedEnv
	}
	if o.MachineEnv == nil {
		o.MachineEnv = func() map[string]string { return map[string]string{} }
	}
	if o.Listeners == nil {
		o.Listeners = func(int) []Listener { return nil }
	}
	if o.SitesPort == 0 {
		o.SitesPort = 80
	}
}
