package dockerimport

import (
	"net/url"
	"path"
	"sort"
	"strings"

	"nextserver/internal/detect"
	"nextserver/internal/proc"
)

// Names NextServer sets for a site itself; the container's values are
// dropped. HOSTNAME is the address Next.js standalone servers bind to.
var setByNextServer = map[string]bool{"PORT": true, "HOST": true, "HOSTNAME": true}

// Reverse-proxy settings (nginx-proxy and its companions): their hostnames
// become the site's domains; the settings themselves mean nothing to the
// app.
var proxySettings = map[string]bool{
	"VIRTUAL_HOST": true, "VIRTUAL_PORT": true, "VIRTUAL_PATH": true, "VIRTUAL_PROTO": true,
	"LETSENCRYPT_HOST": true, "LETSENCRYPT_EMAIL": true,
}

func isPostgresScheme(s string) bool { return s == "postgres" || s == "postgresql" }
func isRedisScheme(s string) bool    { return s == "redis" || s == "rediss" }

func isOtherDBScheme(s string) bool {
	switch s {
	case "mysql", "mariadb", "mongodb", "mongodb+srv", "sqlserver", "mssql", "cockroachdb":
		return true
	}
	return false
}

// dbSettingRank orders the settings a database is looked for in:
// DATABASE_URL, POSTGRES_URL, then *_DATABASE_URL, then any other setting
// whose value is a postgres:// URL, each group by name.
func dbSettingRank(name string) int {
	switch {
	case name == "DATABASE_URL":
		return 0
	case name == "POSTGRES_URL":
		return 1
	case strings.HasSuffix(name, "_DATABASE_URL"):
		return 2
	}
	return 3
}

// settings decides what happens to each of the web container's settings,
// and finds the database, Redis and volumes on the way.
func (b *builder) settings() {
	w := b.web.rep
	if w.imageErr != nil {
		b.attend(Attention{Kind: "image_unreadable", Service: b.web.name,
			Message: "Docker could not describe the image of " + b.web.name + ", so the settings it sets itself could not be told apart; all are kept."})
	}
	imgEnv := map[string]string{}
	if w.image != nil {
		for _, e := range w.image.Config.Env {
			k, v, _ := strings.Cut(e, "=")
			imgEnv[k] = v
		}
	}
	b.findDatabase()
	b.findRedis()
	vols := b.volumes()
	parts, unmatched := b.databaseParts()

	for _, name := range w.envNames {
		val := w.env[name]
		st := Setting{Name: name, Decision: DecisionKept}
		iv, inImage := imgEnv[name]
		part, isPart := parts[name]
		switch {
		case isPart && !setByNextServer[strings.ToUpper(name)] && !proc.IsReservedEnv(name) && detect.ValidEnvKey(name):
			st.Decision, st.Replace, st.Form, st.Reason = DecisionReplaced, part, FormValue, "database_part"
			st.Message = "Replaced with the " + partLabel(part) + " of the site's own database."
		case inImage && iv == val:
			st.Decision, st.Reason, st.Message = DecisionDropped, "image_default", "The image sets this itself."
		case setByNextServer[strings.ToUpper(name)]:
			st.Decision, st.Reason, st.Message = DecisionDropped, "set_by_nextserver", "NextServer sets "+name+" for the site."
		case proc.IsReservedEnv(name):
			st.Decision, st.Reason, st.Message = DecisionDropped, "reserved_name", "NextServer sets "+name+" itself on Windows."
		case !detect.ValidEnvKey(name):
			st.Decision, st.Reason, st.Message = DecisionDropped, "invalid_name", "Site settings can't have this name."
		case proxySettings[strings.ToUpper(name)]:
			st.Decision, st.Reason, st.Message = DecisionDropped, "proxy_setting", "A reverse-proxy setting; its hostnames become the site's domains."
		default:
			b.classify(&st, val, vols)
			if st.Decision == DecisionKept && inImage {
				st.Reason = "overrides_image"
			}
			if st.Decision == DecisionKept && unmatched[name] {
				st.Reason = "database_setting"
				st.Message = name + " looks like part of the database's settings, but NextServer can't tell which part; it keeps the Docker value. Check it after the import."
				b.attend(Attention{Kind: "database_setting", Service: b.web.name, Setting: name, Message: st.Message})
			}
		}
		if st.Decision == DecisionAttention {
			b.attend(Attention{Kind: st.Reason, Service: b.web.name, Setting: name, Message: st.Message})
		}
		b.p.Settings = append(b.p.Settings, st)
		if st.Replace == ReplaceRedis {
			b.p.Redis.Settings = append(b.p.Redis.Settings, name)
		}
	}
	b.workerSettings()
}

// classify decides a setting that is not dropped by name.
func (b *builder) classify(st *Setting, val string, vols []mountInfo) {
	w := b.web.rep
	trimmed := strings.TrimSpace(val)
	secretFile := strings.HasPrefix(trimmed, "/") &&
		(strings.HasSuffix(strings.ToUpper(st.Name), "_FILE") || strings.HasPrefix(trimmed, "/run/secrets/"))
	// A path inside a named volume is rewritten to the storage folder
	// (whatever the setting's name: a secrets file in a volume comes along
	// when the volume is copied). Only a file outside every copied-over
	// volume (Docker secrets in /run/secrets, a bind mount, the image's
	// own files) needs attention.
	if strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "/run/secrets/") {
		for i := range vols {
			m := &vols[i]
			sub, ok := underMount(trimmed, m.dest)
			if !ok {
				continue
			}
			if m.typ == "volume" {
				st.Decision, st.Replace, st.Form, st.Volume, st.SubPath = DecisionReplaced, ReplaceStoragePath, FormPath, m.name, sub
				st.Reason = "volume"
				st.Message = "Points into the volume " + m.name + "; rewritten to the site's storage folder if the volume is copied."
				if secretFile {
					st.Message = "Points at a file in the volume " + m.name + "; copy that volume so the file comes along (the setting is rewritten to the site's storage folder)."
				}
				for j := range b.p.Volumes {
					if b.p.Volumes[j].Name == m.name {
						b.p.Volumes[j].Settings = append(b.p.Volumes[j].Settings, st.Name)
					}
				}
			} else {
				st.Decision, st.Reason = DecisionAttention, "bind_mount"
				st.Message = st.Name + " points into the folder " + m.source + " mounted from this PC, which is not carried over."
			}
			return
		}
	}
	if secretFile {
		st.Decision, st.Reason = DecisionAttention, "secret_file"
		st.Message = st.Name + " points at a file inside the container (such as a secrets file) that is not in a volume NextServer copies, so it is not carried over."
		return
	}
	r, ok := parseHostRef(val)
	if !ok {
		return
	}
	c := b.sn.resolve(w, r.host)
	if c == nil && b.pointsAtDB(st.Name, r) {
		// The database named by address (SPEC section 20).
		c = b.dbCtr
	}
	switch {
	case c == nil:
		if r.form != FormHost && looksLikeContainerHost(r.host) {
			st.Decision, st.Reason = DecisionAttention, "unknown_host"
			st.Message = st.Name + " names the host " + r.host + ", which no container on the app's networks answers to."
		}
	case c == b.dbCtr:
		if r.form == FormURL && !isPostgresScheme(r.scheme) {
			st.Decision, st.Reason = DecisionAttention, "container_host"
			st.Message = st.Name + " points at the database container " + c.name + " in a form NextServer can't rewrite."
			return
		}
		if r.form == FormURL && b.p.Database != nil && dbNameOf(r) != b.p.Database.Name {
			st.Decision, st.Reason = DecisionAttention, "second_database"
			st.Message = st.Name + " names the database " + dbNameOf(r) + "; only " + b.p.Database.Name + " is copied."
			return
		}
		st.Decision, st.Replace, st.Form, st.Reason = DecisionReplaced, ReplaceDatabase, r.form, "database"
		st.Message = "Replaced with the site's own database."
	case c == b.redisCtr:
		st.Decision, st.Replace, st.Form, st.Reason = DecisionReplaced, ReplaceRedis, r.form, "redis"
		st.Message = "Replaced with the site's built-in Redis."
	case r.form == FormURL && (isPostgresScheme(r.scheme) || isOtherDBScheme(r.scheme)),
		imageFamily(c.imageRef()) == famPostgres || imageFamily(c.imageRef()) == famOtherDB:
		st.Decision, st.Reason = DecisionAttention, "other_database"
		st.Message = st.Name + " points at the database container " + c.name + ", which is not copied."
	case r.form == FormHost && (c == w || b.app[c.service] != "" && c.project == w.project):
		// A bare word such as APP_ROLE=worker that happens to be one of the
		// app's own service names: not an address.
	case c == w:
		st.Decision, st.Reason = DecisionAttention, "container_host"
		st.Message = st.Name + " points at the app's own container name (" + r.host + "); the imported site has another address."
	default:
		st.Decision, st.Reason = DecisionAttention, "container_host"
		st.Message = st.Name + " points at the container " + c.name + ", which is not carried over."
	}
}

// dbNameOf is the database a postgres URL names.
func dbNameOf(r hostRef) string {
	n := r.path
	if u, err := url.PathUnescape(n); err == nil {
		n = u
	}
	if n == "" {
		n = r.user
	}
	if n == "" {
		n = "postgres"
	}
	return n
}

// underMount reports whether p is mount point dest or below it, with the
// part below in slash form.
func underMount(p, dest string) (string, bool) {
	p, dest = path.Clean(p), path.Clean(dest)
	if dest == "/" {
		return "", false
	}
	if p == dest {
		return "", true
	}
	if strings.HasPrefix(p, dest+"/") {
		return strings.TrimPrefix(p, dest+"/"), true
	}
	return "", false
}

// findDatabase picks the Postgres database the web service uses: the first
// setting (DATABASE_URL, POSTGRES_URL, *_DATABASE_URL, then any postgres://
// value) whose postgres URL names a container on the app's networks.
func (b *builder) findDatabase() {
	w := b.web.rep
	names := append([]string(nil), w.envNames...)
	sort.SliceStable(names, func(i, j int) bool {
		ri, rj := dbSettingRank(names[i]), dbSettingRank(names[j])
		if ri != rj {
			return ri < rj
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		r, ok := parseHostRef(w.env[n])
		if !ok || r.form != FormURL || !isPostgresScheme(r.scheme) {
			continue
		}
		c := b.sn.resolve(w, r.host)
		host, published := r.host, 0
		if c == nil {
			// Named by address: a container publishing the port here.
			if !addressCandidate(n, r) {
				continue
			}
			if c = b.byAddress(n, r); c == nil || imageFamily(c.imageRef()) != famPostgres {
				b.noteAddress(n, r, c)
				continue
			}
			published = b.settingPort(n, r)
			host = addressHostPort(r.host, published)
		}
		if c == w {
			continue
		}
		b.dbCtr = c
		user := c.env["POSTGRES_USER"]
		if user == "" {
			user = "postgres"
		}
		b.p.Database = &Database{Container: c.name, ContainerID: c.d.ID, Project: c.project, Service: c.service, Image: c.imageRef(),
			Setting: n, Host: host, PublishedPort: published, Name: dbNameOf(r), User: user, SettingUser: r.user, SizeBytes: -1,
			Extensions: []string{}, MissingInBuild: []string{}, Verdict: DBNotChecked}
		b.p.Database.Shared = b.usedOutside(c)
		b.unmatched = nil
		return
	}
	b.findDatabaseByHost(names)
	if b.p.Database == nil && b.unmatched != nil {
		if b.unmatched.Form != FormURL {
			b.unmatched.Parts = b.addressParts(b.unmatched.Setting)
		}
		b.p.DatabaseAddress = b.unmatched
	}
}

// findDatabaseByHost finds the database through a host or host:port
// setting naming a Postgres container (DB_HOST=db, PGHOST=db:5432) when no
// setting holds a postgres URL. PGHOST comes first, then names that say
// database (DB, DATABASE, POSTGRES, PG), then the rest.
func (b *builder) findDatabaseByHost(names []string) {
	w := b.web.rep
	rank := func(n string) int {
		u := strings.ToUpper(n)
		switch {
		case u == "PGHOST":
			return 0
		case strings.Contains(u, "DB") || strings.Contains(u, "DATABASE") || strings.Contains(u, "POSTGRES") || strings.HasPrefix(u, "PG"):
			return 1
		}
		return 2
	}
	names = append([]string(nil), names...)
	sort.SliceStable(names, func(i, j int) bool {
		if ri, rj := rank(names[i]), rank(names[j]); ri != rj {
			return ri < rj
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		r, ok := parseHostRef(w.env[n])
		if !ok || r.form == FormURL {
			continue
		}
		c := b.sn.resolve(w, r.host)
		host, published := r.host, 0
		if c == nil && addressCandidate(n, r) {
			// Named by address: a container publishing the port here.
			c = b.byAddress(n, r)
			if c == nil || imageFamily(c.imageRef()) != famPostgres {
				b.noteAddress(n, r, c)
				continue
			}
			published = b.settingPort(n, r)
			host = addressHostPort(r.host, published)
		}
		if c == nil || c == w || imageFamily(c.imageRef()) != famPostgres {
			continue
		}
		b.dbCtr = c
		user := c.env["POSTGRES_USER"]
		if user == "" {
			user = "postgres"
		}
		fam := hostFamily(n)
		name := firstFold(w, append(fam.names, "POSTGRES_DB"))
		if name == "" {
			name = strings.TrimSpace(c.env["POSTGRES_DB"])
		}
		if name == "" {
			name = user
		}
		b.p.Database = &Database{Container: c.name, ContainerID: c.d.ID, Project: c.project, Service: c.service, Image: c.imageRef(),
			Setting: n, Host: host, PublishedPort: published, Name: name, User: user, SettingUser: firstFold(w, append(fam.users, "POSTGRES_USER")), SizeBytes: -1,
			Extensions: []string{}, MissingInBuild: []string{}, Verdict: DBNotChecked}
		b.p.Database.Shared = b.usedOutside(c)
		b.unmatched = nil
		return
	}
}

// partFamily names the settings that hold the other parts of a database
// connection given by a host setting (upper case).
type partFamily struct {
	prefix                         string // "" for PGHOST (exact names)
	users, passwords, names, ports []string
}

// hostFamily returns the companions of a host setting: PGHOST's PG*
// variables, else for <PREFIX>_HOST or <PREFIX>HOST the same prefix with
// USER/USERNAME, PASSWORD/PASS, NAME/DB/DATABASE and PORT. Settings are
// matched to these names without regard to case.
func hostFamily(host string) partFamily {
	u := strings.ToUpper(host)
	if u == "PGHOST" {
		return partFamily{users: []string{"PGUSER"}, passwords: []string{"PGPASSWORD"}, names: []string{"PGDATABASE"}, ports: []string{"PGPORT"}}
	}
	p := strings.TrimSuffix(u, "HOST")
	if p == u || p == "" || p == "_" {
		return partFamily{}
	}
	with := func(sfx ...string) []string {
		out := make([]string, len(sfx))
		for i, s := range sfx {
			out[i] = p + s
		}
		return out
	}
	return partFamily{prefix: p, users: with("USER", "USERNAME"), passwords: with("PASSWORD", "PASS"),
		names: with("NAME", "DB", "DATABASE"), ports: with("PORT")}
}

// firstFold is the web container's first non-empty value among names (any
// case), trimmed; "" when it has none.
func firstFold(c *ctr, names []string) string {
	for _, want := range names {
		for _, n := range c.envNames {
			if strings.EqualFold(n, want) {
				if v := strings.TrimSpace(c.env[n]); v != "" {
					return v
				}
			}
		}
	}
	return ""
}

// databaseParts finds the settings that hold the user, password, database
// name or port of the planned database apart from its host: the
// companions of every host or host:port setting naming the database
// container (hostFamily), POSTGRES_USER, POSTGRES_PASSWORD, POSTGRES_DB and
// POSTGRES_PORT when the app sets them, and any password-like setting whose
// value is the database container's POSTGRES_PASSWORD. unmatched are other
// settings of a host setting's family that look like credentials or a port
// but match no known name: they are kept and need attention.
func (b *builder) databaseParts() (parts map[string]string, unmatched map[string]bool) {
	parts, unmatched = map[string]string{}, map[string]bool{}
	if b.dbCtr == nil || b.p.Database == nil {
		return parts, unmatched
	}
	w := b.web.rep
	byUpper := map[string]string{}
	for _, n := range w.envNames {
		byUpper[strings.ToUpper(n)] = n
	}
	add := func(kind string, names ...string) {
		for _, u := range names {
			if n, ok := byUpper[u]; ok {
				if _, done := parts[n]; !done {
					parts[n] = kind
				}
			}
		}
	}
	isHost := map[string]bool{}
	var prefixes []string
	for _, n := range w.envNames {
		r, ok := parseHostRef(w.env[n])
		if !ok || r.form == FormURL || !b.pointsAtDB(n, r) {
			continue
		}
		isHost[n] = true
		f := hostFamily(n)
		add(ReplaceDatabaseUser, f.users...)
		add(ReplaceDatabasePassword, f.passwords...)
		add(ReplaceDatabaseName, f.names...)
		add(ReplaceDatabasePort, f.ports...)
		if f.prefix != "" {
			prefixes = append(prefixes, f.prefix)
		}
	}
	add(ReplaceDatabaseUser, "POSTGRES_USER")
	add(ReplaceDatabasePassword, "POSTGRES_PASSWORD")
	add(ReplaceDatabaseName, "POSTGRES_DB")
	add(ReplaceDatabasePort, "POSTGRES_PORT")
	if pw := b.dbCtr.env["POSTGRES_PASSWORD"]; pw != "" {
		for _, n := range w.envNames {
			u := strings.ToUpper(n)
			if (strings.Contains(u, "PASS") || strings.Contains(u, "PWD")) && w.env[n] == pw {
				add(ReplaceDatabasePassword, u)
			}
		}
	}
	for _, n := range w.envNames {
		if _, done := parts[n]; done || isHost[n] {
			continue
		}
		if r, ok := parseHostRef(w.env[n]); ok && r.form == FormURL {
			continue
		}
		u := strings.ToUpper(n)
		for _, p := range prefixes {
			if !strings.HasPrefix(u, p) {
				continue
			}
			rest := strings.TrimPrefix(u, p)
			for _, k := range []string{"USER", "PASS", "PWD", "LOGIN", "NAME", "DATABASE", "PORT"} {
				if strings.Contains(rest, k) {
					unmatched[n] = true
				}
			}
		}
	}
	return parts, unmatched
}

// partLabel names a database part for a message.
func partLabel(kind string) string {
	switch kind {
	case ReplaceDatabaseUser:
		return "user"
	case ReplaceDatabasePassword:
		return "password"
	case ReplaceDatabaseName:
		return "database name"
	case ReplaceDatabasePort:
		return "port"
	}
	return "value"
}

// findRedis picks the Redis container the web service uses: a redis://
// value naming a container, else a host or host:port naming a Redis image.
func (b *builder) findRedis() {
	w := b.web.rep
	names := append([]string(nil), w.envNames...)
	sort.SliceStable(names, func(i, j int) bool {
		if (names[i] == "REDIS_URL") != (names[j] == "REDIS_URL") {
			return names[i] == "REDIS_URL"
		}
		return names[i] < names[j]
	})
	var found *ctr
	for pass := 0; pass < 2 && found == nil; pass++ {
		for _, n := range names {
			r, ok := parseHostRef(w.env[n])
			if !ok {
				continue
			}
			if pass == 0 && !(r.form == FormURL && isRedisScheme(r.scheme)) {
				continue
			}
			if pass == 1 && r.form == FormURL {
				continue
			}
			c := b.sn.resolve(w, r.host)
			if c == nil || c == w || c == b.dbCtr {
				continue
			}
			if pass == 1 && imageFamily(c.imageRef()) != famRedis {
				continue
			}
			found = c
			break
		}
	}
	if found == nil {
		return
	}
	b.redisCtr = found
	b.p.Redis = &Redis{Container: found.name, ContainerID: found.d.ID, Project: found.project, Service: found.service,
		Settings: []string{}, Shared: b.usedOutside(found)}
}

// mountInfo is one mount of the web or a background container.
type mountInfo struct {
	typ, name, source, dest string
	container               *ctr
}

// volumes lists the named volumes mounted into the web and background
// services and the release command's service (into Plan.Volumes) and
// reports bind mounts. It returns the mounts settings are matched
// against: the web container's, then the volumes only the other services
// mount (a secrets volume the migrate service writes and the web service
// does not mount).
func (b *builder) volumes() []mountInfo {
	var webMounts, otherMounts []mountInfo
	webDest := map[string]bool{}
	seen := map[string]bool{}
	for _, n := range b.order {
		role := b.app[n]
		if role != RoleWeb && role != RoleBackground && role != RoleRelease {
			continue
		}
		c := b.svcs[n].rep
		for _, m := range c.d.Mounts {
			mi := mountInfo{typ: m.Type, name: m.Name, source: m.Source, dest: m.Destination, container: c}
			if role == RoleWeb && (m.Type == "volume" || m.Type == "bind") {
				webMounts = append(webMounts, mi)
				webDest[path.Clean(m.Destination)] = true
			} else if m.Type == "volume" {
				otherMounts = append(otherMounts, mi)
			}
			switch m.Type {
			case "volume":
				if m.Name == "" || seen["v:"+m.Name] {
					continue
				}
				seen["v:"+m.Name] = true
				b.p.Volumes = append(b.p.Volumes, Volume{Name: m.Name, ContainerID: c.d.ID, Service: n, Destination: m.Destination,
					SizeBytes: -1, Settings: []string{}})
			case "bind":
				if seen["b:"+n+m.Destination] {
					continue
				}
				seen["b:"+n+m.Destination] = true
				b.attend(Attention{Kind: "bind_mount", Service: n,
					Message: "The folder " + m.Source + " on this PC is mounted into " + n + " at " + m.Destination + "; it is not carried over."})
			}
		}
	}
	// The longest mount point first, so a setting matches the innermost.
	sort.SliceStable(webMounts, func(i, j int) bool { return len(webMounts[i].dest) > len(webMounts[j].dest) })
	sort.SliceStable(otherMounts, func(i, j int) bool { return len(otherMounts[i].dest) > len(otherMounts[j].dest) })
	for _, m := range otherMounts {
		if !webDest[path.Clean(m.dest)] {
			webMounts = append(webMounts, m)
		}
	}
	return webMounts
}

// workerSettings notes settings that background services or the release
// command set but the web service does not: a site has one set of settings,
// taken from the web service.
func (b *builder) workerSettings() {
	web := b.web.rep.env
	for _, n := range b.order {
		role := b.app[n]
		if role != RoleBackground && role != RoleRelease {
			continue
		}
		c := b.svcs[n].rep
		var img map[string]string
		if c.image != nil {
			img = map[string]string{}
			for _, e := range c.image.Config.Env {
				k, v, _ := strings.Cut(e, "=")
				img[k] = v
			}
		}
		var extra []string
		for _, k := range c.envNames {
			if _, ok := web[k]; ok {
				continue
			}
			if iv, ok := img[k]; ok && iv == c.env[k] {
				continue
			}
			if setByNextServer[strings.ToUpper(k)] || proc.IsReservedEnv(k) {
				continue
			}
			extra = append(extra, k)
		}
		if len(extra) > 0 {
			b.attend(Attention{Kind: "worker_settings", Service: n,
				Message: "The service " + n + " sets " + strings.Join(extra, ", ") + ", which the web service does not; the site's settings come from the web service."})
		}
	}
}
