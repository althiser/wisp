//go:build windows

package deploy

import (
	"fmt"
	"net"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// MaxSuggestions bounds Suggest's result.
const MaxSuggestions = 3

// SuggestInput is what Suggest reads.
type SuggestInput struct {
	// Output is the log lines to read (the failed step's output, or the
	// process's last lines), oldest first. Lines may contain newlines.
	Output []string
	// Step is the deploy step that failed ("" for a crashed process).
	Step string
	// Endpoints are the site's URL settings (Endpoints): names, hosts and
	// ports only.
	Endpoints []Endpoint
	// ReleasesDir is the folder holding the site's release folders
	// (paths.Layout.ReleasesDir); "" turns the not_built rule off.
	ReleasesDir string
	// BuildCommand is the build command NextServer ran ("" for none).
	BuildCommand string
	// DockerBuildCommand is the build command the project's Dockerfile
	// ran, when the site came from a Docker import that recorded it.
	DockerBuildCommand string
	// NativeBuild is the install's native-module failure (FindNativeBuild),
	// else nil.
	NativeBuild *NativeBuild
}

var (
	extNotAvailableRE = regexp.MustCompile(`extension "([A-Za-z0-9_.\-]+)" is not available`)
	extControlRE      = regexp.MustCompile(`could not open extension control file "([^"\n]+)"`)
	notRecognizedRE   = regexp.MustCompile(`'([^'\r\n]{1,200})' is not recognized as an internal or external command`)
	cannotFindRE      = regexp.MustCompile(`Cannot find module '([^'\n]+)'`)
	enoentRE          = regexp.MustCompile(`\bENOENT\b[^\n']{0,120}'([^'\n]+)'`)
	enoentObjRE       = regexp.MustCompile(`code: 'ENOENT',\s*(?:syscall: '\w+',\s*)?path: '([^'\n]+)'`)
)

// Suggest reads in.Output and returns at most MaxSuggestions suggestions,
// most specific first. It returns nil when no rule matches with high
// confidence: an unclear log gets no suggestion.
func Suggest(in SuggestInput) []Suggestion {
	lines := make([]string, 0, len(in.Output))
	for _, o := range in.Output {
		for _, l := range strings.Split(ansiRE.ReplaceAllString(o, ""), "\n") {
			lines = append(lines, strings.TrimRight(l, "\r"))
		}
	}
	text := strings.Join(lines, "\n")
	// lineAt returns the whole line around byte offset pos of text.
	lineAt := func(pos int) string {
		start := strings.LastIndexByte(text[:pos], '\n') + 1
		end := strings.IndexByte(text[pos:], '\n')
		if end < 0 {
			end = len(text)
		} else {
			end += pos
		}
		return strings.TrimSpace(text[start:end])
	}

	var out []Suggestion
	seen := map[string]bool{}
	add := func(key string, s Suggestion) {
		if seen[key] {
			return
		}
		seen[key] = true
		if len(s.Line) > 400 {
			s.Line = s.Line[:400] + "…"
		}
		out = append(out, s)
	}

	// A connection error to an address one of the site's settings holds.
	for _, h := range reachHits(text) {
		ep, exact := matchEndpoint(h, in.Endpoints)
		if ep == nil || !exact {
			continue
		}
		port := h.port
		if port == 0 {
			port = ep.Port
		}
		addr := net.JoinHostPort(h.host, strconv.Itoa(port))
		db := isDatabaseScheme(ep.Scheme)
		add("unreachable:"+ep.Setting, Suggestion{
			Code: SuggestUnreachable, Line: lineAt(h.pos), Action: ActionOpenSetting,
			Message: fmt.Sprintf("The app couldn't reach %s from %s.", addr, ep.Setting),
			Setting: ep.Setting, Address: addr, Database: db,
		})
	}

	// A Postgres extension the database server lacks.
	for _, m := range extNotAvailableRE.FindAllStringSubmatchIndex(text, -1) {
		ext := text[m[2]:m[3]]
		add("extension:"+strings.ToLower(ext), extensionSuggestion(ext, lineAt(m[0])))
	}
	for _, m := range extControlRE.FindAllStringSubmatchIndex(text, -1) {
		file := strings.ReplaceAll(text[m[2]:m[3]], `\`, "/")
		ext := strings.TrimSuffix(path.Base(file), ".control")
		if ext == "" || ext == path.Base(file) {
			continue
		}
		add("extension:"+strings.ToLower(ext), extensionSuggestion(ext, lineAt(m[0])))
	}

	// A program Windows can't find.
	for _, m := range notRecognizedRE.FindAllStringSubmatchIndex(text, -1) {
		prog := strings.TrimSpace(text[m[2]:m[3]])
		prog = path.Base(strings.ReplaceAll(prog, `\`, "/"))
		if prog == "" || prog == "." || prog == "/" {
			continue
		}
		add("program:"+strings.ToLower(prog), Suggestion{
			Code: SuggestProgram, Line: lineAt(m[0]), Action: ActionRequirements, Program: prog,
			Message: fmt.Sprintf("The app runs %s, which isn't installed on this server or isn't on the site's PATH.", prog),
		})
	}

	// A file inside the release folder the build didn't make.
	if in.ReleasesDir != "" && (in.Step == "" || in.Step == StepStart || in.Step == StepHealth || in.Step == StepRelease) {
		var hits [][]int
		for _, re := range []*regexp.Regexp{cannotFindRE, enoentRE, enoentObjRE} {
			hits = append(hits, re.FindAllStringSubmatchIndex(text, -1)...)
		}
		for _, m := range hits {
			rel, ok := insideRelease(in.ReleasesDir, text[m[2]:m[3]])
			if !ok {
				continue
			}
			add("not_built", notBuiltSuggestion(in, rel, lineAt(m[0])))
		}
	}

	// Native modules that had to be compiled (section 15).
	if nb := in.NativeBuild; nb != nil {
		line := ""
		for _, l := range lines {
			if strings.Contains(l, "gyp ERR!") || strings.Contains(l, "No prebuilt binaries found") {
				line = strings.TrimSpace(l)
				break
			}
		}
		msg := "Some packages have to be compiled on this PC, and it lacks the compilers."
		if len(nb.Packages) == 1 {
			msg = fmt.Sprintf("The package %s has to be compiled on this PC, and it lacks the compilers.", nb.Packages[0])
		} else if len(nb.Packages) > 1 {
			msg = fmt.Sprintf("The packages %s have to be compiled on this PC, and it lacks the compilers.", strings.Join(nb.Packages, ", "))
		}
		if nb.TryNode != "" {
			msg += fmt.Sprintf(" Node %s may have ready-made builds.", nb.TryNode)
		}
		add("native", Suggestion{Code: SuggestNativeBuild, Line: line, Action: ActionNodeVersion, Node: nb.TryNode, Message: msg})
	}

	if len(out) > MaxSuggestions {
		out = out[:MaxSuggestions]
	}
	return out
}

func isDatabaseScheme(s string) bool {
	switch s {
	case "postgres", "postgresql", "postgis", "mysql", "mariadb", "mongodb", "mongodb+srv":
		return true
	}
	return false
}

func extensionSuggestion(ext, line string) Suggestion {
	return Suggestion{
		Code: SuggestExtension, Line: line, Action: ActionRequirements, Extension: ext,
		Message: fmt.Sprintf("The app needs the Postgres extension %s, which its database server doesn't have.", ext),
	}
}

func notBuiltSuggestion(in SuggestInput, rel, line string) Suggestion {
	who := "The start"
	if in.Step == StepRelease {
		who = "The release command"
	} else if in.Step == "" {
		who = "The app"
	}
	s := Suggestion{Code: SuggestNotBuilt, Line: line, Path: rel, Action: ActionBuildSettings, BuiltWith: in.BuildCommand,
		Message: fmt.Sprintf("%s expects %s, which the build didn't make.", who, rel)}
	docker, ours := strings.TrimSpace(in.DockerBuildCommand), strings.TrimSpace(in.BuildCommand)
	switch {
	case docker != "" && docker != ours:
		if ours == "" {
			ours = "no build command"
		} else {
			ours = "`" + ours + "`"
		}
		s.Message += fmt.Sprintf(" Docker built with `%s`; NextServer built with %s.", docker, ours)
		s.Action, s.Command = ActionUseDockerCommand, docker
	case ours != "":
		s.Message += fmt.Sprintf(" NextServer built with `%s`.", ours)
	default:
		s.Message += " NextServer ran no build command."
	}
	return s
}

// insideRelease reports whether p is a file inside one of the release
// folders under releasesDir (not in node_modules) and returns it relative
// to that release folder, with forward slashes.
func insideRelease(releasesDir, p string) (string, bool) {
	norm := func(s string) string {
		s = strings.ReplaceAll(strings.TrimSpace(s), `\`, "/")
		s = strings.TrimPrefix(s, "file:///")
		return strings.TrimRight(s, "/")
	}
	root, f := norm(releasesDir), norm(p)
	if root == "" || len(f) <= len(root)+1 || !strings.EqualFold(f[:len(root)], root) || f[len(root)] != '/' {
		return "", false
	}
	rest := f[len(root)+1:]
	_, rel, ok := strings.Cut(rest, "/") // the release folder's own name
	if !ok || rel == "" {
		return "", false
	}
	if strings.Contains("/"+strings.ToLower(rel)+"/", "/node_modules/") {
		return "", false
	}
	return rel, true
}
