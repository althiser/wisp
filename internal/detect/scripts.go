package detect

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Checking where a command's package scripts are (SPEC section 7, "Release
// command"). A release command or background process taken from Docker,
// or typed by the user, often runs package scripts (pnpm db:migrate) that
// only exist in one folder of a workspace. These helpers find that folder
// before anything is built, so a deploy fails at once with a plain
// sentence (or runs the command where its scripts are) instead of failing
// after a long build.
//
// The parsing is deliberately conservative: a command line is split into
// segments on &&, ||, ;, & and | (outside quotes), and only these forms
// count as running a script:
//
//	pnpm <script> [args]     pnpm run <script> [args]
//	npm run <script> [args]  (also run-script)
//	yarn <script> [args]     yarn run <script> [args]
//	bun run <script> [args]
//
// A shorthand (pnpm <x>, yarn <x>, bun run <x>) may also start a program
// of that name, so it counts as a script only when some folder defines it
// or its name has a colon (db:migrate). A line that changes folder (cd,
// pushd) or picks packages itself (--filter, -C, --dir, --prefix,
// --workspace, -w, yarn workspace, --cwd) is left alone: Checked is false.

// ScriptRef is one package script a command line runs.
type ScriptRef struct {
	PM     string // pnpm, npm, yarn or bun
	Script string
	// Explicit is the "run" form of pnpm, npm and yarn: the script must
	// exist. A shorthand may start a program of that name instead.
	Explicit bool
}

// pmBuiltins are package manager commands that are not scripts.
var pmBuiltins = map[string]map[string]bool{
	"pnpm": setOf("add", "audit", "bin", "c", "cat-file", "cat-index", "config", "create", "dedupe", "deploy", "dlx", "doctor",
		"env", "exec", "fetch", "find-hash", "help", "i", "import", "init", "install", "install-test", "it", "licenses", "link",
		"list", "ln", "ls", "outdated", "pack", "patch", "patch-commit", "patch-remove", "prune", "publish", "rb", "rebuild",
		"recursive", "remove", "rm", "root", "run", "run-script", "self-update", "server", "setup", "start", "store", "t", "test",
		"un", "uninstall", "unlink", "up", "update", "upgrade", "version", "why"),
	"yarn": setOf("add", "audit", "autoclean", "bin", "cache", "check", "config", "constraints", "create", "dedupe", "dlx",
		"exec", "explain", "generate-lock-entry", "global", "help", "import", "info", "init", "install", "licenses", "link",
		"list", "login", "logout", "node", "npm", "outdated", "owner", "pack", "patch", "patch-commit", "plugin", "policies",
		"publish", "rebuild", "remove", "run", "set", "start", "tag", "team", "test", "unlink", "unplug", "up", "upgrade",
		"upgrade-interactive", "version", "versions", "why", "workspace", "workspaces"),
}

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// folderFlags are package manager options that choose the folder or the
// packages a command runs in; a line with one is not checked.
var folderFlags = setOf("-C", "--dir", "--filter", "-F", "--prefix", "--workspace", "-w", "--workspaces", "-ws", "-r",
	"--recursive", "--cwd", "--workspace-root", "--include-workspace-root", "--global", "-g")

func isFolderFlag(a string) bool {
	if k, _, ok := strings.Cut(a, "="); ok {
		a = k
	}
	return folderFlags[a]
}

// SplitSegments splits a command line into the commands it runs one after
// another (or in a pipe): on &&, ||, ;, & and |, outside quotes. Segments
// are trimmed; empty ones are dropped.
func SplitSegments(line string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	rs := []rune(line)
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
			cur.WriteRune(r)
		case r == '"' || r == '\'':
			quote = r
			cur.WriteRune(r)
		case r == ';' || r == '&' || r == '|':
			flush()
			if i+1 < len(rs) && rs[i+1] == r {
				i++
			}
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

// CommandScripts returns the package scripts line runs, in order, once
// each. ok is false when the line does something this check does not
// follow (it changes folder, or picks the packages or folder itself);
// then nothing should be concluded from it.
func CommandScripts(line string) (refs []ScriptRef, ok bool) {
	seen := map[string]bool{}
	for _, seg := range SplitSegments(line) {
		words, _ := SplitCommand(seg)
		if len(words) == 0 {
			continue
		}
		first := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(words[0], ".cmd"), ".exe"))
		switch first {
		case "cd", "chdir", "pushd", "popd":
			return nil, false
		case "pnpm", "npm", "yarn", "bun":
		default:
			continue
		}
		for _, a := range words[1:] {
			if isFolderFlag(a) {
				return nil, false
			}
		}
		ref, found := scriptOf(first, words[1:])
		if !found {
			if first == "yarn" && len(words) > 1 && (words[1] == "workspace" || words[1] == "workspaces") {
				return nil, false
			}
			continue
		}
		if !seen[ref.Script] {
			seen[ref.Script] = true
			refs = append(refs, ref)
		}
	}
	return refs, true
}

// scriptOf reads the script one package manager command runs.
func scriptOf(pm string, args []string) (ScriptRef, bool) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return ScriptRef{}, false
	}
	switch pm {
	case "npm":
		if (args[0] == "run" || args[0] == "run-script") && len(args) > 1 && !strings.HasPrefix(args[1], "-") {
			return ScriptRef{PM: pm, Script: args[1], Explicit: true}, true
		}
	case "bun":
		if args[0] == "run" && len(args) > 1 && !strings.HasPrefix(args[1], "-") {
			return ScriptRef{PM: pm, Script: args[1]}, true
		}
	case "pnpm", "yarn":
		if (args[0] == "run" || args[0] == "run-script") && len(args) > 1 && !strings.HasPrefix(args[1], "-") {
			return ScriptRef{PM: pm, Script: args[1], Explicit: true}, true
		}
		if !pmBuiltins[pm][args[0]] {
			return ScriptRef{PM: pm, Script: args[0]}, true
		}
	}
	return ScriptRef{}, false
}

// ScriptLookup returns the scripts of the package.json in dir (slash form,
// relative to the source top, "" for the top); ok is false when there is
// no readable package.json there.
type ScriptLookup func(dir string) (scripts map[string]string, ok bool)

// ScriptsIn reads package.json files below top with readFile, remembering
// each folder's answer.
func ScriptsIn(readFile func(name string) ([]byte, error), top string) ScriptLookup {
	cache := map[string]map[string]string{}
	missing := map[string]bool{}
	return func(dir string) (map[string]string, bool) {
		key := strings.ToLower(dir)
		if s, ok := cache[key]; ok {
			return s, true
		}
		if missing[key] {
			return nil, false
		}
		b, err := readFile(filepath.Join(top, filepath.FromSlash(dir), "package.json"))
		var p struct {
			Scripts map[string]string `json:"scripts"`
		}
		if err != nil || json.Unmarshal(trimBOM(b), &p) != nil {
			missing[key] = true
			return nil, false
		}
		if p.Scripts == nil {
			p.Scripts = map[string]string{}
		}
		cache[key] = p.Scripts
		return p.Scripts, true
	}
}

// Placement statuses (ScriptPlace.Status).
const (
	// PlaceOK: the first folder tried defines every script (or the command
	// runs no scripts this check follows).
	PlaceOK = "ok"
	// PlaceFound: another folder defines every script: Dir.
	PlaceFound = "found"
	// PlaceAmbiguous: several workspace packages define them: Candidates.
	PlaceAmbiguous = "ambiguous"
	// PlaceNotFound: no folder defines them all.
	PlaceNotFound = "not_found"
)

// ScriptPlace says where a command's scripts are defined.
type ScriptPlace struct {
	Status string `json:"status"`
	// Checked is false when the command runs no scripts this check
	// follows (Status is then PlaceOK).
	Checked bool `json:"checked"`
	// Scripts are the scripts the command runs.
	Scripts []string `json:"scripts"`
	// Tried is the first folder tried: where the command is set to run.
	Tried string `json:"tried"`
	// Dir is the folder to run it in (PlaceOK: Tried; PlaceFound: the
	// folder found), slash form relative to the source top, "" the top.
	Dir string `json:"dir"`
	// Missing are the scripts Tried does not define.
	Missing []string `json:"missing"`
	// Candidates are the workspace packages that define every script, for
	// PlaceAmbiguous.
	Candidates []string `json:"candidates"`
}

// PlaceScripts finds the folder where every script line runs is defined:
// the folders of dirs in order (the first is where the command is set to
// run), then the packages of ws. Only one package may match; several are
// PlaceAmbiguous.
func PlaceScripts(look ScriptLookup, ws *Workspace, dirs []string, line string) ScriptPlace {
	tried := ""
	if len(dirs) > 0 {
		tried = dirs[0]
	}
	out := ScriptPlace{Status: PlaceOK, Tried: tried, Dir: tried, Scripts: []string{}, Missing: []string{}, Candidates: []string{}}
	refs, ok := CommandScripts(line)
	if !ok || len(refs) == 0 {
		return out
	}
	// Every folder the search may look at, in order.
	var folders []string
	seen := map[string]bool{}
	add := func(d string) {
		if k := strings.ToLower(d); !seen[k] {
			seen[k] = true
			folders = append(folders, d)
		}
	}
	for _, d := range dirs {
		add(d)
	}
	nDirs := len(folders)
	if ws != nil {
		for _, p := range ws.Packages {
			add(p.Dir)
		}
	}
	defines := func(dir, script string) bool {
		s, ok := look(dir)
		if !ok {
			return false
		}
		_, has := s[script]
		return has
	}
	// A shorthand nobody defines and without a colon is most likely a
	// program (pnpm prisma migrate deploy): not a script.
	var scripts []string
	for _, r := range refs {
		keep := r.Explicit || strings.Contains(r.Script, ":")
		for _, d := range folders {
			if keep {
				break
			}
			keep = defines(d, r.Script)
		}
		if keep {
			scripts = append(scripts, r.Script)
		}
	}
	if len(scripts) == 0 {
		return out
	}
	out.Checked, out.Scripts = true, scripts
	all := func(dir string) bool {
		for _, s := range scripts {
			if !defines(dir, s) {
				return false
			}
		}
		return true
	}
	for _, s := range scripts {
		if !defines(tried, s) {
			out.Missing = append(out.Missing, s)
		}
	}
	for i := 0; i < nDirs; i++ {
		if all(folders[i]) {
			out.Dir = folders[i]
			if i > 0 {
				out.Status = PlaceFound
			}
			return out
		}
	}
	var match []string
	for _, d := range folders[nDirs:] {
		if all(d) {
			match = append(match, d)
		}
	}
	switch len(match) {
	case 0:
		out.Status = PlaceNotFound
	case 1:
		out.Status, out.Dir = PlaceFound, match[0]
	default:
		out.Status, out.Candidates = PlaceAmbiguous, match
	}
	return out
}

// FolderName names a folder of the source in a sentence: "the top folder"
// for "", else the folder.
func FolderName(dir string) string {
	if dir == "" {
		return "the top folder"
	}
	return dir
}

func quotedList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = "`" + n + "`"
	}
	return joinAnd(q)
}

func joinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// Problem is the sentence for a placement that does not work where the
// command is set to run, or "" when it does. what names the command: "The
// release command", "The background process worker".
//
//	The release command runs `db:migrate`, which isn't a script in
//	apps/web's package.json; it's defined in packages/db.
func (p ScriptPlace) Problem(what string) string {
	if p.Status == PlaceOK {
		return ""
	}
	missing := p.Missing
	if len(missing) == 0 {
		missing = p.Scripts
	}
	where := FolderName(p.Tried) + "'s package.json"
	if p.Tried == "" {
		where = "the top folder's package.json"
	}
	s := fmt.Sprintf("%s runs %s, which isn't a script in %s", what, quotedList(missing), where)
	if len(missing) > 1 {
		s = fmt.Sprintf("%s runs %s, which aren't scripts in %s", what, quotedList(missing), where)
	}
	they, them := "it's", "it"
	if len(missing) > 1 {
		they, them = "they're", "them"
	}
	switch p.Status {
	case PlaceFound:
		return s + "; " + they + " defined in " + FolderName(p.Dir) + "."
	case PlaceAmbiguous:
		return s + "; several folders define " + them + " (" + strings.Join(p.Candidates, ", ") + "), so choose the folder it runs in."
	}
	return s + " or in any package of the workspace."
}

// Note is the line the review and settings show when the command runs in
// another folder than the one tried, or "": "Runs in packages/db, where
// these scripts are defined."
func (p ScriptPlace) Note() string {
	if !p.Checked || p.Status != PlaceFound && p.Status != PlaceOK {
		return ""
	}
	these := "this script is"
	if len(p.Scripts) > 1 {
		these = "these scripts are"
	}
	return "Runs in " + FolderName(p.Dir) + ", where " + these + " defined."
}

// ---- TypeScript files run by plain node ----

var tsFileRE = regexp.MustCompile(`(?i)\.(ts|mts|cts)$`)

// TypeScriptEntry returns the first TypeScript file (.ts, .mts, .cts) the
// command line runs with plain node in dir (slash form, relative to the
// source top), following package scripts it runs there and pnpm --filter
// <package> [run] <script> into that package, up to three levels. It
// returns the file and the folder it runs in, or "" when there is none.
// node with options (a loader, --experimental-strip-types) is left alone.
func TypeScriptEntry(look ScriptLookup, ws *Workspace, dir, line string) (file, in string) {
	return tsEntry(look, ws, dir, line, 0)
}

func tsEntry(look ScriptLookup, ws *Workspace, dir, line string, depth int) (string, string) {
	if depth > 3 {
		return "", ""
	}
	for _, seg := range SplitSegments(line) {
		words, _ := SplitCommand(seg)
		if len(words) == 0 {
			continue
		}
		first := strings.ToLower(strings.TrimSuffix(words[0], ".exe"))
		switch first {
		case "node":
			if len(words) > 1 && !strings.HasPrefix(words[1], "-") && tsFileRE.MatchString(words[1]) {
				return words[1], dir
			}
			continue
		case "pnpm", "npm", "yarn", "bun":
		default:
			continue
		}
		target, args := dir, words[1:]
		if first == "pnpm" && len(args) >= 2 && (args[0] == "--filter" || args[0] == "-F") {
			p := packageByName(ws, args[1])
			if p == nil {
				continue
			}
			target, args = p.Dir, args[2:]
		} else if first == "pnpm" && len(args) >= 1 && strings.HasPrefix(args[0], "--filter=") {
			p := packageByName(ws, strings.TrimPrefix(args[0], "--filter="))
			if p == nil {
				continue
			}
			target, args = p.Dir, args[1:]
		}
		ref, ok := scriptOf(first, args)
		if !ok {
			continue
		}
		scripts, ok := look(target)
		if !ok {
			continue
		}
		body, ok := scripts[ref.Script]
		if !ok {
			continue
		}
		if f, in := tsEntry(look, ws, target, body, depth+1); f != "" {
			return f, in
		}
	}
	return "", ""
}

// packageByName finds a workspace package by its package.json name, or by
// its folder ("./packages/db").
func packageByName(ws *Workspace, name string) *WorkspacePackage {
	if ws == nil {
		return nil
	}
	name = strings.Trim(name, `"'`)
	for i := range ws.Packages {
		if ws.Packages[i].Name == name {
			return &ws.Packages[i]
		}
	}
	d := strings.TrimPrefix(path.Clean(strings.TrimPrefix(filepath.ToSlash(name), "./")), "./")
	return ws.Package(d)
}

// NodeRunsTypeScript reports whether Node version v (22.18.0, v24.1.0)
// runs .ts files without options: Node strips TypeScript types by default
// from 22.18 and 23.6. Unreadable versions count as able.
func NodeRunsTypeScript(v string) bool {
	parts := strings.SplitN(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".", 3)
	if len(parts) < 2 {
		return true
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return true
	}
	switch {
	case major >= 24:
		return true
	case major == 23:
		return minor >= 6
	case major == 22:
		return minor >= 18
	}
	return false
}

// TypeScriptProblem is the sentence for a command that runs a TypeScript
// file with a Node that cannot: what names the command ("The release
// command").
func TypeScriptProblem(what, file, in, nodeVersion string) string {
	return fmt.Sprintf("%s runs %s in %s with node, which needs Node 22.18 or later to run TypeScript files; this site uses Node %s. Choose Node 22.18 or later (24 is the current LTS) in the site's settings, then deploy again.",
		what, file, FolderName(in), strings.TrimPrefix(nodeVersion, "v"))
}

// ---- files run with plain node ----

// NodeFiles returns the files the command line runs with plain node
// (node <file> [args], node.exe too), in order. node with options first
// (a loader, --inspect) is left out.
func NodeFiles(line string) []string {
	var out []string
	for _, seg := range SplitSegments(line) {
		words, _ := SplitCommand(seg)
		if len(words) < 2 || !isNodeExe(words[0]) || strings.HasPrefix(words[1], "-") {
			continue
		}
		out = append(out, words[1])
	}
	return out
}

// FilePlace says where a command's node files are.
type FilePlace struct {
	// File is the first file not found in the folder tried ("" when every
	// file is there, or none is anywhere: build output).
	File string
	// Dir is the folder that has every file, when the folder tried does
	// not (found is then true).
	Dir   string
	Found bool
}

// PlaceNodeFiles checks that the files line runs with plain node exist
// relative to dirs[0] (slash form, relative to the source top); when one
// does not, it looks in the other dirs. exists reports whether a path
// (slash form, relative to the top) is a file. A file found nowhere is
// assumed to be made by the build and is not reported.
func PlaceNodeFiles(exists func(rel string) bool, dirs []string, line string) FilePlace {
	files := NodeFiles(line)
	if len(files) == 0 || len(dirs) == 0 {
		return FilePlace{}
	}
	in := func(dir, f string) bool {
		f = filepath.ToSlash(f)
		if path.IsAbs(f) || filepath.IsAbs(f) {
			return true // not relative: not ours to judge
		}
		return exists(path.Join(dir, f))
	}
	var missing string
	for _, f := range files {
		if !in(dirs[0], f) {
			missing = f
			break
		}
	}
	if missing == "" {
		return FilePlace{}
	}
	for _, d := range dirs[1:] {
		all := true
		for _, f := range files {
			all = all && in(d, f)
		}
		if all {
			return FilePlace{File: missing, Dir: d, Found: true}
		}
	}
	return FilePlace{File: missing}
}

// FileProblem is the sentence for a node file not in the folder a command
// runs in: what names the command ("The background process worker").
func FileProblem(what, file, tried string, p FilePlace) string {
	s := fmt.Sprintf("%s runs node %s, but there is no such file in %s (NextServer looked for %s)", what, file, FolderName(tried),
		path.Join(tried, filepath.ToSlash(file)))
	if p.Found {
		return s + "; it is in " + FolderName(p.Dir) + "."
	}
	return s + "."
}
