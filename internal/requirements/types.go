package requirements

import (
	"sort"
	"strings"
)

// Kind is what sort of thing is needed.
type Kind string

// Kinds (docs/api.md section 5.9).
const (
	// KindExtension: a Postgres extension (CREATE EXTENSION).
	KindExtension Kind = "extension"
	// KindService: a server the app connects to (postgres, redis, mongodb,
	// mysql, amqp, smtp, s3, ...).
	KindService Kind = "service"
	// KindNative: packages that build native code while installing.
	KindNative Kind = "native"
	// KindPlatform: a package whose os or cpu field leaves out Windows x64.
	KindPlatform Kind = "platform"
	// KindProgram: a program the app runs (ffmpeg, python, git).
	KindProgram Kind = "program"
	// KindBrowser: a browser for puppeteer or playwright.
	KindBrowser Kind = "browser"
	// KindNode: a Node version.
	KindNode Kind = "node"
	// KindCommand: a command Docker used (install, build, start).
	KindCommand Kind = "command"
	// KindPackage: an apt or apk package the catalog doesn't know.
	KindPackage Kind = "package"
)

// State is a requirement's outcome on this server (SPEC section 21,
// "Outcomes").
type State string

// States.
const (
	StateReady         State = "ready"
	StateProvide       State = "provide"
	StateInstall       State = "install"
	StateAnotherServer State = "another_server"
	StateCantRun       State = "cant_run"
	StateNotNeeded     State = "not_needed"
)

// Evidence is where in the project a requirement was found. File is
// relative to the source top in slash form; Line is 1-based (0 unknown);
// Text is the line or value, trimmed and shortened.
type Evidence struct {
	File string `json:"file"`
	Line int    `json:"line,omitempty"`
	Text string `json:"text,omitempty"`
}

// Requirement is one thing the app needs. ID is stable across reads
// ("extension:timescaledb", "program:ffmpeg", "service:redis",
// "command:build"): acknowledgements and stored rows are keyed by it.
type Requirement struct {
	ID    string `json:"id"`
	Kind  Kind   `json:"kind"`
	Name  string `json:"name"`
	Title string `json:"title"`
	// Setting is the setting a service was found in (DATABASE_URL), and
	// Address its host:port ("" when the value has none).
	Setting string `json:"setting,omitempty"`
	Address string `json:"address,omitempty"`
	// Version is a Node version request ("22", ">=20").
	Version string `json:"version,omitempty"`
	// Command is Docker's command for a command requirement; Folder the
	// folder it ran in, relative to the source top.
	Command string `json:"command,omitempty"`
	// Packages lists the packages behind a native or platform requirement.
	Packages []string `json:"packages,omitempty"`
	// Detail is a reason found with the evidence (an os field, a
	// Linux-only package's reason from the catalog).
	Detail   string     `json:"detail,omitempty"`
	Evidence []Evidence `json:"evidence"`
}

// Action is a line's primary action. Kind is one of the Action* constants.
type Action struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	// WingetID and Command (the full command line, shown before it runs)
	// for ActionWinget; URL for ActionDownload; Pack for ActionPack;
	// Setting for ActionUseServer (the setting the address is stored in).
	WingetID string `json:"wingetId,omitempty"`
	Command  string `json:"command,omitempty"`
	URL      string `json:"url,omitempty"`
	Pack     string `json:"pack,omitempty"`
	Setting  string `json:"setting,omitempty"`
}

// Actions.
const (
	ActionWinget    = "winget"     // Install with winget
	ActionDownload  = "download"   // the vendor's download page
	ActionRedis     = "redis"      // Turn on Redis
	ActionDatabase  = "database"   // Add the database
	ActionPostgres  = "postgres"   // Set up Postgres (Settings)
	ActionPack      = "pack"       // Install the extension pack
	ActionUseServer = "use_server" // Paste another server's address
	ActionCommand   = "command"    // Use Docker's command
	ActionCheck     = "check"      // Check again
)

// Line is a requirement with its outcome on this server.
type Line struct {
	Requirement
	State State `json:"state"`
	// Message is the line's one sentence ("Needs ffmpeg. It isn't on this
	// server."); Found says by what a ready line is met ("ffmpeg in
	// C:\Program Files\WinGet\Links").
	Message string  `json:"message"`
	Found   string  `json:"found,omitempty"`
	Action  *Action `json:"action"`
	// UseServer: Use another server is offered besides Action.
	UseServer bool `json:"useServer"`
	// Blocking: the line is cant_run, so import and the first deploy wait.
	Blocking bool `json:"blocking"`
	// Path is the folder a found program is in; the site's processes get it
	// on their PATH.
	Path string `json:"path,omitempty"`
}

// Open reports whether the line still needs something done.
func (l Line) Open() bool { return l.State != StateReady && l.State != StateNotNeeded }

// ID builds a requirement ID.
func ID(k Kind, name string) string { return string(k) + ":" + strings.ToLower(name) }

// set merges requirements by ID, keeping the first's fields and adding
// evidence.
type set struct {
	byID  map[string]*Requirement
	order []string
}

func newSet() *set { return &set{byID: map[string]*Requirement{}} }

const maxEvidence = 8

func (s *set) add(r Requirement) {
	if r.ID == "" {
		r.ID = ID(r.Kind, r.Name)
	}
	if cur, ok := s.byID[r.ID]; ok {
		for _, e := range r.Evidence {
			if len(cur.Evidence) < maxEvidence && !hasEvidence(cur.Evidence, e) {
				cur.Evidence = append(cur.Evidence, e)
			}
		}
		for _, p := range r.Packages {
			if !contains(cur.Packages, p) {
				cur.Packages = append(cur.Packages, p)
			}
		}
		if cur.Setting == "" {
			cur.Setting, cur.Address = r.Setting, r.Address
		}
		if cur.Version == "" {
			cur.Version = r.Version
		}
		if cur.Detail == "" {
			cur.Detail = r.Detail
		}
		return
	}
	if r.Evidence == nil {
		r.Evidence = []Evidence{}
	}
	c := r
	s.byID[r.ID] = &c
	s.order = append(s.order, r.ID)
}

func (s *set) remove(id string) {
	if _, ok := s.byID[id]; !ok {
		return
	}
	delete(s.byID, id)
	for i, x := range s.order {
		if x == id {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
}

// list returns the requirements in a stable order: by kind, then name.
func (s *set) list() []Requirement {
	out := make([]Requirement, 0, len(s.order))
	for _, id := range s.order {
		r := *s.byID[id]
		sort.Strings(r.Packages)
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if ki, kj := kindRank[out[i].Kind], kindRank[out[j].Kind]; ki != kj {
			return ki < kj
		}
		return out[i].Name < out[j].Name
	})
	return out
}

var kindRank = map[Kind]int{KindCommand: 0, KindPlatform: 1, KindExtension: 2, KindService: 3, KindProgram: 4, KindPackage: 5,
	KindBrowser: 6, KindNode: 7, KindNative: 8}

func hasEvidence(es []Evidence, e Evidence) bool {
	for _, x := range es {
		if x.File == e.File && x.Line == e.Line && x.Text == e.Text {
			return true
		}
	}
	return false
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// shorten trims s to n runes with an ellipsis.
func shorten(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
