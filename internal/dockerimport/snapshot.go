package dockerimport

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"nextserver/internal/docker"
)

// ctr is one inspected container.
type ctr struct {
	d        docker.ContainerDetails
	name     string // without Docker's leading "/"
	project  string
	service  string
	oneoff   bool
	number   int
	env      map[string]string // last entry wins, as in a process environment
	envNames []string          // in order, each once
	image    *docker.Image     // nil when the image could not be inspected
	imageErr error
}

func (c *ctr) running() bool { return c.d.State.Running }

func (c *ctr) restartPolicy() string {
	if p := c.d.HostConfig.RestartPolicy.Name; p != "" {
		return p
	}
	return "no"
}

func (c *ctr) imageRef() string {
	if c.d.Config.Image != "" {
		return c.d.Config.Image
	}
	return c.d.Image
}

// snapshot is every container on the engine, inspected once.
type snapshot struct {
	list []docker.Container
	all  []*ctr
	byID map[string]*ctr
}

// load lists and inspects every container (running and stopped) and their
// images. A container removed between the list and its inspect is skipped.
func load(ctx context.Context, dk Docker) (*snapshot, error) {
	list, err := dk.ListContainers(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("list Docker containers: %w", err)
	}
	sn := &snapshot{byID: map[string]*ctr{}}
	images := map[string]*docker.Image{}
	imageErrs := map[string]error{}
	for _, lc := range list {
		d, err := dk.InspectContainer(ctx, lc.ID)
		if err != nil {
			if docker.KindOf(err) == docker.KindNotFound {
				continue
			}
			return nil, fmt.Errorf("inspect Docker container %s: %w", strings.TrimPrefix(firstName(lc.Names), "/"), err)
		}
		sn.list = append(sn.list, lc)
		c := newCtr(d)
		if img, ok := images[d.Image]; ok {
			c.image = img
		} else if e, ok := imageErrs[d.Image]; ok {
			c.imageErr = e
		} else if d.Image != "" {
			img, err := dk.InspectImage(ctx, d.Image)
			if err != nil {
				imageErrs[d.Image], c.imageErr = err, err
			} else {
				images[d.Image], c.image = &img, &img
			}
		}
		sn.all = append(sn.all, c)
		sn.byID[c.d.ID] = c
	}
	sort.Slice(sn.all, func(i, j int) bool { return sn.all[i].name < sn.all[j].name })
	return sn, nil
}

func newCtr(d docker.ContainerDetails) *ctr {
	l := d.Config.Labels
	c := &ctr{d: d, name: strings.TrimPrefix(d.Name, "/"), env: map[string]string{},
		project: l[LabelProject], service: l[LabelService], oneoff: strings.EqualFold(l[LabelOneoff], "true")}
	c.number, _ = strconv.Atoi(l[LabelNumber])
	for _, e := range d.Config.Env {
		k, v, _ := strings.Cut(e, "=")
		if _, seen := c.env[k]; !seen {
			c.envNames = append(c.envNames, k)
		}
		c.env[k] = v
	}
	return c
}

func firstName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// resolve finds the container that host names from the point of view of
// from: a container on one of from's networks whose name, network aliases
// or DNS names (which include the compose service name) match, in any
// project. If from has no networks, only the container names and its own
// project's service names are tried. A running container wins over a
// stopped one.
func (sn *snapshot) resolve(from *ctr, host string) *ctr {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return nil
	}
	var found []*ctr
	nets := from.d.NetworkSettings.Networks
	for _, c := range sn.all {
		if c.oneoff && c != from {
			continue
		}
		match := false
		for n := range nets {
			ep, ok := c.d.NetworkSettings.Networks[n]
			if !ok {
				continue
			}
			if strings.EqualFold(c.name, host) || containsFold(ep.Aliases, host) || containsFold(ep.DNSNames, host) ||
				(c.project != "" && c.project == from.project && strings.EqualFold(c.service, host)) {
				match = true
				break
			}
		}
		if !match && len(nets) == 0 {
			match = strings.EqualFold(c.name, host) || (c.project != "" && c.project == from.project && strings.EqualFold(c.service, host))
		}
		if match {
			found = append(found, c)
		}
	}
	if len(found) == 0 {
		return nil
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].running() && !found[j].running() })
	return found[0]
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

// hostRef is a host name found in a setting's value.
type hostRef struct {
	scheme string // lower case; "" for host and host:port forms
	host   string
	form   string // FormURL, FormHostPort, FormHost
	user   string // URL user name (never the password)
	path   string // URL path without the leading "/"
	port   int    // the port written in the value; 0 when none
}

var (
	reScheme   = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]*)://`)
	reHostPort = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_.-]*):(\d{1,5})$`)
	reBareHost = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]*$`)
	// An address with a port: 100.10.0.248:5432 or [::1]:5432.
	reAddrPort = regexp.MustCompile(`^(\d{1,3}(?:\.\d{1,3}){3}|\[[0-9A-Fa-f:.]+\]):(\d{1,5})$`)
	reIPv4     = regexp.MustCompile(`^\d{1,3}(?:\.\d{1,3}){3}$`)
)

// parseHostRef reads a URL (scheme://[user[:password]@]host[:port][/path]),
// a host:port, or a bare host name from a value. The password is never
// kept. A URL is parsed by hand rather than with net/url, which refuses the
// unescaped characters people put in database passwords.
func parseHostRef(v string) (hostRef, bool) {
	v = strings.TrimSpace(v)
	if m := reScheme.FindStringSubmatch(v); m != nil {
		r := hostRef{scheme: strings.ToLower(m[1]), form: FormURL}
		rest := v[len(m[0]):]
		end := strings.IndexAny(rest, "?#")
		if end < 0 {
			end = len(rest)
		}
		authAndPath := rest[:end]
		if at := strings.LastIndex(authAndPath, "@"); at >= 0 {
			u, _, _ := strings.Cut(authAndPath[:at], ":")
			r.user = u
			authAndPath = authAndPath[at+1:]
		}
		auth, p, _ := strings.Cut(authAndPath, "/")
		auth, _, _ = strings.Cut(auth, ",") // multi-host URLs: the first host
		if strings.HasPrefix(auth, "[") {
			i := strings.Index(auth, "]")
			if i > 0 {
				r.host = auth[1:i]
			}
			if rest, ok := strings.CutPrefix(auth[i+1:], ":"); ok && i > 0 {
				r.port, _ = strconv.Atoi(rest)
			}
		} else {
			h, pt, _ := strings.Cut(auth, ":")
			r.host = h
			r.port, _ = strconv.Atoi(pt)
		}
		r.path = p
		if r.host == "" {
			return hostRef{}, false
		}
		return r, true
	}
	if m := reHostPort.FindStringSubmatch(v); m != nil {
		port, _ := strconv.Atoi(m[2])
		return hostRef{host: m[1], form: FormHostPort, port: port}, true
	}
	// An IP address in place of a name (SPEC section 20): only a real
	// address, so "12:30" or a version number is not a host.
	if m := reAddrPort.FindStringSubmatch(v); m != nil {
		h := strings.Trim(m[1], "[]")
		if net.ParseIP(h) != nil {
			port, _ := strconv.Atoi(m[2])
			return hostRef{host: h, form: FormHostPort, port: port}, true
		}
	}
	if reBareHost.MatchString(v) {
		return hostRef{host: v, form: FormHost}, true
	}
	if reIPv4.MatchString(v) && net.ParseIP(v) != nil {
		return hostRef{host: v, form: FormHost}, true
	}
	return hostRef{}, false
}

// looksLikeContainerHost: a single-label name that is not localhost or an
// address, as compose service names are.
func looksLikeContainerHost(h string) bool {
	l := strings.ToLower(h)
	if l == "" || strings.Contains(l, ".") || l == "localhost" || net.ParseIP(l) != nil {
		return false
	}
	return true
}

// imageName is the last path segment of an image reference, lower case,
// without tag or digest: docker.io/library/postgres:16 -> postgres.
func imageName(ref string) string {
	r := strings.ToLower(ref)
	r, _, _ = strings.Cut(r, "@")
	if i := strings.LastIndex(r, "/"); i >= 0 {
		r = r[i+1:]
	}
	r, _, _ = strings.Cut(r, ":")
	return r
}

// Image families.
const (
	famPostgres = "postgres"
	famRedis    = "redis"
	famOtherDB  = "other_db"
	famInfra    = "infra"
)

// imageFamily classifies an image reference: Postgres, Redis, another
// database, or reverse-proxy and other infrastructure images that are never
// the site. "" for anything else.
func imageFamily(ref string) string {
	full := strings.ToLower(ref)
	n := imageName(ref)
	switch {
	case strings.Contains(n, "postgres") || strings.Contains(n, "postgis") || strings.Contains(n, "timescale") ||
		strings.Contains(n, "pgvector") || strings.Contains(full, "supabase/postgres"):
		return famPostgres
	case strings.HasPrefix(n, "redis") || n == "valkey" || n == "keydb" || strings.HasPrefix(n, "valkey-"):
		return famRedis
	case n == "mysql" || n == "mariadb" || strings.HasPrefix(n, "mongo") || strings.Contains(n, "mssql") ||
		strings.Contains(full, "mssql/server") || strings.HasPrefix(n, "cockroach") || n == "couchdb" ||
		n == "cassandra" || strings.HasPrefix(n, "clickhouse") || n == "elasticsearch" || n == "memcached" ||
		n == "rabbitmq" || n == "influxdb":
		return famOtherDB
	case n == "traefik" || strings.Contains(n, "caddy") || strings.Contains(n, "nginx-proxy") ||
		strings.Contains(full, "jwilder/") || n == "haproxy" || n == "cloudflared" || n == "acme-companion" ||
		n == "watchtower" || n == "portainer" || strings.HasPrefix(n, "portainer-") || n == "docker-gen":
		return famInfra
	}
	return ""
}

// dbProduct names another database for a message.
func dbProduct(ref string) string {
	n := imageName(ref)
	switch {
	case n == "mysql":
		return "MySQL"
	case n == "mariadb":
		return "MariaDB"
	case strings.HasPrefix(n, "mongo"):
		return "MongoDB"
	}
	return n
}

// ports lists a container's published ports ("0.0.0.0:8080->3000/tcp"),
// from its live bindings, or from its configured bindings when stopped.
// lowest is the lowest host port (0 when none).
func ports(d docker.ContainerDetails) (out []string, lowest int) {
	add := func(m map[string][]docker.PortBinding) {
		for p, binds := range m {
			for _, b := range binds {
				if b.HostPort == "" {
					continue
				}
				ip := b.HostIP
				if ip == "" {
					ip = "0.0.0.0"
				}
				out = append(out, ip+":"+b.HostPort+"->"+p)
				if n, err := strconv.Atoi(b.HostPort); err == nil && (lowest == 0 || n < lowest) {
					lowest = n
				}
			}
		}
	}
	add(d.NetworkSettings.Ports)
	if len(out) == 0 {
		add(d.HostConfig.PortBindings)
	}
	out = uniqSorted(out)
	if out == nil {
		out = []string{}
	}
	return out, lowest
}
