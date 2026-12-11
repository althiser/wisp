package dockerimport

import (
	"net"
	"sort"
	"strconv"
	"strings"
)

// Databases reached by address (SPEC section 20). An app may name its
// database by an IP address or host name rather than a container name:
// DATABASE_URL=postgres://u:p@100.10.0.248:5432/app, where 100.10.0.248 is
// this PC and a Postgres container (often of another compose project)
// publishes 5432 on it. Such a setting is matched against the containers'
// published ports: the host port must equal the setting's port, and the
// address must be one of this PC's own addresses, localhost (or any
// loopback address), host.docker.internal, or the address the port is
// bound to.

// DefaultPostgresPort is the port a postgres setting means when it names
// none.
const DefaultPostgresPort = 5432

// LocalAddrs lists this PC's own addresses on every network interface.
// It is the default [Options.LocalAddrs].
func LocalAddrs() ([]net.IP, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []net.IP
	for _, i := range ifs {
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			switch v := a.(type) {
			case *net.IPNet:
				out = append(out, v.IP)
			case *net.IPAddr:
				out = append(out, v.IP)
			}
		}
	}
	return out, nil
}

// thisPC reports whether host names this PC from the app's point of view
// (bound is not considered here; see publishedAt).
func (b *builder) thisPC(host string) bool {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if i := strings.IndexByte(h, '%'); i >= 0 {
		h = h[:i]
	}
	switch {
	case h == "":
		return false
	case h == "localhost" || strings.HasSuffix(h, ".localhost"),
		h == "host.docker.internal", h == "gateway.docker.internal":
		return true
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	if ip.IsUnspecified() {
		return false
	}
	for _, a := range b.localAddrs() {
		if a.Equal(ip) {
			return true
		}
	}
	return false
}

// localAddrs are this PC's addresses, read once per plan.
func (b *builder) localAddrs() []net.IP {
	if !b.addrsRead {
		b.addrsRead = true
		if f := b.s.localAddrs; f != nil {
			b.addrs, _ = f()
		}
	}
	return b.addrs
}

// publishedAt returns the containers that publish TCP port on host, when
// host is this PC or the address the port is bound to: running containers
// first, then Postgres images. The app's own container and one-off runs
// are left out.
func (b *builder) publishedAt(host string, port int) []*ctr {
	if port <= 0 || host == "" {
		return nil
	}
	here := b.thisPC(host)
	hostIP := net.ParseIP(strings.Trim(host, "[]"))
	want := strconv.Itoa(port)
	var found []*ctr
	for _, c := range b.sn.all {
		if c.oneoff || (b.web != nil && c == b.web.rep) {
			continue
		}
		binds := c.d.NetworkSettings.Ports
		if len(binds) == 0 {
			binds = c.d.HostConfig.PortBindings
		}
		match := false
		for p, list := range binds {
			if _, proto, _ := strings.Cut(p, "/"); proto != "" && proto != "tcp" {
				continue
			}
			for _, bd := range list {
				if bd.HostPort != want {
					continue
				}
				if here {
					match = true
					break
				}
				if bip := net.ParseIP(bd.HostIP); bip != nil && hostIP != nil && !bip.IsUnspecified() && bip.Equal(hostIP) {
					match = true
					break
				}
			}
			if match {
				break
			}
		}
		if match {
			found = append(found, c)
		}
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].running() != found[j].running() {
			return found[i].running()
		}
		return imageFamily(found[i].imageRef()) == famPostgres && imageFamily(found[j].imageRef()) != famPostgres
	})
	return found
}

// dbHostName reports whether a host or host:port setting's name says it
// is a database's (PGHOST, DB_HOST, DATABASE_HOST, POSTGRES_HOST, ...).
func dbHostName(n string) bool {
	u := strings.ToUpper(n)
	return u == "PGHOST" || strings.Contains(u, "DB") || strings.Contains(u, "DATABASE") ||
		strings.Contains(u, "POSTGRES") || strings.HasPrefix(u, "PG")
}

// settingPort is the port a postgres setting means: the one in its value,
// else (a bare host setting) the port setting of its family, else 5432.
func (b *builder) settingPort(name string, r hostRef) int {
	if r.port > 0 {
		return r.port
	}
	if r.form == FormHost {
		fam := hostFamily(name)
		if v := firstFold(b.web.rep, append(fam.ports, "POSTGRES_PORT")); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				return n
			}
		}
	}
	return DefaultPostgresPort
}

// addressCandidate reports whether setting name's value r may name a
// Postgres server by address: a postgres URL, or a host or host:port
// setting with a database's name, whose host is not a container name.
func addressCandidate(name string, r hostRef) bool {
	if looksLikeContainerHost(r.host) {
		return false
	}
	if r.form == FormURL {
		return isPostgresScheme(r.scheme)
	}
	return dbHostName(name)
}

// byAddress is the container that setting name's value r reaches through
// a published port (nil when none), for a setting that may name a
// Postgres server by address.
func (b *builder) byAddress(name string, r hostRef) *ctr {
	if !addressCandidate(name, r) {
		return nil
	}
	if found := b.publishedAt(r.host, b.settingPort(name, r)); len(found) > 0 {
		return found[0]
	}
	return nil
}

// pointsAtDB reports whether setting name's value r reaches the planned
// database container, by name on the app's networks or by address.
func (b *builder) pointsAtDB(name string, r hostRef) bool {
	if b.dbCtr == nil {
		return false
	}
	if c := b.sn.resolve(b.web.rep, r.host); c != nil {
		return c == b.dbCtr
	}
	return b.p.Database != nil && b.p.Database.PublishedPort != 0 && b.byAddress(name, r) == b.dbCtr
}

// addressHostPort writes host and port for a sentence.
func addressHostPort(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// noteAddress records the first postgres setting that names a server by
// address and matches no Postgres container, for the review
// (Plan.DatabaseAddress). other is a container that publishes that port
// but is not PostgreSQL, or nil.
func (b *builder) noteAddress(name string, r hostRef, other *ctr) {
	if b.unmatched != nil {
		return
	}
	port := b.settingPort(name, r)
	a := &DatabaseAddress{Setting: name, Address: addressHostPort(r.host, port), Form: r.form}
	if other != nil {
		a.Container = other.name
		a.Message = name + " points at " + a.Address + ", which the container " + other.name +
			" publishes. It isn't PostgreSQL, so NextServer can't copy that database."
	} else {
		a.Message = name + " points at " + a.Address + ", which isn't a container on this PC. NextServer can't copy that database."
	}
	b.unmatched = a
}

// addressParts are the settings that hold the other parts (user,
// password, database name, port) of a connection given by the host
// setting name, by setting name (as the app spells it) to the
// database_* replacement kind.
func (b *builder) addressParts(name string) map[string]string {
	out := map[string]string{}
	f := hostFamily(name)
	if len(f.users) == 0 {
		return out
	}
	w := b.web.rep
	add := func(kind string, names []string) {
		for _, want := range names {
			for _, n := range w.envNames {
				if strings.EqualFold(n, want) {
					if _, done := out[n]; !done {
						out[n] = kind
					}
				}
			}
		}
	}
	add(ReplaceDatabaseUser, f.users)
	add(ReplaceDatabasePassword, f.passwords)
	add(ReplaceDatabaseName, f.names)
	add(ReplaceDatabasePort, f.ports)
	return out
}
