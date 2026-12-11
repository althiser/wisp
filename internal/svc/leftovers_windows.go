//go:build windows

package svc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Leftover is a NextServer account's profile folder whose service no longer
// exists: %SystemRoot%\ServiceProfiles\NextServer-site-<site> or
// ...\NextServer-postgres or ...\NextServer-tunnel, which Windows often keeps (registry hives loaded)
// until the next restart.
type Leftover struct {
	Name    string // folder name, e.g. NextServer-site-blog
	Dir     string // full path of the folder
	Service string // service it belonged to: Name without a ".000"-style suffix
	Site    string // site of Service, "" if Service is not a valid site worker name (NextServer-postgres, NextServer-tunnel)
	SID     string // ProfileList entry whose ProfileImagePath is Dir, "" if none
}

// leftoverEnv is what the scan needs from the machine; tests fill it in.
type leftoverEnv struct {
	root          string                            // %SystemRoot%\ServiceProfiles
	serviceExists func(name string) (bool, error)   // the SCM knows a service of this name
	profiles      func() (map[string]string, error) // lower-case ProfileImagePath -> SID
}

func machineLeftoverEnv() leftoverEnv {
	return leftoverEnv{
		root: filepath.Join(windowsDirOr(), "ServiceProfiles"),
		serviceExists: func(name string) (bool, error) {
			st, err := query(name)
			return st.Installed, err
		},
		profiles: profileImagePaths,
	}
}

// leftoverName is what a scanned folder name may contain: nothing that is a
// path separator or special to cmd.exe (the cleanup script quotes paths but
// never escapes them).
var leftoverName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ownService reports whether a service name is one whose account profile
// NextServer cleans up: a site worker (NextServer-site-<something>), the
// PostgreSQL worker, exactly [PostgresServiceName], or the Cloudflare
// Tunnel worker, exactly [TunnelServiceName]. Case is ignored, as service
// names are case-insensitive.
func ownService(service string) bool {
	if strings.EqualFold(service, PostgresServiceName) || strings.EqualFold(service, TunnelServiceName) {
		return true
	}
	return len(service) > len(WorkerPrefix) && strings.EqualFold(service[:len(WorkerPrefix)], WorkerPrefix)
}

// FindLeftovers scans %SystemRoot%\ServiceProfiles for the profile folders
// of site accounts and of the PostgreSQL account whose service is gone. It
// needs no administrator rights. Folders whose service could not be checked
// are skipped and reported in err.
func FindLeftovers() ([]Leftover, error) { return findLeftovers(machineLeftoverEnv()) }

func findLeftovers(env leftoverEnv) ([]Leftover, error) {
	entries, err := os.ReadDir(env.root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", env.root, err)
	}
	var paths map[string]string
	if env.profiles != nil {
		paths, _ = env.profiles() // only a convenience: removal works without it
	}
	var out []Leftover
	var errs []error
	for _, e := range entries {
		name := e.Name()
		service, _, _ := strings.Cut(name, ".")
		if !ownService(service) || !leftoverName.MatchString(name) || strings.Contains(name, "..") || strings.HasSuffix(name, ".") {
			continue
		}
		dir := filepath.Join(env.root, name)
		if !isPlainDir(dir) {
			continue
		}
		exists, err := env.serviceExists(service)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if exists {
			continue
		}
		site, _ := SiteFromWorkerServiceName(service)
		out = append(out, Leftover{Name: name, Dir: dir, Service: service, Site: site, SID: paths[strings.ToLower(dir)]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, errors.Join(errs...)
}

// isPlainDir reports whether path is a real directory: not a junction,
// symbolic link or other reparse point.
func isPlainDir(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.IsDir() || fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return false
	}
	d, ok := fi.Sys().(*syscall.Win32FileAttributeData)
	return ok && d.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

// profileImagePaths maps every ProfileList entry's folder (lower case) to
// its SID.
func profileImagePaths() (map[string]string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, profileListKey, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil, err
	}
	defer k.Close()
	sids, err := k.ReadSubKeyNames(-1)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, sid := range sids {
		sk, err := registry.OpenKey(k, sid, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		v, _, err := sk.GetStringValue("ProfileImagePath")
		sk.Close()
		if err != nil {
			continue
		}
		if x, err := registry.ExpandString(v); err == nil {
			v = x
		}
		out[strings.ToLower(filepath.Clean(v))] = sid
	}
	return out, nil
}

// removeLeftover removes a leftover's registration (DeleteProfileW, which
// also deletes the folder, unloading the hives if needed) and then whatever
// is left of the folder. The folder is kept while its registration stays,
// so the two never disagree.
func removeLeftover(rm ProfileRemover, lo Leftover) error {
	if lo.SID != "" {
		if err := removeProfileOnce(rm, lo.SID); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(lo.Dir); err != nil {
		return fmt.Errorf("removing %s: %w", lo.Dir, err)
	}
	return nil
}

// RemoveLeftovers makes one attempt to remove each leftover (administrator
// or SYSTEM rights) and returns those that remain.
func RemoveLeftovers(left []Leftover) []Leftover {
	var out []Leftover
	for _, lo := range left {
		if removeLeftover(SystemProfiles{}, lo) != nil {
			out = append(out, lo)
		}
	}
	return out
}
