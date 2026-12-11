//go:build windows

package deploy

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// NativeBuild explains an install that failed because packages with native
// code (node-gyp, prebuild-install) had to be compiled on this PC: there is
// no ready-made build for the Node version, and Windows lacks the compilers
// (Python and the Visual Studio Build Tools) that Linux Docker images ship.
type NativeBuild struct {
	// Packages are the packages that needed compiling, as the output names
	// them (may be empty when it names none).
	Packages []string `json:"packages"`
	// NodeVersion is the Node version the install ran with ("26.13.1"),
	// else "".
	NodeVersion string `json:"nodeVersion"`
	// TryNode is the newest LTS major below NodeVersion's ("24"), the
	// version the site could try; "" when none is known.
	TryNode string `json:"tryNode"`
	// NoPython, NoVisualStudio: node-gyp said it could not find them.
	NoPython       bool `json:"noPython"`
	NoVisualStudio bool `json:"noVisualStudio"`
	// Message is the plain explanation added to the deploy's message.
	Message string `json:"message"`
}

var (
	nbPrebuiltRE = regexp.MustCompile(`No prebuilt binaries found \(target=v?(\d+(?:\.\d+){0,2})[^)]*runtime=node`)
	nbUsingRE    = regexp.MustCompile(`gyp info using node@(\d+(?:\.\d+){0,2})`)
	// A package folder in a line naming one (npm's "path", node-gyp's
	// "cwd", pnpm's "<folder>: Running install script, failed"): the
	// package is the part after the last node_modules.
	nbPathRE = regexp.MustCompile(`\S*node_modules[\\/][^\s:]+`)
)

// FindNativeBuild recognises an install that failed compiling native
// modules with node-gyp or prebuild-install, from the command's output.
// nodeVersion is the Node the install ran with (used when the output does
// not say). It returns nil for other failures.
func FindNativeBuild(output, nodeVersion string) *NativeBuild {
	o := ansiRE.ReplaceAllString(output, "")
	gypFailed := strings.Contains(o, "gyp ERR!")
	noPrebuilt := strings.Contains(o, "No prebuilt binaries found")
	if !gypFailed && !(noPrebuilt && strings.Contains(o, "node-gyp")) {
		return nil
	}
	nb := &NativeBuild{Packages: []string{}, NodeVersion: nodeVersion}
	if m := nbPrebuiltRE.FindStringSubmatch(o); m != nil {
		nb.NodeVersion = m[1]
	} else if m := nbUsingRE.FindStringSubmatch(o); m != nil {
		nb.NodeVersion = m[1]
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(o, "\n") {
		line = strings.TrimRight(line, "\r")
		l := strings.ToLower(line)
		if !strings.Contains(l, "node_modules") ||
			!(strings.Contains(l, " path ") || strings.Contains(l, " cwd ") || strings.Contains(l, "running install script") ||
				strings.Contains(l, "running postinstall script")) {
			continue
		}
		m := nbPathRE.FindString(line)
		if m == "" {
			continue
		}
		if p := packageOf(m); p != "" && !seen[p] {
			seen[p] = true
			nb.Packages = append(nb.Packages, p)
		}
	}
	nb.NoPython = strings.Contains(o, "Could not find any Python installation")
	nb.NoVisualStudio = strings.Contains(o, "Could not find any Visual Studio installation")
	nb.TryNode = olderLTS(nb.NodeVersion)
	nb.Message = nativeBuildMessage(nb)
	return nb
}

// packageOf returns the package name after the last node_modules in p
// ("@scope/name" for a scoped one).
func packageOf(p string) string {
	p = strings.ReplaceAll(strings.Trim(p, `"'`), `\`, "/")
	i := strings.LastIndex(strings.ToLower(p), "node_modules/")
	if i < 0 {
		return ""
	}
	parts := strings.Split(strings.Trim(p[i+len("node_modules/"):], "/"), "/")
	if len(parts) == 0 || parts[0] == "" || parts[0] == ".pnpm" || parts[0] == ".bin" {
		return ""
	}
	if strings.HasPrefix(parts[0], "@") {
		if len(parts) < 2 {
			return ""
		}
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

// olderLTS returns the newest LTS major below version's major (LTS majors
// are even), or "" when there is none worth trying (below 18).
func olderLTS(version string) string {
	major, err := strconv.Atoi(strings.SplitN(strings.TrimPrefix(version, "v"), ".", 2)[0])
	if err != nil {
		return ""
	}
	lts := major - 1
	if lts%2 != 0 {
		lts--
	}
	if lts < 18 {
		return ""
	}
	return strconv.Itoa(lts)
}

func nativeBuildMessage(nb *NativeBuild) string {
	var what string
	them := "them"
	switch pk := append([]string{}, nb.Packages...); len(pk) {
	case 0:
		what = "Some packages have to be compiled on this PC"
	case 1:
		what, them = "The package "+pk[0]+" has to be compiled on this PC", "it"
	default:
		sort.Strings(pk)
		what = "The packages " + strings.Join(pk[:len(pk)-1], ", ") + " and " + pk[len(pk)-1] + " have to be compiled on this PC"
	}
	node := "this Node version"
	if major := strings.SplitN(nb.NodeVersion, ".", 2)[0]; major != "" {
		node = "Node " + major
	}
	msg := fmt.Sprintf("%s, because no ready-made build of %s exists for %s.", what, them, node)
	tools := "install Python and the Visual Studio Build Tools (with \"Desktop development with C++\") on this PC"
	if nb.TryNode != "" {
		msg += fmt.Sprintf(" Choose Node %s in the site's settings, or %s, then deploy again.", nb.TryNode, tools)
	} else {
		msg += " Choose an older Node version in the site's settings, or " + tools + ", then deploy again."
	}
	return msg
}
