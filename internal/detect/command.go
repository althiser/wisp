package detect

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// Program is what an Invocation runs. The deployer maps each to an
// executable: node.exe, pnpm.exe, node.exe npm-cli.js, node.exe npx-cli.js,
// or cmd.exe /d /s /c for ProgShell.
type Program string

// Programs.
const (
	ProgNode  Program = "node"
	ProgPnpm  Program = "pnpm"
	ProgNpm   Program = "npm"
	ProgNpx   Program = "npx"
	ProgShell Program = "shell"
)

// Invocation is a planned command.
type Invocation struct {
	Program Program
	// Args follow the program. For ProgShell, Args is empty and Line holds
	// the command line for cmd.exe.
	Args []string
	Line string
	// NextStart marks node node_modules/next/dist/bin/next start: the
	// supervisor adds -p <port> -H 127.0.0.1 ([Invocation.WithPort]).
	NextStart bool
	// Degraded is true when the app runs under a wrapper (package manager
	// or cmd.exe) that swallows the graceful shutdown signal.
	Degraded bool
	// Runner names a known Node runner (KnownRunners) started directly:
	// Args[0] is its bin script, relative to the project folder unless
	// absolute. tsx starts the app in a child Node process.
	Runner string
}

// Wrapper names the wrapper of a degraded invocation ("pnpm", "npm" or
// "cmd.exe").
func (inv Invocation) Wrapper() string {
	if inv.Program == ProgShell {
		return "cmd.exe"
	}
	return string(inv.Program)
}

// WithPort returns the invocation with the listen port applied: for "next
// start", -p <port> -H 127.0.0.1 (so the app is reachable only through the
// proxy). Other programs read PORT from the environment.
func (inv Invocation) WithPort(port int) Invocation {
	if !inv.NextStart {
		return inv
	}
	out := inv
	out.Args = append(append([]string(nil), inv.Args...), "-p", strconv.Itoa(port), "-H", "127.0.0.1")
	return out
}

// String renders the invocation for logs.
func (inv Invocation) String() string {
	if inv.Program == ProgShell {
		return "cmd.exe /c " + inv.Line
	}
	parts := []string{string(inv.Program)}
	for _, a := range inv.Args {
		if a == "" || strings.ContainsAny(a, " \t\"") {
			a = strconv.Quote(a)
		}
		parts = append(parts, a)
	}
	return strings.Join(parts, " ")
}

// shellMeta are characters that need cmd.exe to mean what the user wrote.
const shellMeta = "&|<>^%()!`$;"

// SplitCommand splits a command line into words, honouring double and single
// quotes. simple is false when the line needs a shell: unbalanced quotes,
// operators or redirections, variable references, or leading VAR=value
// assignments.
func SplitCommand(line string) (words []string, simple bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, false
	}
	simple = true
	var cur strings.Builder
	inWord := false
	var quote rune
	for _, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, inWord = r, true
		case r == ' ' || r == '\t':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			if strings.ContainsRune(shellMeta, r) {
				simple = false
			}
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		simple = false
	}
	if inWord {
		words = append(words, cur.String())
	}
	if len(words) > 0 && strings.Contains(words[0], "=") {
		simple = false // VAR=value cmd: Unix syntax
	}
	return words, simple
}

func isNodeExe(w string) bool {
	w = strings.ToLower(w)
	return w == "node" || w == "node.exe"
}

// PlanCommand plans an install, build or release command. pnpm, npm, npx
// and node commands run their program directly; anything else (or a line
// that needs a shell) runs through cmd.exe.
func PlanCommand(line string) (Invocation, error) {
	words, simple := SplitCommand(line)
	if len(words) == 0 {
		return Invocation{}, errors.New("command is empty")
	}
	if !simple {
		return Invocation{Program: ProgShell, Line: strings.TrimSpace(line)}, nil
	}
	switch first := strings.ToLower(words[0]); {
	case first == "pnpm" || first == "pnpm.exe":
		return Invocation{Program: ProgPnpm, Args: words[1:]}, nil
	case first == "npm":
		return Invocation{Program: ProgNpm, Args: words[1:]}, nil
	case first == "npx":
		return Invocation{Program: ProgNpx, Args: words[1:]}, nil
	case isNodeExe(first):
		return Invocation{Program: ProgNode, Args: words[1:]}, nil
	}
	return Invocation{Program: ProgShell, Line: strings.TrimSpace(line)}, nil
}

// nextBin is the Next.js CLI entry, relative to the project folder.
var nextBin = filepath.Join("node_modules", "next", "dist", "bin", "next")

// PlanStart plans the start command of a site whose project folder is dir.
//   - "next start [flags]" (also via npx) becomes node.exe
//     node_modules/next/dist/bin/next start [flags]; -p/--port and
//     -H/--hostname are dropped because NextServer assigns them.
//   - "node <file> [args]" runs node.exe directly.
//   - "<pnpm|npm> start" or "<pnpm|npm> run <script>" resolves the script
//     from package.json and plans its body the same way when it is simple;
//     otherwise the package manager runs it and the result is Degraded.
//   - Anything else runs through cmd.exe, Degraded.
//   - "tsx <file>", "ts-node <file>" (known Node runners, KnownRunners)
//     become node.exe <the runner's bin script> <file>, when the runner is
//     installed in dir's node_modules or a parent's up to the release top
//     (PlanStartIn). Runner is then set.
func PlanStart(dir, startCommand string) (Invocation, error) {
	return planStart(OS, dir, dir, startCommand, 0)
}

// PlanStartIn is PlanStart for a project folder dir inside top (a workspace
// release): installed runners are also looked for in the node_modules
// folders between dir and top (npm hoists them to the top).
func PlanStartIn(dir, top, startCommand string) (Invocation, error) {
	return planStart(OS, dir, top, startCommand, 0)
}

// KnownRunners are Node programs a start script may name that NextServer
// runs with node.exe directly: command -> package, with the bin script used
// when the package is not installed yet (inspection).
var KnownRunners = map[string]struct{ Package, Bin string }{
	"tsx":         {"tsx", "dist/cli.mjs"},
	"ts-node":     {"ts-node", "dist/bin.js"},
	"ts-node-esm": {"ts-node", "dist/bin-esm.js"},
}

// resolveRunner finds the bin script of a known runner: the package's
// package.json "bin" in dir/node_modules, then each parent up to top.
// Before an install (no node_modules) it returns the known default path
// relative to dir, which the deployer checks again at launch.
func resolveRunner(fsys FS, dir, top, cmd string) (string, bool) {
	r, ok := KnownRunners[strings.ToLower(cmd)]
	if !ok {
		return "", false
	}
	d := dir
	for i := 0; i < 16; i++ {
		pkgDir := filepath.Join(d, "node_modules", filepath.FromSlash(r.Package))
		if bin := packageBin(fsys, pkgDir, strings.ToLower(cmd)); bin != "" {
			if rel, err := filepath.Rel(dir, bin); err == nil && !strings.HasPrefix(rel, "..") {
				return rel, true
			}
			return bin, true
		}
		if strings.EqualFold(filepath.Clean(d), filepath.Clean(top)) {
			break
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return filepath.Join("node_modules", filepath.FromSlash(r.Package), filepath.FromSlash(r.Bin)), true
}

// packageBin returns the absolute bin script called name of the package in
// pkgDir, or "".
func packageBin(fsys FS, pkgDir, name string) string {
	b, err := fsys.ReadFile(filepath.Join(pkgDir, "package.json"))
	if err != nil {
		return ""
	}
	var p struct {
		Name string          `json:"name"`
		Bin  json.RawMessage `json:"bin"`
	}
	if json.Unmarshal(trimBOM(b), &p) != nil {
		return ""
	}
	var rel string
	var one string
	var many map[string]string
	switch {
	case json.Unmarshal(p.Bin, &one) == nil && one != "":
		rel = one
	case json.Unmarshal(p.Bin, &many) == nil:
		rel = many[name]
	}
	if rel == "" {
		return ""
	}
	return filepath.Join(pkgDir, filepath.FromSlash(rel))
}

func planStart(fsys FS, dir, top, line string, depth int) (Invocation, error) {
	words, simple := SplitCommand(line)
	if len(words) == 0 {
		return Invocation{}, errors.New("start command is empty")
	}
	if !simple {
		return Invocation{Program: ProgShell, Line: strings.TrimSpace(line), Degraded: true}, nil
	}
	first := strings.ToLower(words[0])
	if (first == "npx" || first == "pnpx") && len(words) > 1 {
		words, first = words[1:], strings.ToLower(words[1])
	}
	if first == "pnpm" && len(words) > 2 && words[1] == "exec" {
		words, first = words[2:], strings.ToLower(words[2])
	}
	switch {
	case first == "next" && len(words) >= 2 && words[1] == "start":
		return Invocation{Program: ProgNode, Args: append([]string{nextBin, "start"}, stripNextListen(words[2:])...), NextStart: true}, nil
	case isNodeExe(first) && len(words) >= 2:
		return Invocation{Program: ProgNode, Args: words[1:]}, nil
	case len(words) >= 2 && KnownRunners[first].Package != "":
		bin, _ := resolveRunner(fsys, dir, top, first)
		return Invocation{Program: ProgNode, Args: append([]string{bin}, words[1:]...), Runner: first}, nil
	case first == "pnpm" || first == "npm":
		script, ok := scriptName(first, words[1:])
		if !ok {
			return Invocation{Program: Program(first), Args: words[1:], Degraded: true}, nil
		}
		if depth < 3 {
			if pkg, err := readPackageJSON(fsys, dir); err == nil {
				body, found := pkg.Scripts[script]
				if !found {
					return Invocation{}, fmt.Errorf("package.json has no %q script", script)
				}
				if inv, err := planStart(fsys, dir, top, body, depth+1); err == nil && !inv.Degraded {
					return inv, nil
				}
			}
		}
		return Invocation{Program: Program(first), Args: []string{"run", script}, Degraded: true}, nil
	}
	return Invocation{Program: ProgShell, Line: strings.TrimSpace(line), Degraded: true}, nil
}

// scriptName extracts the script a package-manager command runs, for the
// forms "start", "run <s>", "run-script <s>" and (pnpm) "<s>". Extra
// arguments make it not resolvable.
func scriptName(pm string, args []string) (string, bool) {
	switch {
	case len(args) == 1 && args[0] == "start":
		return "start", true
	case len(args) == 2 && (args[0] == "run" || args[0] == "run-script"):
		return args[1], true
	case pm == "pnpm" && len(args) == 1 && !strings.HasPrefix(args[0], "-"):
		return args[0], true
	}
	return "", false
}

func stripNextListen(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-p" || a == "--port" || a == "-H" || a == "--hostname":
			i++ // drop the value too
		case strings.HasPrefix(a, "--port=") || strings.HasPrefix(a, "--hostname="):
		default:
			out = append(out, a)
		}
	}
	return out
}
