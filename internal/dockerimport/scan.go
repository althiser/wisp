package dockerimport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sort"
	"strings"

	"nextserver/internal/detect"
	"nextserver/internal/docker"
	"nextserver/internal/requirements"
)

// Options configure a [Scanner].
type Options struct {
	// Docker is the engine client (*docker.Client). Required.
	Docker Docker
	// FS reads compose files, build folders and .git; nil is the real file
	// system.
	FS FS
	// Inspect inspects a build folder; nil is [DetectInspector].
	Inspect Inspector
	// WSLDistros are the WSL distributions to try for bare Linux paths. The
	// NextServer service sees none (S9), so this is usually empty and such
	// paths are unreadable.
	WSLDistros []string
	// ManagedPostgresMajor is the managed PostgreSQL's major version (18);
	// 0 skips the version comparison.
	ManagedPostgresMajor int
	// ManagedExtensions are the extensions the managed build ships (the
	// names of its share\extension\*.control files); nil skips the
	// comparison.
	ManagedExtensions []string
	// LocalAddrs lists this PC's own addresses, for settings that name the
	// database by address (SPEC section 20); nil is [LocalAddrs] (every
	// network interface).
	LocalAddrs func() ([]net.IP, error)
}

// Scanner reads Docker and the file system and produces import plans. It
// never changes anything in Docker: it lists and inspects, and runs only the
// read-only commands of package docker (postgres --version and three fixed
// psql queries) for [Scanner.Plan].
type Scanner struct {
	dk      Docker
	fs      FS
	inspect Inspector
	distros []string
	pgMajor int
	pgExt   map[string]bool
	// localAddrs lists this PC's own addresses.
	localAddrs func() ([]net.IP, error)
}

// New returns a Scanner.
func New(o Options) (*Scanner, error) {
	if o.Docker == nil {
		return nil, errors.New("dockerimport: no Docker client")
	}
	s := &Scanner{dk: o.Docker, fs: o.FS, inspect: o.Inspect, distros: o.WSLDistros, pgMajor: o.ManagedPostgresMajor, localAddrs: o.LocalAddrs}
	if s.localAddrs == nil {
		s.localAddrs = LocalAddrs
	}
	if s.fs == nil {
		s.fs = OSFS{}
	}
	if s.inspect == nil {
		s.inspect = DetectInspector
	}
	if o.ManagedExtensions != nil {
		s.pgExt = map[string]bool{"plpgsql": true}
		for _, e := range o.ManagedExtensions {
			s.pgExt[strings.ToLower(e)] = true
		}
	}
	return s, nil
}

// ErrNoProject: no container belongs to that compose project (any more).
var ErrNoProject = errors.New("dockerimport: no Docker containers belong to that compose project")

// Overview lists every compose project with its containers and a verdict,
// and the containers no compose project started. It reads compose files and
// Git clones but runs nothing in containers.
func (s *Scanner) Overview(ctx context.Context) (Overview, error) {
	sn, err := load(ctx, s.dk)
	if err != nil {
		return Overview{}, err
	}
	ov := Overview{Projects: []ProjectSummary{}, Standalone: []ContainerSummary{}}
	byProject := map[string][]docker.Container{}
	for _, lc := range sn.list {
		p := lc.Labels[LabelProject]
		if p == "" {
			ov.Standalone = append(ov.Standalone, summarise(lc))
			continue
		}
		byProject[p] = append(byProject[p], lc)
	}
	names := make([]string, 0, len(byProject))
	for p := range byProject {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		ps := ProjectSummary{Project: p, Containers: []ContainerSummary{}}
		for _, lc := range byProject[p] {
			cs := summarise(lc)
			if c := sn.byID[lc.ID]; c != nil {
				cs.RestartPolicy = c.restartPolicy()
			}
			if cs.State == "running" {
				ps.Running++
			}
			ps.Containers = append(ps.Containers, cs)
		}
		sort.Slice(ps.Containers, func(i, j int) bool { return ps.Containers[i].Name < ps.Containers[j].Name })
		pl, err := s.build(ctx, sn, p, false)
		if err != nil {
			return Overview{}, err
		}
		ps.Verdict, ps.Reason = pl.Verdict, pl.Reason
		if pl.Web != nil {
			ps.Web = pl.Web.Service
		}
		ov.Projects = append(ov.Projects, ps)
	}
	sort.Slice(ov.Standalone, func(i, j int) bool { return ov.Standalone[i].Name < ov.Standalone[j].Name })
	return ov, nil
}

func summarise(lc docker.Container) ContainerSummary {
	cs := ContainerSummary{ID: lc.ID, Name: strings.TrimPrefix(firstName(lc.Names), "/"), Service: lc.Labels[LabelService],
		Image: lc.Image, State: lc.State, Status: lc.Status, Ports: []string{}}
	for _, p := range lc.Ports {
		if p.PublicPort == 0 {
			continue
		}
		ip := p.IP
		if ip == "" {
			ip = "0.0.0.0"
		}
		cs.Ports = append(cs.Ports, fmt.Sprintf("%s:%d->%d/%s", ip, p.PublicPort, p.PrivatePort, p.Type))
	}
	cs.Ports = uniqSorted(cs.Ports)
	if cs.Ports == nil {
		cs.Ports = []string{}
	}
	return cs
}

// Plan scans one compose project and returns its import plan, including the
// database checks (which run postgres --version and the fixed psql queries
// in the database container) and volume sizes.
func (s *Scanner) Plan(ctx context.Context, project string) (Plan, error) {
	sn, err := load(ctx, s.dk)
	if err != nil {
		return Plan{}, err
	}
	return s.build(ctx, sn, project, true)
}

// DatabaseCopy is what copying a project's database again needs: a fresh
// plan (its settings, database, containers and fingerprint) and the
// database container's password. It holds a secret: keep it in memory,
// never log or return it.
type DatabaseCopy struct {
	Plan Plan
	// Password is the database container's POSTGRES_PASSWORD ("" when
	// none or no database is planned).
	Password string
}

// Database scans one compose project again for its database only, as the
// engine's "Copy the database from Docker" needs it (SPEC section 20): the
// plan without inspecting the build folder or sizing volumes, with the
// database checks run when a database is found.
func (s *Scanner) Database(ctx context.Context, project string) (DatabaseCopy, error) {
	sn, err := load(ctx, s.dk)
	if err != nil {
		return DatabaseCopy{}, err
	}
	p, err := s.build(ctx, sn, project, false)
	if err != nil {
		return DatabaseCopy{}, err
	}
	out := DatabaseCopy{Plan: p}
	if p.Database == nil {
		return out, nil
	}
	c := sn.byID[p.Database.ContainerID]
	if c == nil {
		return out, nil
	}
	s.checkPostgres(ctx, out.Plan.Database, c)
	out.Password = c.env["POSTGRES_PASSWORD"]
	return out, nil
}

// svc is one compose service of the project with its containers.
type svc struct {
	name    string
	ctrs    []*ctr // running first, then by container number
	rep     *ctr
	compose *composeService // nil when the compose files were not read
	set     *composeSet     // the compose files its containers recorded
	family  string
	routing bool // routing labels name a domain
}

// builder holds one plan being made.
type builder struct {
	s       *Scanner
	sn      *snapshot
	full    bool
	p       *Plan
	members []*ctr
	svcs    map[string]*svc
	order   []string
	compose *composeProject // the web service's compose files
	sets    map[string]*composeSet
	// composeWhy says why the compose files were not read ("" when read).
	composeWhy string
	web        *svc
	buildDir   string            // the web service's build folder as read on this PC
	app        map[string]string // service -> role, for web, background, release
	dbCtr      *ctr
	redisCtr   *ctr
	ws         *detect.Workspace // the source's workspace (after detect), or nil
	// addrs are this PC's addresses (read once, when a setting names a
	// server by address).
	addrs     []net.IP
	addrsRead bool
	// unmatched is the first postgres setting naming a server by address
	// that no Postgres container publishes (Plan.DatabaseAddress).
	unmatched *DatabaseAddress
}

func (s *Scanner) build(ctx context.Context, sn *snapshot, project string, full bool) (Plan, error) {
	b := &builder{s: s, sn: sn, full: full, svcs: map[string]*svc{}, app: map[string]string{}}
	for _, c := range sn.all {
		if c.project == project {
			b.members = append(b.members, c)
		}
	}
	if len(b.members) == 0 {
		return Plan{}, ErrNoProject
	}
	b.p = &Plan{Project: project, Name: SiteName(project), WebAlternatives: []string{}, Background: []Service{},
		Settings: []Setting{}, Domains: []Domain{}, Volumes: []Volume{}, Stop: []StopContainer{},
		Attention: []Attention{}, Missing: []string{}, Containers: []ContainerRef{}, Requirements: []requirements.Line{}}
	b.readCompose()
	b.groupServices()
	b.chooseWeb()
	b.composeNotes()
	if b.web == nil {
		b.p.Verdict = VerdictCannotImport
		b.p.Reason = "No service publishes a port or has a routing label, so there is no website to import."
		if len(b.svcs) > 0 && b.allInfra() {
			b.p.Reason = "This project only runs databases, caches or proxies; there is no website to import."
		}
		b.p.Fingerprint = fingerprint(nil)
		return *b.p, nil
	}
	b.findSource()
	b.findAppServices()
	b.settings()
	if full {
		if b.p.Database != nil {
			b.s.checkPostgres(ctx, b.p.Database, b.dbCtr)
			if b.p.Database.Verdict == DBCheckFailed {
				b.attend(Attention{Kind: "database_check", Service: b.p.Database.Service,
					Message: b.p.Database.Reason + " The site can be imported without its database."})
			}
		}
		b.volumeSizes(ctx)
		b.detect()
		b.placeCommands()
	} else if b.p.Database != nil {
		b.p.Database.Verdict = DBNotChecked
	}
	b.domains()
	b.stopList()
	b.otherServices()
	b.finish()
	return *b.p, nil
}

func (b *builder) attend(a Attention) { b.p.Attention = append(b.p.Attention, a) }

// composeSet is one set of compose files as Docker recorded them on a
// container: the project folder and the config files. Containers of one
// project normally agree; when a project was started from two folders (a
// Git worktree beside the main checkout, say), each service is read from
// the files its own containers name, never from another service's.
type composeSet struct {
	work    string   // the project folder Docker recorded ("" when not)
	files   []string // the config files
	base    string   // what relative paths resolve against
	proj    *composeProject
	why     string // why the files were not read ("" when read)
	whyKind string // the attention kind for why
}

func composeKey(labels map[string]string) string {
	return labels[LabelWorkingDir] + "\x00" + labels[LabelConfigFiles]
}

// folder is the set's project folder for messages.
func (s *composeSet) folder() string {
	if s.work != "" {
		return s.work
	}
	return s.base
}

// readCompose reads every distinct set of compose files the project's
// containers recorded.
func (b *builder) readCompose() {
	b.sets = map[string]*composeSet{}
	for _, c := range b.members {
		labels := c.d.Config.Labels
		if labels[LabelConfigFiles] == "" {
			continue // created another way: it takes its service's files
		}
		k := composeKey(labels)
		if b.sets[k] == nil {
			b.sets[k] = b.readComposeSet(labels)
		}
	}
}

func (b *builder) readComposeSet(labels map[string]string) *composeSet {
	set := &composeSet{work: labels[LabelWorkingDir]}
	for _, f := range strings.Split(labels[LabelConfigFiles], ",") {
		if f = strings.TrimSpace(f); f != "" {
			set.files = append(set.files, f)
		}
	}
	if len(set.files) == 0 {
		set.why, set.whyKind = "Docker recorded no compose file for this project.", "no_compose_file"
		return set
	}
	set.base = set.work
	if set.base == "" {
		set.base = dirNative(set.files[0])
	}
	var merged *composeProject
	for _, f := range set.files {
		var data []byte
		var lastErr error
		read := false
		for _, cand := range HostCandidates(f, b.s.distros) {
			d, err := b.s.fs.ReadFile(cand)
			if err == nil {
				data, read = d, true
				break
			}
			lastErr = err
		}
		if !read {
			set.why, set.whyKind = unreadableReason("compose file", f, lastErr), "compose_unreadable"
			return set
		}
		cp, err := parseCompose(data, set.base)
		if err != nil {
			set.why, set.whyKind = "The compose file "+f+" could not be read as YAML.", "compose_unreadable"
			return set
		}
		if merged == nil {
			merged = cp
		} else {
			merged.merge(cp)
		}
	}
	set.proj = merged
	return set
}

var noComposeSet = &composeSet{why: "Docker recorded no compose file for this project.", whyKind: "no_compose_file"}

// setOf is the compose set c recorded; for a container without compose
// labels, the set another container of its service recorded, else the
// first one the project recorded, else the "no compose file" set.
func (b *builder) setOf(c *ctr, v *svc) *composeSet {
	if c.d.Config.Labels[LabelConfigFiles] != "" {
		return b.sets[composeKey(c.d.Config.Labels)]
	}
	if v != nil {
		for _, o := range v.ctrs {
			if o.d.Config.Labels[LabelConfigFiles] != "" {
				return b.sets[composeKey(o.d.Config.Labels)]
			}
		}
	}
	for _, o := range b.members {
		if o.d.Config.Labels[LabelConfigFiles] != "" {
			return b.sets[composeKey(o.d.Config.Labels)]
		}
	}
	return noComposeSet
}

// composeNotes runs once the web service is known: the web service's
// compose files speak for the project (include:, top-level secrets, why
// they could not be read), and when services were started from different
// project folders, both folders are named.
func (b *builder) composeNotes() {
	var set *composeSet
	if b.web != nil {
		set = b.web.set
	} else {
		set = b.setOf(b.members[0], nil)
	}
	b.compose, b.composeWhy = set.proj, set.why
	if set.why != "" {
		b.attend(Attention{Kind: set.whyKind, Message: set.why})
	}
	if p := set.proj; p != nil {
		if p.Include {
			b.attend(Attention{Kind: "include", Message: "The compose file uses include:, which NextServer does not follow; services defined in included files are read from their containers only."})
		}
		if len(p.Secrets) > 0 {
			b.attend(Attention{Kind: "secrets", Message: "The compose file defines secrets (" + strings.Join(p.Secrets, ", ") + "); secret files are not carried over."})
		}
	}
	folders := map[string][]string{} // project folder -> its services
	var order []string
	for _, n := range b.order {
		v := b.svcs[n]
		if v.set != set && v.set != noComposeSet && v.set.why != "" && !b.hasAttentionMessage(v.set.why) {
			b.attend(Attention{Kind: v.set.whyKind, Service: n, Message: v.set.why})
		}
		f := v.set.folder()
		if f == "" {
			continue
		}
		if _, ok := folders[f]; !ok {
			order = append(order, f)
		}
		folders[f] = append(folders[f], n)
	}
	if len(order) < 2 {
		return
	}
	first := set.folder()
	sort.SliceStable(order, func(i, j int) bool { return order[i] == first && order[j] != first })
	parts := make([]string, 0, len(order))
	for _, f := range order {
		parts = append(parts, joinNames(folders[f])+" from "+f)
	}
	msg := "The services of this project were started from different folders: " + strings.Join(parts, ", and ") + "."
	if b.web != nil && first != "" {
		msg += " NextServer reads each service from its own folder, so the website's code comes from " + first + "."
	}
	b.attend(Attention{Kind: "project_folders", Message: msg})
}

func (b *builder) hasAttentionMessage(m string) bool {
	for _, a := range b.p.Attention {
		if a.Message == m {
			return true
		}
	}
	return false
}

// joinNames joins names as "a", "a and b", "a, b and c".
func joinNames(n []string) string {
	switch len(n) {
	case 0:
		return ""
	case 1:
		return n[0]
	}
	return strings.Join(n[:len(n)-1], ", ") + " and " + n[len(n)-1]
}

// groupServices groups the project's containers by compose service.
// One-off containers (docker compose run) are left out. Each service is
// read from the compose files its own containers recorded (its running
// container's, when they differ).
func (b *builder) groupServices() {
	for _, c := range b.members {
		if c.oneoff || c.service == "" {
			continue
		}
		v := b.svcs[c.service]
		if v == nil {
			v = &svc{name: c.service}
			b.svcs[c.service] = v
			b.order = append(b.order, c.service)
		}
		v.ctrs = append(v.ctrs, c)
	}
	sort.Strings(b.order)
	for _, v := range b.svcs {
		sort.SliceStable(v.ctrs, func(i, j int) bool {
			a, c := v.ctrs[i], v.ctrs[j]
			if a.running() != c.running() {
				return a.running()
			}
			return a.number < c.number
		})
		v.rep = v.ctrs[0]
		v.set = b.setOf(v.rep, v)
		if v.set.proj != nil {
			v.compose = v.set.proj.Services[v.name]
		}
		v.family = imageFamily(v.rep.imageRef())
		if v.compose != nil && v.compose.HasBuild {
			v.family = "" // built from source: never infrastructure
		}
		v.routing = len(domainsFrom(v.rep.d.Config.Labels, "")) > 0
	}
}

func (b *builder) allInfra() bool {
	for _, v := range b.svcs {
		if v.family == "" {
			return false
		}
	}
	return true
}

func (v *svc) hasBuild() bool { return v.compose != nil && v.compose.HasBuild }

// chooseWeb picks the web service. Candidates are services that publish a
// host port or carry a routing label, and are not a database, cache or
// reverse proxy image. They are ranked by, in order: built from source
// (a build: section) over image-only; running over stopped; carrying a
// routing label; the lowest published host port; the service name. The
// rest are listed as alternatives.
func (b *builder) chooseWeb() {
	type cand struct {
		v      *svc
		lowest int
	}
	var cs []cand
	for _, n := range b.order {
		v := b.svcs[n]
		if v.family != "" {
			continue
		}
		_, lowest := ports(v.rep.d)
		if lowest == 0 && !v.routing {
			continue
		}
		cs = append(cs, cand{v, lowest})
	}
	if len(cs) == 0 {
		return
	}
	sort.SliceStable(cs, func(i, j int) bool {
		a, c := cs[i], cs[j]
		if a.v.hasBuild() != c.v.hasBuild() {
			return a.v.hasBuild()
		}
		if a.v.rep.running() != c.v.rep.running() {
			return a.v.rep.running()
		}
		if a.v.routing != c.v.routing {
			return a.v.routing
		}
		la, lc := a.lowest, c.lowest
		if la == 0 {
			la = 1 << 30
		}
		if lc == 0 {
			lc = 1 << 30
		}
		if la != lc {
			return la < lc
		}
		return a.v.name < c.v.name
	})
	b.web = cs[0].v
	b.app[b.web.name] = RoleWeb
	for _, c := range cs[1:] {
		b.p.WebAlternatives = append(b.p.WebAlternatives, c.v.name)
	}
	b.p.Web = b.service(b.web)
}

// service describes v for the plan, with its command.
func (b *builder) service(v *svc) *Service {
	c := v.rep
	ps, _ := ports(c.d)
	out := &Service{Service: v.name, Container: c.name, ContainerID: c.d.ID, Image: c.imageRef(), State: c.d.State.Status,
		RestartPolicy: c.restartPolicy(), Ports: ps, Replicas: len(v.ctrs)}
	argv, from := b.command(v)
	line := commandLine(argv)
	if masked, did := maskCommand(line); did {
		line = masked
		b.attend(Attention{Kind: "command_masked", Service: v.name,
			Message: "The command of " + v.name + " contains a password, which is hidden here; move it into a setting and edit the command."})
	}
	out.Command, out.CommandFrom = line, from
	return out
}

// command is the service's command: compose's command: after the image's
// entrypoint; else the image's Entrypoint and Cmd. When the compose file was
// not read, used ${...} in the command, or overrides the entrypoint, the
// container's own Entrypoint and Cmd (what compose resolved) are used.
func (b *builder) command(v *svc) ([]string, string) {
	c := v.rep
	cs := v.compose
	switch {
	case cs != nil && cs.Command != nil && !cs.HasEntrypoint && !containsStr(cs.Interpolated, "command"):
		var ep []string
		if c.image != nil {
			ep = c.image.Config.Entrypoint
		}
		return append(stripWrappers(ep), cs.Command...), "compose"
	case cs != nil && cs.Command == nil && !cs.HasEntrypoint && c.image != nil:
		return append(stripWrappers(c.image.Config.Entrypoint), c.image.Config.Cmd...), "image"
	}
	return append(stripWrappers(c.d.Config.Entrypoint), c.d.Config.Cmd...), "container"
}

// stripWrappers drops init and entrypoint wrappers that only exec the
// command (the official Node image's docker-entrypoint.sh, tini,
// dumb-init); they do not exist on Windows.
func stripWrappers(ep []string) []string {
	var out []string
	for i := 0; i < len(ep); i++ {
		base := ep[i]
		if j := strings.LastIndex(base, "/"); j >= 0 {
			base = base[j+1:]
		}
		switch base {
		case "docker-entrypoint.sh", "tini", "tini-static", "dumb-init":
			if i+1 < len(ep) && ep[i+1] == "--" {
				i++
			}
			continue
		}
		out = append(out, ep[i:]...)
		break
	}
	return out
}

// commandLine joins argv, unwrapping sh -c "...".
func commandLine(argv []string) string {
	if len(argv) == 3 && argv[1] == "-c" {
		switch argv[0] {
		case "sh", "/bin/sh", "bash", "/bin/bash", "/usr/bin/env sh":
			return argv[2]
		}
	}
	return joinCommand(argv)
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// findSource finds the web service's code: the GitHub repo its build folder
// was cloned from, else the build folder, else nothing (the review asks for
// a repo).
func (b *builder) findSource() {
	src := &b.p.Source
	missing := func(why string) {
		src.Kind, src.Reason = "", why
		b.p.Missing = append(b.p.Missing, MissingRepo)
	}
	cs := b.web.compose
	switch {
	case b.compose == nil:
		missing(b.composeWhy + " Choose the GitHub repo for this site.")
		return
	case cs == nil:
		missing("The service " + b.web.name + " is not in the compose files NextServer read. Choose the GitHub repo for this site.")
		return
	case !cs.HasBuild:
		missing("The service " + b.web.name + " runs the image " + b.web.rep.imageRef() + " and has no build folder, so its code was not found. Choose the GitHub repo for this site.")
		b.attend(Attention{Kind: "image_only", Service: b.web.name, Message: "The web service " + b.web.name + " runs a ready-made image (" + b.web.rep.imageRef() + "); NextServer needs its source code."})
		return
	case containsStr(cs.Interpolated, "build context"):
		missing("The build folder of " + b.web.name + " is written with ${...} (" + cs.ContextRaw + "), which NextServer does not resolve. Choose the GitHub repo for this site.")
		b.attend(Attention{Kind: "interpolation", Service: b.web.name, Message: "The build folder of " + b.web.name + " uses ${...}, which NextServer does not resolve."})
		return
	}
	if cs.Extends {
		b.attend(Attention{Kind: "extends", Service: b.web.name, Message: "The service " + b.web.name + " uses extends:, which NextServer does not follow; its build folder is taken as written."})
	}
	src.BuildFolder = cs.Context
	if cs.GitContext {
		repoURL, ref, sub := gitContextRef(cs.Context)
		src.BuildFolder = repoURL
		o, r, ok := parseGitHubURL(repoURL)
		if !ok {
			missing("The service " + b.web.name + " is built from a Git URL that is not on GitHub. Choose the GitHub repo for this site.")
			return
		}
		src.Kind, src.Repo, src.Branch, src.RootDir, src.From = "github", o+"/"+r, ref, sub, "git_url"
		if ref == "" {
			src.Reason = "The build URL names no branch; choose one."
			b.p.Missing = append(b.p.Missing, MissingBranch)
		}
		return
	}
	var dir string
	var lastErr error
	for _, cand := range HostCandidates(cs.Context, b.s.distros) {
		fi, err := b.s.fs.Stat(cand)
		if err == nil && fi.IsDir() {
			dir = cand
			break
		}
		if err == nil {
			err = errors.New("not a folder")
		}
		lastErr = err
	}
	if dir == "" {
		missing(unreadableReason("build folder", cs.Context, lastErr) + " Choose the GitHub repo for this site.")
		return
	}
	b.buildDir = dir
	gi, err := findGit(b.s.fs, dir)
	if err == nil && gi.GitHub != "" {
		rel, rerr := filepath.Rel(gi.Root, dir)
		if rerr != nil || rel == "." {
			rel = ""
		}
		src.Kind, src.Repo, src.Branch, src.Commit, src.From, src.Path = "github", gi.GitHub, gi.Branch, gi.Commit, "git_clone", gi.Root
		src.RootDir = filepath.ToSlash(rel)
		if gi.Detached {
			src.Reason = "The clone is on a detached HEAD (commit " + shortSHA(gi.Commit) + "); choose the branch to deploy."
			b.p.Missing = append(b.p.Missing, MissingBranch)
		}
		return
	}
	src.Kind, src.Path, src.From = "folder", dir, "build_folder"
	switch {
	case err == nil && gi.HasRemote:
		src.Reason = "The build folder is a Git clone whose remote is not on GitHub, so it is imported as a folder."
	case err == nil:
		src.Reason = "The build folder is a Git clone with no remote, so it is imported as a folder."
	}
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// sameBuild reports whether v runs the web service's code: the same image,
// or the same build folder (or Git build URL).
func (b *builder) sameBuild(v *svc) bool {
	if v.rep.d.Image != "" && v.rep.d.Image == b.web.rep.d.Image {
		return true
	}
	w, o := b.web.compose, v.compose
	if w == nil || o == nil || !w.HasBuild || !o.HasBuild {
		return false
	}
	if w.GitContext || o.GitContext {
		return w.GitContext && o.GitContext && w.Context == o.Context
	}
	return samePath(w.Context, o.Context)
}

// findAppServices sorts the other services built from the web service's
// code into background processes (long-running) and the release command (a
// service that has exited and does not restart, such as migrate).
func (b *builder) findAppServices() {
	var releases []*svc
	for _, n := range b.order {
		v := b.svcs[n]
		if v == b.web || v.family != "" || !b.sameBuild(v) {
			continue
		}
		if !v.rep.running() && v.rep.restartPolicy() == "no" && v.rep.d.State.Status == "exited" {
			releases = append(releases, v)
			continue
		}
		b.app[n] = RoleBackground
		b.p.Background = append(b.p.Background, *b.service(v))
	}
	if len(releases) > 0 {
		b.app[releases[0].name] = RoleRelease
		b.p.Release = b.service(releases[0])
		for _, v := range releases[1:] {
			b.attend(Attention{Kind: "extra_release", Service: v.name,
				Message: "The service " + v.name + " also looks like a one-time task; only " + releases[0].name + " becomes the release command."})
		}
	}
}

// otherServices lists the project's services import does not carry over.
func (b *builder) otherServices() {
	for _, n := range b.order {
		v := b.svcs[n]
		if _, ok := b.app[n]; ok {
			continue
		}
		if containsCtr(v.ctrs, b.dbCtr) || containsCtr(v.ctrs, b.redisCtr) {
			continue
		}
		img := v.rep.imageRef()
		switch {
		case v.family == famPostgres:
			b.attend(Attention{Kind: "unused_database", Service: n, Message: "The Postgres service " + n + " is not named in the web service's connection settings, so it is not copied."})
		case v.family == famRedis:
			b.attend(Attention{Kind: "not_carried_over", Service: n, Message: "The Redis service " + n + " is not named in the web service's settings, so built-in Redis is not turned on for it."})
		case v.family == famOtherDB:
			b.attend(Attention{Kind: "other_database", Service: n, Message: "The service " + n + " runs " + dbProduct(img) + ", which NextServer does not import."})
		case v.family == famInfra:
			b.attend(Attention{Kind: "not_carried_over", Service: n, Message: "The service " + n + " (" + img + ") is a proxy or tool that NextServer replaces or does not need; it is not carried over."})
		case !v.hasBuild():
			b.attend(Attention{Kind: "image_only", Service: n, Message: "The service " + n + " runs a ready-made image (" + img + "); it is not carried over."})
		default:
			b.attend(Attention{Kind: "not_carried_over", Service: n, Message: "The service " + n + " is built from another folder than the website; it is not carried over."})
		}
	}
	for _, n := range b.order {
		if role := b.app[n]; role == RoleWeb || role == RoleBackground || role == RoleRelease {
			cs := b.svcs[n].compose
			if cs == nil {
				continue
			}
			if role != RoleWeb && cs.Extends {
				b.attend(Attention{Kind: "extends", Service: n, Message: "The service " + n + " uses extends:, which NextServer does not follow."})
			}
			if len(cs.Secrets) > 0 {
				b.attend(Attention{Kind: "secrets", Service: n, Message: "The service " + n + " reads secrets (" + strings.Join(cs.Secrets, ", ") + "); secret files are not carried over."})
			}
		}
	}
}

func containsCtr(list []*ctr, c *ctr) bool {
	if c == nil {
		return false
	}
	for _, x := range list {
		if x == c {
			return true
		}
	}
	return false
}

// domains reads routing labels and VIRTUAL_HOST of the web container.
func (b *builder) domains() {
	w := b.web.rep
	b.p.Domains = domainsFrom(w.d.Config.Labels, w.env["VIRTUAL_HOST"])
	if b.p.Domains == nil {
		b.p.Domains = []Domain{}
	}
}

// stopList is what Switch over stops: every container of the web and
// background services, and the database and Redis containers unless a
// container outside the project uses them.
func (b *builder) stopList() {
	add := func(c *ctr, role string) {
		for _, s := range b.p.Stop {
			if s.ContainerID == c.d.ID {
				return
			}
		}
		b.p.Stop = append(b.p.Stop, StopContainer{Container: c.name, ContainerID: c.d.ID, Service: c.service, Role: role,
			State: c.d.State.Status, RestartPolicy: c.restartPolicy()})
	}
	for _, n := range b.order {
		role := b.app[n]
		if role == RoleWeb || role == RoleBackground {
			for _, c := range b.svcs[n].ctrs {
				add(c, role)
			}
		}
	}
	if b.dbCtr != nil && !b.p.Database.Shared {
		add(b.dbCtr, RoleDatabase)
	}
	if b.redisCtr != nil && !b.p.Redis.Shared {
		add(b.redisCtr, RoleRedis)
	}
}

// usedOutside reports whether c belongs to another project than the app, or
// a container outside the app's project names it in a setting.
func (b *builder) usedOutside(c *ctr) bool {
	if c.project != b.web.rep.project {
		return true
	}
	for _, x := range b.sn.all {
		if x.project == b.web.rep.project || x == c {
			continue
		}
		for _, k := range x.envNames {
			if r, ok := parseHostRef(x.env[k]); ok && b.sn.resolve(x, r.host) == c {
				return true
			}
		}
	}
	return false
}

// detect inspects the source the way the Add site form does.
func (b *builder) detect() {
	src := b.p.Source
	var top, root string
	switch {
	case src.Kind == "github" && src.Path != "":
		top, root = src.Path, src.RootDir
	case src.Kind == "folder":
		top = src.Path
	default:
		return
	}
	res, err := b.s.inspect(top, root)
	if err != nil {
		b.attend(Attention{Kind: "build_unreadable", Message: "NextServer couldn't inspect the build folder " + top + "."})
		return
	}
	b.ws = res.Workspace
	d := &Detection{Type: string(res.Type), RootDir: res.RootDir, PackageManager: res.PackageManager, NodeVersion: res.NodeVersion,
		InstallCommand: res.InstallCommand, BuildCommand: res.BuildCommand, StartCommand: res.StartCommand,
		OutputDir: res.OutputDir, Redis: res.Redis, Problems: []Problem{}}
	for _, pr := range res.Problems {
		d.Problems = append(d.Problems, Problem{Code: pr.Code, Blocking: pr.Blocking, Message: pr.Message})
	}
	switch {
	case d.NodeVersion != "":
		d.NodeVersionFrom = res.NodeVersionFrom
	case d.Type != "static":
		// The project pins nothing: the Node the Docker image was built
		// on is the version it is known to work with.
		if major, file := b.dockerfileNode(); major != "" {
			d.NodeVersion, d.NodeVersionFrom, d.Dockerfile = major, NodeFromDockerfile, file
		}
	}
	if d.NodeVersionFrom == "" && d.NodeVersion == "" {
		d.NodeVersionFrom = detect.NodeFromDefault
	}
	b.p.Detect = d
	b.dockerRecipe(d, res)
	b.collectRequirements(res)
}

// dockerfileNode reads the web service's Dockerfile (its dockerfile:
// setting, relative to the build folder, else Dockerfile there) and returns
// the Node major version of its node base image, with the file's path; ""
// when there is none.
func (b *builder) dockerfileNode() (major, file string) {
	cs := b.web.compose
	if cs == nil || !cs.HasBuild || cs.GitContext || b.buildDir == "" || hasInterp(cs.Dockerfile) {
		return "", ""
	}
	name := cs.Dockerfile
	if name == "" {
		name = "Dockerfile"
	}
	file = name
	if !filepath.IsAbs(name) {
		file = filepath.Join(b.buildDir, filepath.FromSlash(name))
	}
	data, err := b.s.fs.ReadFile(file)
	if err != nil {
		return "", ""
	}
	if major = DockerfileNodeMajor(string(data)); major == "" {
		return "", ""
	}
	return major, file
}

// volumeSizes fills in volume sizes and the default copy choice.
func (b *builder) volumeSizes(ctx context.Context) {
	if len(b.p.Volumes) == 0 {
		return
	}
	sizes := map[string]int64{}
	vs, err := b.s.dk.VolumeSizes(ctx)
	if err != nil {
		b.attend(Attention{Kind: "volume_sizes", Message: "Docker did not report volume sizes (" + docker.Explain(err) + "); choose which volumes to copy."})
	}
	for _, v := range vs {
		sizes[v.Name] = v.Size
	}
	for i := range b.p.Volumes {
		v := &b.p.Volumes[i]
		v.SizeBytes = -1
		if sz, ok := sizes[v.Name]; ok {
			v.SizeBytes = sz
		}
		v.Copy = v.SizeBytes >= 0 && v.SizeBytes < CopyDefaultLimit
	}
}

// finish sets the verdict, the container list and the fingerprint.
func (b *builder) finish() {
	p := b.p
	seen := map[string]bool{}
	add := func(id, role string) {
		c := b.sn.byID[id]
		if c == nil || seen[id] {
			return
		}
		seen[id] = true
		p.Containers = append(p.Containers, ContainerRef{ID: c.d.ID, Name: c.name, Service: c.service, Role: role, ImageID: c.d.Image})
	}
	add(p.Web.ContainerID, RoleWeb)
	for _, s := range p.Stop {
		add(s.ContainerID, s.Role)
	}
	if p.Release != nil {
		add(p.Release.ContainerID, RoleRelease)
	}
	if b.dbCtr != nil {
		add(b.dbCtr.d.ID, RoleDatabase)
	}
	if b.redisCtr != nil {
		add(b.redisCtr.d.ID, RoleRedis)
	}
	cs := make([]*ctr, 0, len(p.Containers))
	for _, r := range p.Containers {
		cs = append(cs, b.sn.byID[r.ID])
	}
	p.Fingerprint = fingerprint(cs)

	switch {
	case p.Database != nil && p.Database.Verdict == DBCannotImport:
		p.Verdict, p.Reason = VerdictCannotImport, p.Database.Reason
	case containsStr(p.Missing, MissingRepo):
		p.Verdict, p.Reason = VerdictNeedsRepo, p.Source.Reason
	default:
		p.Verdict = VerdictImportable
		switch {
		case containsStr(p.Missing, MissingBranch):
			p.Reason = p.Source.Reason
		case p.Source.Kind == "github":
			p.Reason = "Builds from " + p.Source.Repo + " on GitHub."
		default:
			p.Reason = "Builds from the folder " + p.Source.Path + "."
		}
	}
}
