package iisimport

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// PM2 (SPEC section 18, "What is read"): each user's C:\Users\<u>\.pm2
// and the folder in the machine's PM2_HOME hold dump.pm2, the list
// "pm2 save" wrote: every app's name, folder (pm_cwd), script, arguments,
// interpreter and environment. Nothing here runs pm2; commands.go builds
// the few commands Switch over runs.

// Home is one PM2 home folder.
type Home struct {
	// Path is the PM2_HOME folder (C:\Users\svc-web\.pm2).
	Path string `json:"path"`
	// User is the Windows user whose profile holds it ("" for the machine's
	// PM2_HOME outside a profile).
	User string `json:"user,omitempty"`
	// Profile is that user's profile folder ("" when not under one).
	Profile string `json:"profile,omitempty"`
	// Machine: the folder is the machine environment's PM2_HOME.
	Machine bool `json:"machine,omitempty"`
}

// App is one app of a dump.pm2.
type App struct {
	Home        Home
	Name        string
	ID          int
	Cwd         string
	Script      string
	Args        []string
	Interpreter string
	NodeArgs    []string
	ExecMode    string // fork_mode or cluster_mode
	Instances   int
	Status      string // as saved: online, stopped, errored, ...
	// Env is the app's environment as saved (PM2 saves the environment of
	// the shell that started it plus the app's own variables).
	Env map[string]string
}

// Roots say where PM2 homes are looked for (injectable for tests).
type Roots struct {
	// UsersDir holds the user profiles (C:\Users): each <UsersDir>\<u>\.pm2.
	UsersDir string
	// MachineHome is the machine environment's PM2_HOME ("" when unset).
	MachineHome string
}

// FindHomes returns the PM2 homes with a dump.pm2: each profile's .pm2
// under UsersDir (sorted by user), then the machine's PM2_HOME unless it is
// one of them.
func FindHomes(fsys FS, r Roots) []Home {
	var out []Home
	seen := map[string]bool{}
	if r.UsersDir != "" {
		if ents, err := fsys.ReadDir(r.UsersDir); err == nil {
			sort.Slice(ents, func(i, j int) bool { return strings.ToLower(ents[i].Name()) < strings.ToLower(ents[j].Name()) })
			for _, e := range ents {
				if !e.IsDir() {
					continue
				}
				prof := filepath.Join(r.UsersDir, e.Name())
				home := filepath.Join(prof, ".pm2")
				if _, err := fsys.Stat(filepath.Join(home, "dump.pm2")); err != nil {
					continue
				}
				seen[strings.ToLower(filepath.Clean(home))] = true
				out = append(out, Home{Path: home, User: e.Name(), Profile: prof})
			}
		}
	}
	if m := strings.TrimSpace(r.MachineHome); m != "" {
		m = filepath.Clean(m)
		if seen[strings.ToLower(m)] {
			for i := range out {
				if strings.EqualFold(filepath.Clean(out[i].Path), m) {
					out[i].Machine = true
				}
			}
		} else if _, err := fsys.Stat(filepath.Join(m, "dump.pm2")); err == nil {
			h := Home{Path: m, Machine: true}
			// A PM2_HOME inside a profile belongs to that user.
			if r.UsersDir != "" {
				if rel, err := filepath.Rel(r.UsersDir, m); err == nil && !strings.HasPrefix(rel, "..") && rel != "." {
					u := strings.Split(rel, string(filepath.Separator))[0]
					h.User, h.Profile = u, filepath.Join(r.UsersDir, u)
				}
			}
			out = append(out, h)
		}
	}
	return out
}

// LoadApps reads every home's dump.pm2. A dump that can't be read or
// parsed is reported in problems ("C:\Users\x\.pm2\dump.pm2: …") and its
// apps left out.
func LoadApps(fsys FS, homes []Home) (apps []App, problems []string) {
	for _, h := range homes {
		p := filepath.Join(h.Path, "dump.pm2")
		data, err := fsys.ReadFile(p)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s can't be read: %v", p, err))
			continue
		}
		list, err := ParseDump(data)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s can't be read: %v", p, err))
			continue
		}
		for _, a := range list {
			a.Home = h
			apps = append(apps, a)
		}
	}
	return apps, problems
}

var envName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// ParseDump parses a dump.pm2 (a JSON array of PM2's saved process
// settings). The environment is the "env" object, with the upper-case
// top-level fields PM2 copies there laid over it.
func ParseDump(data []byte) ([]App, error) {
	data = trimBOM(data)
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("not a PM2 dump: %w", err)
	}
	out := make([]App, 0, len(raw))
	for _, m := range raw {
		a := App{Name: jsonString(m["name"]), Cwd: jsonString(m["pm_cwd"]), Script: jsonString(m["pm_exec_path"]),
			Interpreter: jsonString(m["exec_interpreter"]), ExecMode: jsonString(m["exec_mode"]), Status: jsonString(m["status"]),
			Args: jsonArgs(m["args"]), NodeArgs: jsonArgs(m["node_args"]), Env: map[string]string{}}
		if a.Interpreter == "" {
			a.Interpreter = jsonString(m["interpreter"])
		}
		if a.Script == "" {
			a.Script = jsonString(m["script"])
		}
		if a.Cwd == "" {
			a.Cwd = jsonString(m["cwd"])
		}
		a.ID, _ = strconv.Atoi(jsonString(m["pm_id"]))
		a.Instances, _ = strconv.Atoi(jsonString(m["instances"]))
		if a.Name == "" {
			continue
		}
		var env map[string]json.RawMessage
		if json.Unmarshal(m["env"], &env) == nil {
			for k, v := range env {
				if s, ok := jsonScalar(v); ok {
					a.Env[k] = s
				}
			}
		}
		for k, v := range m {
			if !envName.MatchString(k) {
				continue
			}
			if s, ok := jsonScalar(v); ok {
				a.Env[k] = s
			}
		}
		// PM2 keeps the app's own variables as JSON under its name.
		if v, ok := a.Env[a.Name]; ok && strings.HasPrefix(strings.TrimSpace(v), "{") {
			delete(a.Env, a.Name)
		}
		out = append(out, a)
	}
	return out, nil
}

// ParseJList reads "pm2 jlist": each app's name and live status.
func ParseJList(data []byte) (map[string]string, error) {
	var raw []struct {
		Name string `json:"name"`
		PM2  struct {
			Status string `json:"status"`
		} `json:"pm2_env"`
	}
	data = trimBOM(data)
	// pm2 may print lines ("[PM2] Spawning PM2 daemon…") before the JSON.
	for _, line := range strings.SplitAfter(string(data), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[{") || strings.HasPrefix(t, "[]") {
			data = []byte(string(data)[strings.Index(string(data), line):])
			break
		}
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("pm2 jlist: %w", err)
	}
	out := map[string]string{}
	for _, r := range raw {
		out[r.Name] = r.PM2.Status
	}
	return out, nil
}

func trimBOM(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xef && b[1] == 0xbb && b[2] == 0xbf {
		return b[3:]
	}
	return b
}

func jsonString(r json.RawMessage) string {
	s, _ := jsonScalar(r)
	return s
}

// jsonScalar is a string, number or boolean as text.
func jsonScalar(r json.RawMessage) (string, bool) {
	if len(r) == 0 {
		return "", false
	}
	var s string
	if json.Unmarshal(r, &s) == nil {
		return s, true
	}
	var n json.Number
	if json.Unmarshal(r, &n) == nil {
		return n.String(), true
	}
	var b bool
	if json.Unmarshal(r, &b) == nil {
		return strconv.FormatBool(b), true
	}
	return "", false
}

// jsonArgs is a list of strings, or one string split on spaces (PM2 keeps
// either).
func jsonArgs(r json.RawMessage) []string {
	if len(r) == 0 {
		return nil
	}
	var list []any
	if json.Unmarshal(r, &list) == nil {
		out := make([]string, 0, len(list))
		for _, v := range list {
			switch x := v.(type) {
			case string:
				out = append(out, x)
			case float64:
				out = append(out, strconv.FormatFloat(x, 'f', -1, 64))
			}
		}
		return out
	}
	if s, ok := jsonScalar(r); ok && strings.TrimSpace(s) != "" {
		return strings.Fields(s)
	}
	return nil
}

// CommandLine is how PM2 starts the app, for the review: the interpreter
// (when it is not "none"), the script and its arguments.
func (a App) CommandLine() string {
	var parts []string
	if i := strings.TrimSpace(a.Interpreter); i != "" && !strings.EqualFold(i, "none") {
		parts = append(parts, i)
		parts = append(parts, a.NodeArgs...)
	}
	parts = append(parts, quoteArg(a.Script))
	for _, x := range a.Args {
		parts = append(parts, quoteArg(x))
	}
	return strings.Join(parts, " ")
}

func quoteArg(s string) string {
	if s == "" || strings.ContainsAny(s, " \t") {
		return `"` + s + `"`
	}
	return s
}

// ---- matching an upstream port to an app ----

// Listener is a process listening on a TCP port (from the TCP table).
type Listener struct {
	PID         int
	Name        string // node.exe
	CommandLine string
}

// Match ways (Plan.PM2.MatchedBy).
const (
	MatchEnv      = "env"      // the app's PORT setting
	MatchArgs     = "args"     // a -p/--port argument
	MatchListener = "listener" // the process listening on the port runs the app's script (or from its folder)
)

// ArgPort returns the port in a -p/--port argument ("-p 3000",
// "--port=3000", "-p3000"), or 0.
func ArgPort(args []string) int {
	for i, a := range args {
		var v string
		switch {
		case a == "-p" || a == "--port":
			if i+1 < len(args) {
				v = args[i+1]
			}
		case strings.HasPrefix(a, "--port="):
			v = strings.TrimPrefix(a, "--port=")
		case strings.HasPrefix(a, "-p="):
			v = strings.TrimPrefix(a, "-p=")
		case strings.HasPrefix(a, "-p") && len(a) > 2 && a[2] >= '0' && a[2] <= '9':
			v = a[2:]
		}
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 && n < 65536 {
			return n
		}
	}
	return 0
}

// MatchPort finds the app serving port: by its PORT setting, else by a
// -p/--port argument, else by a process listening on the port whose
// command line contains the app's script (else its folder). Among several
// matches of one kind, an app PM2 saved as online wins, then the first.
func MatchPort(apps []App, port int, listeners []Listener) (App, string, bool) {
	want := strconv.Itoa(port)
	pick := func(ok func(App) bool) (App, bool) {
		var found []App
		for _, a := range apps {
			if ok(a) {
				found = append(found, a)
			}
		}
		for _, a := range found {
			if a.Status == "online" {
				return a, true
			}
		}
		if len(found) > 0 {
			return found[0], true
		}
		return App{}, false
	}
	if a, ok := pick(func(a App) bool { return strings.TrimSpace(a.Env["PORT"]) == want }); ok {
		return a, MatchEnv, true
	}
	if a, ok := pick(func(a App) bool { return ArgPort(a.Args) == port }); ok {
		return a, MatchArgs, true
	}
	contains := func(cmd, s string) bool {
		s = strings.TrimSpace(s)
		if s == "" || len(s) < 4 {
			return false
		}
		cmd = strings.ToLower(strings.ReplaceAll(cmd, "/", `\`))
		return strings.Contains(cmd, strings.ToLower(strings.ReplaceAll(s, "/", `\`)))
	}
	for _, l := range listeners {
		if a, ok := pick(func(a App) bool { return contains(l.CommandLine, a.Script) }); ok {
			return a, MatchListener, true
		}
	}
	for _, l := range listeners {
		if a, ok := pick(func(a App) bool { return contains(l.CommandLine, a.Cwd) }); ok {
			return a, MatchListener, true
		}
	}
	return App{}, "", false
}

// ---- the environment ----

// Setting decisions and reasons (Plan.Settings).
const (
	DecisionKept    = "kept"
	DecisionDropped = "dropped"

	ReasonMachine    = "machine"    // equal to this server's own environment
	ReasonWindows    = "windows"    // set by Windows for the user who started PM2
	ReasonPM2        = "pm2"        // PM2's own
	ReasonPort       = "port"       // NextServer assigns ports
	ReasonNextServer = "nextserver" // NextServer sets it (NODE_ENV, HOSTNAME, …)
	ReasonInvalid    = "invalid"    // not a valid setting name
)

// windowsSession are names Windows sets per user or per session; their
// values differ from the service's own, so they can't be compared.
var windowsSession = map[string]bool{
	"USERPROFILE": true, "APPDATA": true, "LOCALAPPDATA": true, "HOMEDRIVE": true, "HOMEPATH": true, "HOMESHARE": true,
	"USERNAME": true, "USERDOMAIN": true, "USERDOMAIN_ROAMINGPROFILE": true, "LOGONSERVER": true, "SESSIONNAME": true,
	"CLIENTNAME": true, "TEMP": true, "TMP": true, "PATH": true, "PATHEXT": true, "PSMODULEPATH": true, "ONEDRIVE": true,
	"ONEDRIVECONSUMER": true, "ONEDRIVECOMMERCIAL": true, "PROMPT": true, "COMSPEC": true, "WINDIR": true, "SYSTEMROOT": true,
	"SYSTEMDRIVE": true, "PROGRAMFILES": true, "PROGRAMFILES(X86)": true, "PROGRAMW6432": true, "COMMONPROGRAMFILES": true,
	"COMMONPROGRAMFILES(X86)": true, "COMMONPROGRAMW6432": true, "PROGRAMDATA": true, "ALLUSERSPROFILE": true, "PUBLIC": true,
	"COMPUTERNAME": true, "OS": true, "NUMBER_OF_PROCESSORS": true, "PROCESSOR_ARCHITECTURE": true, "PROCESSOR_IDENTIFIER": true,
	"PROCESSOR_LEVEL": true, "PROCESSOR_REVISION": true, "DRIVERDATA": true, "TERM": true, "COLORTERM": true, "WT_SESSION": true,
	"WT_PROFILE_ID": true, "TERM_PROGRAM": true, "TERM_PROGRAM_VERSION": true, "PWD": true, "OLDPWD": true, "SHLVL": true,
	"HOME": true, "_": true, "EXEPATH": true, "MSYSTEM": true, "NVM_HOME": true, "NVM_SYMLINK": true,
}

// pm2Own are names PM2 adds to an app's environment (exact case).
var pm2Own = map[string]bool{
	"pm_id": true, "unique_id": true, "name": true, "namespace": true, "status": true, "km_link": true, "vizion_running": true,
	"NODE_APP_INSTANCE": true, "windowsHide": true, "exit_code": true, "created_at": true, "pm_uptime": true, "restart_time": true,
	"unstable_restarts": true, "versioning": true, "version": true, "node_version": true, "instance_var": true,
	"filter_env": true, "merge_logs": true, "vizion": true, "autorestart": true, "autostart": true,
}

var validEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// EnvDecision says whether an app setting is kept, and why not. machine is
// this server's own environment (upper-case names); provided reports the
// names NextServer sets itself.
func EnvDecision(name, value string, machine map[string]string, provided func(string) bool) (decision, reason string) {
	u := strings.ToUpper(name)
	switch {
	case u == "PORT":
		return DecisionDropped, ReasonPort
	case pm2Own[name] || strings.HasPrefix(u, "PM2_") || strings.HasPrefix(u, "NPM_") || strings.HasPrefix(u, "AXM_"):
		return DecisionDropped, ReasonPM2
	case windowsSession[u]:
		return DecisionDropped, ReasonWindows
	case provided != nil && provided(name):
		return DecisionDropped, ReasonNextServer
	case !validEnvName.MatchString(name):
		return DecisionDropped, ReasonInvalid
	}
	if v, ok := machine[u]; ok && v == value {
		return DecisionDropped, ReasonMachine
	}
	return DecisionKept, ""
}

// KeptEnv is the app's environment as the NextServer site gets it: the
// kept settings with their values.
func KeptEnv(a App, machine map[string]string, provided func(string) bool) map[string]string {
	out := map[string]string{}
	for k, v := range a.Env {
		if d, _ := EnvDecision(k, v, machine, provided); d == DecisionKept {
			out[k] = v
		}
	}
	return out
}
