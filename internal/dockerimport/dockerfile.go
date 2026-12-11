package dockerimport

import (
	"regexp"
	"strings"
)

// NodeFromDockerfile is Detection.NodeVersionFrom when the Node version was
// taken from the web service's Dockerfile.
const NodeFromDockerfile = "dockerfile"

var (
	reDockerArg = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)(?::?-([^}]*))?\}?`)
	reNodeTag   = regexp.MustCompile(`^(\d+)(?:[.\-@]|$)`)
)

// DockerfileNodeMajor returns the Node major version a Dockerfile builds
// on: the base image of its last stage, followed through stage names (FROM
// deps AS build ... FROM build), when that is node:<tag>; else the first
// node:<tag> stage. Tags such as 22, 22-alpine, 22.11.0-bookworm-slim and
// 22@sha256:... give 22; ARG defaults declared before FROM are applied.
// Tags without a number (lts, current, alpine) give "".
func DockerfileNodeMajor(dockerfile string) string {
	args := map[string]string{}
	stages := map[string]string{} // stage name -> its base image
	var froms []string
	for _, line := range dockerfileLines(dockerfile) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch strings.ToUpper(f[0]) {
		case "ARG":
			if len(froms) > 0 {
				continue // only ARGs before the first FROM apply to FROM lines
			}
			for _, a := range f[1:] {
				k, v, _ := strings.Cut(a, "=")
				args[k] = strings.Trim(v, `"'`)
			}
		case "FROM":
			rest := f[1:]
			for len(rest) > 0 && strings.HasPrefix(rest[0], "--") {
				rest = rest[1:] // --platform=...
			}
			if len(rest) == 0 {
				continue
			}
			img := reDockerArg.ReplaceAllStringFunc(rest[0], func(m string) string {
				sm := reDockerArg.FindStringSubmatch(m)
				if v, ok := args[sm[1]]; ok && v != "" {
					return v
				}
				return sm[2]
			})
			img = strings.ToLower(img)
			if base, ok := stages[img]; ok {
				img = base
			}
			froms = append(froms, img)
			if len(rest) >= 3 && strings.EqualFold(rest[1], "AS") {
				stages[strings.ToLower(rest[2])] = img
			}
		}
	}
	if len(froms) == 0 {
		return ""
	}
	if m := nodeImageMajor(froms[len(froms)-1]); m != "" {
		return m
	}
	for _, img := range froms {
		if m := nodeImageMajor(img); m != "" {
			return m
		}
	}
	return ""
}

// nodeImageMajor returns the major version of an official node image
// reference (node:22-alpine, docker.io/library/node:22), else "".
func nodeImageMajor(ref string) string {
	name, tag, ok := strings.Cut(ref, ":")
	if !ok {
		return ""
	}
	for _, p := range []string{"docker.io/", "index.docker.io/", "registry-1.docker.io/"} {
		name = strings.TrimPrefix(name, p)
	}
	name = strings.TrimPrefix(name, "library/")
	if name != "node" {
		return ""
	}
	m := reNodeTag.FindStringSubmatch(tag)
	if m == nil {
		return ""
	}
	return strings.TrimLeft(m[1], "0")
}

// dockerfileLines joins continuation lines and drops comments.
func dockerfileLines(s string) []string {
	var out []string
	var cur strings.Builder
	for _, raw := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasSuffix(line, "\\") {
			cur.WriteString(strings.TrimSuffix(line, "\\"))
			cur.WriteByte(' ')
			continue
		}
		cur.WriteString(line)
		if t := strings.TrimSpace(cur.String()); t != "" {
			out = append(out, t)
		}
		cur.Reset()
	}
	if t := strings.TrimSpace(cur.String()); t != "" {
		out = append(out, t)
	}
	return out
}
