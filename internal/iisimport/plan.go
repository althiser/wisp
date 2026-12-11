package iisimport

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"nextserver/internal/detect"
	"nextserver/internal/dockerimport"
	"nextserver/internal/iis"
	"nextserver/internal/requirements"
)

// Site kinds (Plan.Kind).
const (
	KindNode        = "node"
	KindStatic      = "static"
	KindUnsupported = "unsupported"
)

// Scan states (Status.State).
const (
	StateOK           = "ok"
	StateNotInstalled = "not_installed"
	StateError        = "error"
)

// ErrNoSite: IIS has no site of that name.
var ErrNoSite = errors.New("IIS has no site of that name")

// Status is the scan of this server: every IIS site's plan.
type Status struct {
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
	Sites   []Plan `json:"sites"`
	// PM2 are the PM2 homes found, with how pm2 is run for each.
	PM2 []PM2HomeInfo `json:"pm2"`
	// Problems are dump.pm2 files that could not be read.
	Problems []string `json:"problems"`
}

// PM2HomeInfo is one PM2 home as the import screen shows it.
type PM2HomeInfo struct {
	Home
	Apps []string `json:"apps"`
	// Command is how pm2 is run for this home; Problem why it can't be
	// found ("" when found).
	Command *PM2Command `json:"command,omitempty"`
	Problem string      `json:"problem,omitempty"`
}

// Plan is what NextServer would make of one IIS site. Like the Docker
// plan, empty optional fields are left out; lists are always present.
// It holds setting names only, never values.
type Plan struct {
	// Site is the IIS site's name; SiteID its id.
	Site   string `json:"site"`
	SiteID int    `json:"siteId"`
	// Name is the suggested NextServer site name.
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Reason says why the kind is unsupported.
	Reason          string    `json:"reason,omitempty"`
	ServerAutoStart bool      `json:"serverAutoStart"`
	PhysicalPath    string    `json:"physicalPath"`
	Bindings        []Binding `json:"bindings"`
	Domains         []string  `json:"domains"`
	// AnyName notes bindings with no host name ("Answers any name on port
	// 443 at 10.0.0.6."): the user types the names.
	AnyName  []string  `json:"anyName"`
	Upstream *Upstream `json:"upstream,omitempty"`
	PM2      *PM2Plan  `json:"pm2,omitempty"`
	Source   *Source   `json:"source,omitempty"`
	Detect   *Detect   `json:"detect,omitempty"`
	// Requirements are what the app needs (SPEC section 21), found in its
	// folder; the engine checks them against this server.
	Requirements []requirements.Line `json:"requirements"`
	Settings     []Setting           `json:"settings"`
	EnvFiles []EnvFile `json:"envFiles"`
	// HTTPS is what HTTPS on this server is turned on with (nil without an
	// HTTPS binding).
	HTTPS        *HTTPS        `json:"https,omitempty"`
	Certificates []Certificate `json:"certificates"`
	// Ports are what Switch over waits for after stopping the IIS site.
	Ports     []Port     `json:"ports"`
	Conflicts []Conflict `json:"conflicts"`
	Attention []Note     `json:"attention"`
	// Fingerprint identifies what the plan was made from; an import is
	// refused when it changed.
	Fingerprint string `json:"fingerprint"`
}

// Binding is one http or https binding of the site.
type Binding struct {
	Protocol string `json:"protocol"`
	IP       string `json:"ip,omitempty"` // "" all addresses
	Port     int    `json:"port"`
	Host     string `json:"host,omitempty"`
	SNI      bool   `json:"sni,omitempty"`
	// Thumbprint and Store are the certificate of an https binding.
	Thumbprint string `json:"thumbprint,omitempty"`
	Store      string `json:"store,omitempty"`
}

// Upstream is the rewrite rule's target.
type Upstream struct {
	Rule  string `json:"rule"`
	URL   string `json:"url"`
	Host  string `json:"host"`
	Port  int    `json:"port"`
	Local bool   `json:"local"`
}

// PM2Plan is the PM2 app that serves the upstream port.
type PM2Plan struct {
	Name      string `json:"name"`
	ID        int    `json:"id"`
	Home      Home   `json:"home"`
	Cwd       string `json:"cwd"`
	Script    string `json:"script"`
	Command   string `json:"command"` // interpreter, script and args, for comparison
	Status    string `json:"status,omitempty"`
	MatchedBy string `json:"matchedBy"` // env, args, listener
	// PM2 is how pm2 is run for its home (nil when not found; Switch over
	// can't stop the app then, and attention says so).
	PM2 *PM2Command `json:"pm2,omitempty"`
}

// Source is the folder the site is made from.
type Source struct {
	Path string `json:"path"`
	// Repo and Branch are the GitHub repo the folder is a clone of (the
	// "Link <repo> for automatic deploys" suggestion); empty otherwise.
	Repo   string `json:"repo,omitempty"`
	Branch string `json:"branch,omitempty"`
	Commit string `json:"commit,omitempty"`
}

// Detect is what inspecting the folder found.
type Detect struct {
	Type           string    `json:"type,omitempty"`
	RootDir        string    `json:"rootDir,omitempty"`
	PackageManager string    `json:"packageManager,omitempty"`
	NodeVersion    string    `json:"nodeVersion,omitempty"`
	InstallCommand string    `json:"installCommand,omitempty"`
	BuildCommand   string    `json:"buildCommand,omitempty"`
	// BuildCommandFrom is "package.json" when BuildCommand is the
	// workspace top's own build script; DetectedBuildCommand is then the
	// per-package command, offered under Advanced (SPEC section 21).
	BuildCommandFrom     string `json:"buildCommandFrom,omitempty"`
	DetectedBuildCommand string `json:"detectedBuildCommand,omitempty"`
	StartCommand   string    `json:"startCommand,omitempty"`
	OutputDir      string    `json:"outputDir,omitempty"`
	Problems       []Problem `json:"problems"`
}

// Problem is a detection problem.
type Problem struct {
	Code     string `json:"code"`
	Blocking bool   `json:"blocking"`
	Message  string `json:"message"`
}

// Setting is one variable of the PM2 app's environment (name only).
type Setting struct {
	Name     string `json:"name"`
	Decision string `json:"decision"` // kept | dropped
	Reason   string `json:"reason,omitempty"`
	// Secret: the name looks like a password or key.
	Secret bool `json:"secret,omitempty"`
}

// EnvFile is a real .env file in the folder, offered as on Add site.
type EnvFile struct {
	File   string `json:"file"`
	Folder string `json:"folder,omitempty"`
	Names  int    `json:"names"`
}

// HTTPS is how HTTPS on this server is turned on.
type HTTPS struct {
	Port    int    `json:"port"`
	Address string `json:"address,omitempty"` // "" all addresses
}

// Certificate is a domain's certificate from its HTTPS binding.
type Certificate struct {
	// Hostname is the binding's host name; "" for a binding with no host
	// name (the certificate is used for the names the user types that it
	// covers).
	Hostname   string    `json:"hostname,omitempty"`
	Thumbprint string    `json:"thumbprint"`
	Store      string    `json:"store,omitempty"`
	Subject    string    `json:"subject,omitempty"`
	Issuer     string    `json:"issuer,omitempty"`
	NotAfter   time.Time `json:"notAfter,omitzero"`
	Names      []string  `json:"names,omitempty"`
	// Found: the certificate is in Local Computer, Personal and usable.
	Found   bool   `json:"found"`
	Problem string `json:"problem,omitempty"`
}

// Port is a port Switch over waits for.
type Port struct {
	Protocol string `json:"protocol"` // http (the sites port) or https
	Port     int    `json:"port"`
	Address  string `json:"address,omitempty"`
}

// Conflict is another IIS site bound to one of the plan's ports.
type Conflict struct {
	Site     string   `json:"site"`
	Port     int      `json:"port"`
	Address  string   `json:"address,omitempty"`
	Bindings []string `json:"bindings"`
	// Importing is set by the engine when that site has an import too.
	Importing bool `json:"importing,omitempty"`
}

// Note is something the review points out.
type Note struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// Scanner reads IIS and PM2 once per call.
type Scanner struct{ o Options }

// New returns a scanner with o's defaults filled in.
func New(o Options) *Scanner {
	o.defaults()
	return &Scanner{o: o}
}

// world is one read of IIS and PM2.
type world struct {
	cfg      *iis.Config
	raw      []byte
	apps     []App
	homes    []Home
	problems []string
	machine  map[string]string
	pm2      map[string]*PM2Command // by home path
	pm2Err   map[string]string
}

func (s *Scanner) configPath() string {
	if s.o.ConfigPath != "" {
		return s.o.ConfigPath
	}
	return iis.DefaultPath()
}

// read loads applicationHost.config and the PM2 dumps. A missing
// applicationHost.config is fs.ErrNotExist.
func (s *Scanner) read() (*world, error) {
	raw, err := s.o.FS.ReadFile(s.configPath())
	if err != nil {
		return nil, err
	}
	cfg, err := iis.ParseApplicationHost(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	w := &world{cfg: cfg, raw: raw, machine: map[string]string{}, pm2: map[string]*PM2Command{}, pm2Err: map[string]string{}}
	for k, v := range s.o.MachineEnv() {
		w.machine[strings.ToUpper(k)] = v
	}
	roots := Roots{}
	if s.o.Roots != nil {
		roots = *s.o.Roots
	} else {
		drive := s.o.Getenv("SystemDrive")
		if drive == "" {
			drive = "C:"
		}
		roots = Roots{UsersDir: drive + `\Users`, MachineHome: w.machine["PM2_HOME"]}
	}
	w.homes = FindHomes(s.o.FS, roots)
	w.apps, w.problems = LoadApps(s.o.FS, w.homes)
	path := s.o.MachinePath
	if path == "" {
		path = w.machine["PATH"]
	}
	for _, h := range w.homes {
		c, err := ResolvePM2(s.o.FS, h, path)
		if err != nil {
			w.pm2Err[h.Path] = err.Error() + "."
		} else {
			w.pm2[h.Path] = &c
		}
	}
	return w, nil
}

// Scan plans every IIS site. No IIS (no applicationHost.config) is
// StateNotInstalled, not an error.
func (s *Scanner) Scan() Status {
	w, err := s.read()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Status{State: StateNotInstalled, Message: "IIS isn't installed on this server.", Sites: []Plan{}, PM2: []PM2HomeInfo{}, Problems: []string{}}
		}
		return Status{State: StateError, Message: "NextServer couldn't read IIS's configuration: " + err.Error(), Sites: []Plan{}, PM2: []PM2HomeInfo{}, Problems: []string{}}
	}
	st := Status{State: StateOK, Sites: []Plan{}, PM2: []PM2HomeInfo{}, Problems: append([]string{}, w.problems...)}
	for _, site := range w.cfg.Sites {
		st.Sites = append(st.Sites, s.plan(w, site))
	}
	for _, h := range w.homes {
		info := PM2HomeInfo{Home: h, Apps: []string{}, Command: w.pm2[h.Path], Problem: w.pm2Err[h.Path]}
		for _, a := range w.apps {
			if a.Home.Path == h.Path {
				info.Apps = append(info.Apps, a.Name)
			}
		}
		st.PM2 = append(st.PM2, info)
	}
	return st
}

// Plan plans one IIS site by name (ErrNoSite when there is none).
func (s *Scanner) Plan(site string) (Plan, error) {
	w, err := s.read()
	if err != nil {
		return Plan{}, err
	}
	for _, x := range w.cfg.Sites {
		if strings.EqualFold(x.Name, site) {
			return s.plan(w, x), nil
		}
	}
	return Plan{}, ErrNoSite
}

// Config reads applicationHost.config alone (Switch over reads the site's
// serverAutoStart and bindings again).
func (s *Scanner) Config() (*iis.Config, error) {
	raw, err := s.o.FS.ReadFile(s.configPath())
	if err != nil {
		return nil, err
	}
	return iis.ParseApplicationHost(bytes.NewReader(raw))
}

// Values are the planned site's settings with their values, read again
// from its PM2 app's dump.pm2 (kept in memory only by the caller). The
// plan must be unchanged (fingerprint), else ChangedError.
func (s *Scanner) Values(p Plan) (map[string]string, error) {
	fresh, err := s.Plan(p.Site)
	if err != nil {
		return nil, err
	}
	if fresh.Fingerprint != p.Fingerprint {
		return nil, &ChangedError{Site: p.Site}
	}
	if p.PM2 == nil {
		return map[string]string{}, nil
	}
	w, err := s.read()
	if err != nil {
		return nil, err
	}
	for _, a := range w.apps {
		if a.Home.Path == p.PM2.Home.Path && a.Name == p.PM2.Name {
			return KeptEnv(a, w.machine, s.o.Provided), nil
		}
	}
	return nil, &ChangedError{Site: p.Site}
}

// ChangedError: the IIS site or its PM2 app changed since the plan.
type ChangedError struct{ Site string }

func (e *ChangedError) Error() string {
	return "the IIS site " + e.Site + " or its PM2 app changed since it was reviewed"
}

// ---- one site ----

func (s *Scanner) plan(w *world, site iis.Site) Plan {
	p := Plan{Site: site.Name, SiteID: site.ID, Name: dockerimport.SiteName(site.Name), ServerAutoStart: site.ServerAutoStart,
		Bindings: []Binding{}, Domains: []string{}, AnyName: []string{}, Settings: []Setting{}, EnvFiles: []EnvFile{},
		Certificates: []Certificate{}, Ports: []Port{}, Conflicts: []Conflict{}, Attention: []Note{}, Requirements: []requirements.Line{}}
	p.PhysicalPath = iis.ExpandPath(site.PhysicalPath(), s.o.Getenv)
	attention := func(kind, msg string) { p.Attention = append(p.Attention, Note{Kind: kind, Message: msg}) }

	// Bindings and domains.
	seenHost := map[string]bool{}
	for _, b := range site.Bindings {
		if !b.HTTP() {
			continue
		}
		pb := Binding{Protocol: b.Protocol, IP: unspec(b.IP), Port: b.Port, Host: b.Host, SNI: b.SNI()}
		if b.Protocol == "https" {
			pb.Thumbprint, pb.Store = b.CertificateHash, b.CertificateStoreName
		}
		p.Bindings = append(p.Bindings, pb)
		if b.Host == "" {
			p.AnyName = append(p.AnyName, fmt.Sprintf("Answers any name on port %d%s.", b.Port, atAddress(pb.IP)))
		} else if !seenHost[b.Host] {
			seenHost[b.Host] = true
			p.Domains = append(p.Domains, b.Host)
		}
	}
	for _, a := range site.Applications {
		if a.Path != "/" {
			attention("application", "The application "+a.Path+" isn't imported: only the site's root is.")
		}
	}

	// HTTPS: the first HTTPS binding's port and address.
	for _, b := range p.Bindings {
		if b.Protocol != "https" {
			continue
		}
		if p.HTTPS == nil {
			p.HTTPS = &HTTPS{Port: b.Port, Address: b.IP}
		} else if b.Port != p.HTTPS.Port || b.IP != p.HTTPS.Address {
			attention("https_binding", fmt.Sprintf("NextServer serves HTTPS on one port and address: port %d%s. The binding on port %d%s isn't moved.",
				p.HTTPS.Port, atAddress(p.HTTPS.Address), b.Port, atAddress(b.IP)))
			continue
		}
		s.certificate(&p, b, attention)
	}
	if p.HTTPS != nil {
		p.Ports = append(p.Ports, Port{Protocol: "https", Port: p.HTTPS.Port, Address: p.HTTPS.Address})
	}
	httpOnSites := false
	for _, b := range p.Bindings {
		if b.Protocol != "http" {
			continue
		}
		if b.Port == s.o.SitesPort {
			httpOnSites = true
		} else {
			attention("http_port", fmt.Sprintf("Plain HTTP on port %d isn't moved: NextServer's sites port is %d.", b.Port, s.o.SitesPort))
		}
	}
	if httpOnSites {
		p.Ports = append(p.Ports, Port{Protocol: "http", Port: s.o.SitesPort, Address: s.o.SitesAddress})
	}

	// Conflicts: other sites bound to the same port and address.
	for _, port := range p.Ports {
		for _, sb := range w.cfg.BindingsOn(port.Address, port.Port) {
			if strings.EqualFold(sb.Site, site.Name) {
				continue
			}
			c := p.conflict(sb.Site, port)
			c.Bindings = append(c.Bindings, sb.Binding.Protocol+" "+sb.Binding.Information)
		}
	}

	// What runs the site.
	wc, err := iis.LoadWebConfig(s.o.FS.ReadFile, p.PhysicalPath)
	if err != nil {
		attention("web_config", "The site's web.config can't be read: "+err.Error())
		wc = &iis.WebConfig{}
	}
	if loc, err := iis.LocationWebConfig(bytes.NewReader(w.raw), site.Name); err == nil {
		wc.Merge(loc)
	}
	if wc.RulesConfigSource != "" && len(wc.Rules) == 0 {
		attention("rewrite_rules", "The URL Rewrite rules are in "+wc.RulesConfigSource+", which NextServer couldn't read.")
	}
	s.classify(w, site, wc, &p)
	if p.Kind != KindUnsupported {
		s.code(w, &p)
	}
	p.Fingerprint = fingerprint(site, p)
	return p
}

func (p *Plan) conflict(site string, port Port) *Conflict {
	for i := range p.Conflicts {
		if p.Conflicts[i].Site == site && p.Conflicts[i].Port == port.Port && p.Conflicts[i].Address == port.Address {
			return &p.Conflicts[i]
		}
	}
	p.Conflicts = append(p.Conflicts, Conflict{Site: site, Port: port.Port, Address: port.Address, Bindings: []string{}})
	return &p.Conflicts[len(p.Conflicts)-1]
}

func unspec(ip string) string {
	if ip == "0.0.0.0" || ip == "::" {
		return ""
	}
	return ip
}

func atAddress(ip string) string {
	if ip == "" {
		return ""
	}
	return " at " + ip
}

// certificate adds the binding's certificate.
func (s *Scanner) certificate(p *Plan, b Binding, attention func(kind, msg string)) {
	where := b.Host
	if where == "" {
		where = fmt.Sprintf("port %d%s", b.Port, atAddress(b.IP))
	}
	if b.Thumbprint == "" {
		attention("certificate", "The HTTPS binding for "+where+" uses the IIS central certificate store or has no certificate. Choose a certificate on the site's HTTPS settings after Switch over.")
		return
	}
	for _, c := range p.Certificates {
		if c.Hostname == b.Host && c.Thumbprint == b.Thumbprint {
			return
		}
	}
	c := Certificate{Hostname: b.Host, Thumbprint: b.Thumbprint, Store: b.Store}
	switch {
	case b.Store != "" && !strings.EqualFold(b.Store, "My"):
		c.Problem = "The certificate is in the " + b.Store + " store. NextServer uses Local Computer, Personal: copy it there."
	case s.o.Certificate == nil:
	default:
		info, ok, err := s.o.Certificate(b.Thumbprint)
		switch {
		case err != nil:
			c.Problem = "The certificate store can't be read: " + err.Error()
		case !ok:
			c.Problem = "The certificate isn't in Local Computer, Personal."
		default:
			c.Subject, c.Issuer, c.NotAfter, c.Names = info.Subject, info.Issuer, info.NotAfter, info.Names
			c.Found, c.Problem = info.Usable, info.Problem
		}
	}
	if c.Problem != "" {
		attention("certificate", "HTTPS for "+where+": "+c.Problem)
	}
	p.Certificates = append(p.Certificates, c)
}

// classify sets the kind: a Node app (a rewrite to a local port a PM2 app
// serves), a static site, or unsupported with the reason.
func (s *Scanner) classify(w *world, site iis.Site, wc *iis.WebConfig, p *Plan) {
	unsupported := func(reason string) { p.Kind, p.Reason = KindUnsupported, reason }
	if up, ok := wc.Upstream(); ok {
		p.Upstream = &Upstream{Rule: up.Rule, URL: up.URL, Host: up.Host, Port: up.Port, Local: up.Local}
		if !up.Local {
			unsupported("It forwards to another server (" + up.Host + ":" + strconv.Itoa(up.Port) + "). Import that server's app there.")
			return
		}
		listeners := s.o.Listeners(up.Port)
		app, by, ok := MatchPort(w.apps, up.Port, listeners)
		if !ok {
			msg := fmt.Sprintf("It forwards to port %d, which no PM2 app on this server uses.", up.Port)
			if len(listeners) > 0 && listeners[0].Name != "" {
				msg = fmt.Sprintf("It forwards to port %d, which %s (process %d) uses, not PM2.", up.Port, listeners[0].Name, listeners[0].PID)
			}
			unsupported(msg)
			return
		}
		p.Kind = KindNode
		p.PM2 = &PM2Plan{Name: app.Name, ID: app.ID, Home: app.Home, Cwd: app.Cwd, Script: app.Script, Command: app.CommandLine(),
			Status: app.Status, MatchedBy: by, PM2: w.pm2[app.Home.Path]}
		if p.PM2.PM2 == nil {
			p.Attention = append(p.Attention, Note{Kind: "pm2", Message: sentence(w.pm2Err[app.Home.Path], "pm2 wasn't found.") + " Switch over can't stop the PM2 app."})
		}
		if _, err := PM2Spec(PM2Command{Path: `C:\pm2.cmd`}, app.Home, `C:\Windows`, "", "stop", app.Name); err != nil {
			p.Attention = append(p.Attention, Note{Kind: "pm2", Message: "The PM2 app's name " + app.Name + " has characters NextServer can't pass to pm2. Rename it in PM2 first."})
		}
		if app.Status != "" && app.Status != "online" {
			p.Attention = append(p.Attention, Note{Kind: "pm2", Message: "PM2 saved " + app.Name + " as " + app.Status + "."})
		}
		if app.Instances > 1 || strings.HasPrefix(app.ExecMode, "cluster") {
			n := app.Instances
			if n < 1 {
				n = 1
			}
			p.Attention = append(p.Attention, Note{Kind: "pm2", Message: fmt.Sprintf("PM2 runs %s in cluster mode (%d instances). NextServer runs one.", app.Name, n)})
		}
		s.settings(w, app, p)
		return
	}
	for _, h := range wc.Handlers {
		switch {
		case h.IISNode():
			unsupported("It runs Node inside IIS (iisnode). Add its folder as a site instead.")
			return
		case h.ASPNETCore():
			unsupported("It's an ASP.NET Core app, which NextServer doesn't run.")
			return
		case h.PHP():
			unsupported("It runs PHP, which NextServer doesn't run.")
			return
		}
	}
	if wc.SystemWeb {
		unsupported("It's a classic ASP.NET app, which NextServer doesn't run.")
		return
	}
	if p.PhysicalPath == "" {
		unsupported("It has no folder.")
		return
	}
	ents, err := s.o.FS.ReadDir(p.PhysicalPath)
	if err != nil {
		unsupported("Its folder " + p.PhysicalPath + " can't be read.")
		return
	}
	files := 0
	for _, e := range ents {
		n := strings.ToLower(e.Name())
		switch {
		case strings.HasSuffix(n, ".aspx") || strings.HasSuffix(n, ".asmx") || strings.HasSuffix(n, ".ashx") || strings.HasSuffix(n, ".svc") ||
			n == "global.asax" || (n == "bin" && e.IsDir() && hasDLL(s.o.FS, filepath.Join(p.PhysicalPath, e.Name()))):
			unsupported("It's a classic ASP.NET app, which NextServer doesn't run.")
			return
		case strings.HasSuffix(n, ".php"):
			unsupported("It runs PHP, which NextServer doesn't run.")
			return
		case strings.HasSuffix(n, ".asp"):
			unsupported("It's a classic ASP site, which NextServer doesn't run.")
			return
		}
		if n != "web.config" {
			files++
		}
	}
	if files == 0 {
		unsupported("Its folder " + p.PhysicalPath + " is empty.")
		return
	}
	p.Kind = KindStatic
}

func hasDLL(fsys FS, dir string) bool {
	ents, err := fsys.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if strings.HasSuffix(strings.ToLower(e.Name()), ".dll") {
			return true
		}
	}
	return false
}

func sentence(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// settings lists the PM2 app's environment by name.
func (s *Scanner) settings(w *world, app App, p *Plan) {
	names := make([]string, 0, len(app.Env))
	for k := range app.Env {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool { return strings.ToLower(names[i]) < strings.ToLower(names[j]) })
	for _, k := range names {
		d, r := EnvDecision(k, app.Env[k], w.machine, s.o.Provided)
		p.Settings = append(p.Settings, Setting{Name: k, Decision: d, Reason: r, Secret: d == DecisionKept && dockerimport.SecretName(k)})
	}
}

// code sets the source folder, the clone's repo and what detection finds.
func (s *Scanner) code(w *world, p *Plan) {
	folder := p.PhysicalPath
	if p.Kind == KindNode {
		folder = p.PM2.Cwd
	}
	if folder == "" {
		p.Kind, p.Reason = KindUnsupported, "PM2 has no folder for "+p.PM2.Name+"."
		return
	}
	if fi, err := s.o.FS.Stat(folder); err != nil || !fi.IsDir() {
		p.Kind, p.Reason = KindUnsupported, "Its folder "+folder+" can't be read."
		return
	}
	p.Source = &Source{Path: folder}
	if repo, branch, commit, ok := dockerimport.CloneOf(dockerFS{s.o.FS}, folder); ok {
		p.Source.Repo, p.Source.Branch, p.Source.Commit = repo, branch, commit
	}
	det, err := s.o.Inspect(folder, "")
	if err != nil {
		p.Attention = append(p.Attention, Note{Kind: "detect", Message: "NextServer couldn't inspect " + folder + ": " + err.Error()})
		return
	}
	d := &Detect{Type: string(det.Type), RootDir: det.RootDir, PackageManager: det.PackageManager, NodeVersion: det.NodeVersion,
		InstallCommand: det.InstallCommand, BuildCommand: det.BuildCommand, StartCommand: det.StartCommand, OutputDir: det.OutputDir,
		BuildCommandFrom: det.BuildCommandFrom, DetectedBuildCommand: det.PackageBuildCommand, Problems: []Problem{}}
	for _, pr := range det.Problems {
		d.Problems = append(d.Problems, Problem{Code: pr.Code, Blocking: pr.Blocking, Message: pr.Message})
	}
	p.Detect = d
	if p.Kind == KindStatic && det.Type != "" && det.Type != detect.TypeStatic {
		p.Attention = append(p.Attention, Note{Kind: "detect", Message: "The folder holds a " + string(det.Type) + " project; NextServer builds and runs it rather than serving the files as IIS did."})
	}
	if p.Kind == KindNode && det.Type == detect.TypeStatic {
		p.Attention = append(p.Attention, Note{Kind: "detect", Message: "The PM2 app's folder looks like a static site; NextServer serves its files."})
	}
	for _, f := range det.EnvFiles {
		n := 0
		for _, k := range f.Keys {
			if !s.o.Provided(k) {
				n++
			}
		}
		if n > 0 {
			p.EnvFiles = append(p.EnvFiles, EnvFile{File: f.Name, Folder: f.Folder, Names: n})
		}
	}
	// What the app needs (SPEC section 21), from the folder; checked against
	// this server by the engine.
	src := requirements.Source{FS: s.o.FS, Top: folder, App: det.RootDir, NodeVersion: det.NodeVersion}
	p.Requirements = requirements.Check(requirements.Collect(src, nil), requirements.Env{
		Commands: map[string]string{"install": det.InstallCommand, "build": det.BuildCommand, "start": det.StartCommand}})
}

// dockerFS adapts FS to dockerimport.FS.
type dockerFS struct{ FS }

// fingerprint covers what the import depends on: the site's bindings,
// folder, rewrite target and PM2 app (folder, script, setting names).
func fingerprint(site iis.Site, p Plan) string {
	h := sha256.New()
	add := func(parts ...string) {
		for _, s := range parts {
			h.Write([]byte(s))
			h.Write([]byte{0})
		}
		h.Write([]byte{1})
	}
	add(site.Name, strconv.Itoa(site.ID), p.PhysicalPath, p.Kind)
	for _, b := range p.Bindings {
		add(b.Protocol, b.IP, strconv.Itoa(b.Port), b.Host, b.Thumbprint)
	}
	if u := p.Upstream; u != nil {
		add(u.URL)
	}
	if a := p.PM2; a != nil {
		add(a.Home.Path, a.Name, a.Cwd, a.Script, a.Command)
	}
	for _, st := range p.Settings {
		add(st.Name, st.Decision)
	}
	return "v1:" + hex.EncodeToString(h.Sum(nil))[:32]
}
