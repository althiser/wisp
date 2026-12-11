package requirements

import (
	"fmt"
	"strings"
	"sync"
)

// ExtensionChecker says which extensions the database's server has
// (pg_available_extensions). ok is false when there is no server to ask
// (managed Postgres not set up).
type ExtensionChecker interface {
	Extensions() (major int, names []string, ok bool)
}

// PackFinder finds an extension pack (SPEC section 22) for an extension
// and a Postgres major version. Section 22 provides the real one; until
// then [NoPacks] finds none.
type PackFinder interface {
	Find(ext string, pgMajor int) (available bool, name string)
}

// NoPacks is the PackFinder with no packs.
type NoPacks struct{}

// Find implements PackFinder.
func (NoPacks) Find(string, int) (bool, string) { return false, "" }

// ProgramFinder looks a program up the way where.exe would with the site's
// PATH, then where installers put it off the PATH. names are the names it
// runs by (without .exe); paths are extra folders to try. dir is the folder
// it was found in.
type ProgramFinder interface {
	Find(names []string, paths []string) (file, dir string, ok bool)
}

// NodeChecker resolves a Node version request. version is the release it
// means; installed says whether it is on this server; ok is false when no
// release matches.
type NodeChecker interface {
	Node(spec string) (version string, installed bool, ok bool)
}

// ServiceChecker answers for services. Provided says NextServer already
// provides the service to this site ("NextServer's Postgres 18"); Offer is
// what NextServer can do instead (turn on Redis, add the database), nil when
// it can't; Answers reports whether address accepts connections from this
// server; Managed reports whether address is NextServer's own server of
// that service.
type ServiceChecker interface {
	Provided(service string) (by string, ok bool)
	Offer(service string) *Action
	Answers(address string) bool
	Managed(service, address string) bool
}

// Env is what Check asks. Nil checkers count as "not found".
type Env struct {
	Catalog    *Catalog
	Extensions ExtensionChecker
	Packs      PackFinder
	Programs   ProgramFinder
	Node       NodeChecker
	Services   ServiceChecker
	// Settings are the site's settings (or, before a site exists, nil):
	// a service's setting there is the address checked.
	Settings map[string]string
	// Commands are the commands NextServer will run ("install", "build",
	// "start"); CommandsFrom says where each came from ("dockerfile" when
	// the Dockerfile's recipe was taken).
	Commands     map[string]string
	CommandsFrom map[string]string
	// NotNeeded are the IDs the user acknowledged.
	NotNeeded map[string]bool
	// Browsers are settings naming a browser's path that exist on disk.
	BrowserPath func(settings map[string]string) (string, bool)
}

// WingetArgs are the arguments of "Install with winget" (SPEC section 21).
func WingetArgs(id string) []string {
	return []string{"install", "--id", id, "--exact", "--silent", "--accept-package-agreements", "--accept-source-agreements", "--scope", "machine"}
}

// WingetCommand is the command line shown before it runs.
func WingetCommand(id string) string { return "winget " + strings.Join(WingetArgs(id), " ") }

// Check gives each requirement its state on this server.
func Check(reqs []Requirement, env Env) []Line {
	if env.Catalog == nil {
		env.Catalog = DefaultCatalog()
	}
	if env.Packs == nil {
		env.Packs = NoPacks{}
	}
	// Addresses are dialled together: each may take a second to fail.
	answers := map[string]bool{}
	if env.Services != nil {
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, r := range reqs {
			if r.Kind != KindService {
				continue
			}
			addr := serviceAddress(r, env.Settings)
			if addr == "" {
				continue
			}
			mu.Lock()
			_, dup := answers[addr]
			answers[addr] = false
			mu.Unlock()
			if dup {
				continue
			}
			wg.Add(1)
			go func(a string) {
				defer wg.Done()
				ok := env.Services.Answers(a)
				mu.Lock()
				answers[a] = ok
				mu.Unlock()
			}(addr)
		}
		wg.Wait()
	}
	out := make([]Line, 0, len(reqs))
	for _, r := range reqs {
		l := checkOne(r, env, answers)
		if env.NotNeeded[r.ID] {
			l.State, l.Action, l.Blocking = StateNotNeeded, nil, false
		}
		l.Blocking = l.State == StateCantRun
		out = append(out, l)
	}
	return out
}

func serviceAddress(r Requirement, settings map[string]string) string {
	if r.Setting != "" {
		if v, ok := settings[r.Setting]; ok {
			if strings.Contains(v, "://") {
				return urlAddress(v, r.Name)
			}
			return v
		}
	}
	return r.Address
}

func checkOne(r Requirement, env Env, answers map[string]bool) Line {
	l := Line{Requirement: r}
	cat := env.Catalog
	switch r.Kind {
	case KindExtension:
		checkExtension(&l, env)
	case KindService:
		checkService(&l, env, answers)
	case KindNative:
		l.State, l.Found = StateReady, "Built during the install"
		l.Message = fmt.Sprintf("%s build native code while installing; the install checks it.", plural(len(r.Packages), "package", "packages"))
	case KindPlatform:
		l.State = StateCantRun
		l.Message = fmt.Sprintf("%s can't run on Windows x64. %s", r.Name, r.Detail)
	case KindProgram:
		checkProgram(&l, env, cat.Program(r.Name), r.Name)
	case KindBrowser:
		checkBrowser(&l, env)
	case KindNode:
		checkNode(&l, env)
	case KindCommand:
		checkCommand(&l, env)
	case KindPackage:
		if r.Detail != "" {
			l.State = StateCantRun
			l.Message = fmt.Sprintf("Docker installed %s, which can't run on Windows. %s", r.Name, r.Detail)
			break
		}
		checkProgram(&l, env, nil, r.Name)
		if l.State != StateReady {
			l.Message = fmt.Sprintf("Docker installed %s. NextServer doesn't know a Windows equivalent; if the app runs it, install it on this server.", r.Name)
		}
	default:
		l.State, l.Message = StateInstall, "Needs "+r.Name+"."
	}
	return l
}

func checkExtension(l *Line, env Env) {
	name := l.Name
	ref := env.Catalog.Extension(name)
	// A database on another server was chosen: that server answers for it.
	if env.Services != nil {
		for _, k := range []string{"DATABASE_URL", "POSTGRES_URL", "PG_URL"} {
			if v := env.Settings[k]; strings.HasPrefix(v, "postgres") {
				if a := urlAddress(v, "postgres"); a != "" && !env.Services.Managed("postgres", a) {
					l.State, l.Found = StateReady, "The database server at "+a
					l.Message = "Uses the Postgres extension " + name + " on " + a + "."
					return
				}
			}
		}
	}
	major, names, ok := 0, []string(nil), false
	if env.Extensions != nil {
		major, names, ok = env.Extensions.Extensions()
	}
	if ok && contains(names, name) {
		l.State, l.Found = StateReady, fmt.Sprintf("NextServer's Postgres %d", major)
		l.Message = "Uses the Postgres extension " + name + "."
		return
	}
	if ref != nil && ref.NoWindows != "" {
		l.State, l.UseServer = StateCantRun, true
		l.Message = fmt.Sprintf("Needs the Postgres extension %s, which has no Windows build. %s", name, ref.NoWindows)
		l.Action = &Action{Kind: ActionUseServer, Label: "Use another server", Setting: "DATABASE_URL"}
		return
	}
	if !ok {
		l.State, l.UseServer = StateProvide, true
		l.Message = "Needs the Postgres extension " + name + ". NextServer's Postgres isn't set up yet."
		l.Action = &Action{Kind: ActionPostgres, Label: "Set up Postgres"}
		return
	}
	if found, pack := env.Packs.Find(name, major); found {
		l.State, l.UseServer = StateProvide, true
		l.Message = fmt.Sprintf("Needs the Postgres extension %s, which NextServer's Postgres %d gets from an extension pack.", name, major)
		l.Action = &Action{Kind: ActionPack, Label: "Install the " + pack + " pack", Pack: pack}
		return
	}
	l.State, l.UseServer = StateAnotherServer, true
	l.Message = fmt.Sprintf("Needs the Postgres extension %s. No Windows build is available for Postgres %d yet.", name, major)
	l.Action = &Action{Kind: ActionUseServer, Label: "Use another server", Setting: "DATABASE_URL"}
}

func checkService(l *Line, env Env, answers map[string]bool) {
	svc := env.Catalog.Service(l.Name)
	title := l.Title
	setting := l.Setting
	if svc != nil {
		title = svc.Title
		if setting == "" {
			setting = svc.Setting
		}
	}
	l.UseServer = true
	useServer := &Action{Kind: ActionUseServer, Label: "Use another server", Setting: setting}
	if env.Services != nil {
		if by, ok := env.Services.Provided(l.Name); ok {
			l.State, l.Found, l.Message = StateReady, by, "Uses "+title+"."
			return
		}
	}
	addr := serviceAddress(l.Requirement, env.Settings)
	managed := env.Services != nil && addr != "" && env.Services.Managed(l.Name, addr)
	if addr != "" && answers[addr] && !managed {
		l.State, l.Found, l.Message = StateReady, addr+" answers from this server", "Uses "+title+" at "+addr+"."
		return
	}
	if env.Services != nil {
		if a := env.Services.Offer(l.Name); a != nil {
			l.State, l.Action = StateProvide, a
			l.Message = "Needs " + title + ". NextServer can provide it."
			return
		}
	}
	l.State, l.Action = StateAnotherServer, useServer
	if addr != "" {
		l.Message = fmt.Sprintf("Needs %s. Nothing answers at %s from this server.", title, addr)
	} else {
		l.Message = "Needs " + title + ". NextServer doesn't provide it."
	}
}

func checkProgram(l *Line, env Env, prog *Program, name string) {
	names := []string{name}
	var paths []string
	title := name
	if prog != nil {
		names, paths, title = prog.Exe, prog.Paths, prog.Title
	}
	if env.Programs != nil {
		if file, dir, ok := env.Programs.Find(names, paths); ok {
			l.State, l.Found, l.Path = StateReady, file, dir
			l.Message = "Runs " + title + "."
			return
		}
	}
	l.State = StateInstall
	l.Message = fmt.Sprintf("Needs %s. It isn't on this server.", names[0])
	switch {
	case prog != nil && prog.Winget != "":
		l.Action = &Action{Kind: ActionWinget, Label: "Install with winget", WingetID: prog.Winget, Command: WingetCommand(prog.Winget)}
	case prog != nil && prog.URL != "":
		l.Action = &Action{Kind: ActionDownload, Label: "Download " + title, URL: prog.URL}
	default:
		l.Action = &Action{Kind: ActionCheck, Label: "Check again"}
	}
}

func checkBrowser(l *Line, env Env) {
	if env.BrowserPath != nil {
		if p, ok := env.BrowserPath(env.Settings); ok {
			l.State, l.Found, l.Message = StateReady, p, l.Name+" uses the browser set in the site's settings."
			return
		}
	}
	if l.Name == "puppeteer" {
		l.State, l.Found = StateReady, "Downloaded by puppeteer when it installs"
		l.Message = "puppeteer downloads its own Chrome during the install."
		return
	}
	checkProgram(l, env, env.Catalog.Program("chrome"), "chrome")
	if l.State == StateReady {
		l.Message = l.Name + " can use Chrome on this server; set its executable path in the site's settings if it doesn't find it."
	} else {
		l.Message = l.Name + " needs a browser, and Chrome isn't on this server."
	}
}

func checkNode(l *Line, env Env) {
	spec := l.Version
	label := spec
	if label == "" {
		label = "the newest LTS"
	}
	if env.Node == nil {
		l.State, l.Message = StateProvide, "Needs Node "+label+", which the first deploy downloads."
		return
	}
	v, installed, ok := env.Node.Node(spec)
	switch {
	case !ok:
		l.State, l.Message = StateInstall, "Needs Node "+label+", and no Node release matches it."
		l.Action = &Action{Kind: ActionCheck, Label: "Check again"}
	case installed:
		l.State, l.Found, l.Message = StateReady, "Node "+v+" on this server", "Runs on Node "+label+"."
	default:
		l.State, l.Message = StateProvide, "Needs Node "+v+", which the first deploy downloads."
	}
}

func checkCommand(l *Line, env Env) {
	which := l.Name
	chosen := strings.TrimSpace(env.Commands[which])
	docker := strings.TrimSpace(l.Command)
	switch {
	case which == "start":
		// Docker's start runs in the container's folder; NextServer starts
		// the app in its own folder. Shown for comparison only.
		l.State, l.Found = StateReady, "NextServer starts it with "+orNone(chosen)
		l.Message = "Docker started it with " + docker + "."
	case env.CommandsFrom[which] == "dockerfile" || sameCommand(chosen, docker):
		l.State, l.Found = StateReady, "From the Dockerfile"
		l.Message = fmt.Sprintf("The %s runs %s, as in the Dockerfile.", which, docker)
	default:
		l.State = StateProvide
		l.Message = fmt.Sprintf("Docker's %s ran %s; NextServer runs %s.", which, docker, orNone(chosen))
		l.Action = &Action{Kind: ActionCommand, Label: "Use Docker's command", Command: docker}
	}
}

func sameCommand(a, b string) bool {
	norm := func(s string) string {
		s = strings.Join(strings.Fields(s), " ")
		s = strings.ReplaceAll(s, "pnpm run ", "pnpm ")
		return s
	}
	return norm(a) == norm(b)
}

func orNone(s string) string {
	if s == "" {
		return "nothing"
	}
	return s
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// Blocking returns the lines that block an import or a first deploy
// (cant_run, not acknowledged).
func Blocking(lines []Line) []Line {
	var out []Line
	for _, l := range lines {
		if l.Blocking {
			out = append(out, l)
		}
	}
	return out
}

// Open counts the lines that still need something done.
func Open(lines []Line) int {
	n := 0
	for _, l := range lines {
		if l.Open() {
			n++
		}
	}
	return n
}

// BlockingMessage is the sentence an import or create is refused with.
func BlockingMessage(lines []Line) string {
	b := Blocking(lines)
	if len(b) == 0 {
		return ""
	}
	if len(b) == 1 {
		return b[0].Message
	}
	return fmt.Sprintf("%s (and %d more that can't run on Windows).", strings.TrimSuffix(b[0].Message, "."), len(b)-1)
}
