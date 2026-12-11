package deploy

import (
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Kinds of service a new version could not reach (Unreachable.Kind).
const (
	ReachDatabase = "database"
	ReachRedis    = "redis"
	ReachOther    = "other"
)

// Why the connection failed (Unreachable.Reason).
const (
	ReachRefused  = "refused"   // nothing accepted the connection
	ReachTimeout  = "timeout"   // nothing answered
	ReachNotFound = "not_found" // the name could not be looked up
	ReachUnknown  = "unknown"   // the driver did not say
)

// Unreachable is a service the new version said it could not reach, read
// from its last lines (ErrorInfo.Unreachable). It holds a host and port and
// the name of the site's setting that points there, never a setting's value.
type Unreachable struct {
	Kind string `json:"kind"`
	// Product is "postgres", "mysql", "mongodb" or "redis" when known.
	Product string `json:"product,omitempty"`
	Host    string `json:"host"`
	// Port is 0 when the error named no port and no setting matched.
	Port int `json:"port,omitempty"`
	// Setting is the site's setting whose address this is ("" if none).
	Setting string `json:"setting,omitempty"`
	// ThisPC: the host is this PC (localhost or one of its addresses).
	ThisPC bool   `json:"thisPc"`
	Reason string `json:"reason"`
	// DockerOnly: the address looks like one that only works inside the
	// project's own Docker setup (a one-word name such as db, or a name
	// this PC cannot look up).
	DockerOnly bool `json:"dockerOnly"`
	// Message is the plain sentences for the failure message.
	Message string `json:"message"`
}

// Endpoint is the host and port of a site setting whose value is a URL
// (the value itself is not kept).
type Endpoint struct {
	Setting string
	Scheme  string
	Host    string
	Port    int
}

var defaultPorts = map[string]int{
	"postgres": 5432, "postgresql": 5432, "postgis": 5432,
	"mysql": 3306, "mariadb": 3306,
	"mongodb": 27017,
	"redis":   6379, "rediss": 6379, "valkey": 6379,
	"amqp": 5672, "amqps": 5671,
	"http": 80, "https": 443,
}

var schemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*$`)

// Endpoints returns the host and port of every value in vars that is a URL
// with a host and a port (written, or the scheme's usual one). Values are
// read here and dropped; only names, hosts and ports come out. The order
// puts the usual connection settings first.
func Endpoints(vars map[string]string) []Endpoint {
	var out []Endpoint
	for k, v := range vars {
		out = append(out, parseEndpoints(k, v)...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := settingRank(out[i].Setting), settingRank(out[j].Setting)
		if ri != rj {
			return ri < rj
		}
		return out[i].Setting < out[j].Setting
	})
	return out
}

func settingRank(k string) int {
	switch strings.ToUpper(k) {
	case "DATABASE_URL":
		return 0
	case "POSTGRES_URL", "POSTGRES_PRISMA_URL", "PG_URL", "PGURL":
		return 1
	case "REDIS_URL":
		return 2
	}
	return 3
}

func parseEndpoints(name, value string) []Endpoint {
	value = strings.TrimSpace(value)
	i := strings.Index(value, "://")
	if i <= 0 || !schemeRE.MatchString(value[:i]) {
		return nil
	}
	scheme := strings.ToLower(value[:i])
	if j := strings.IndexByte(scheme, '+'); j > 0 && scheme != "mongodb+srv" { // postgresql+asyncpg
		scheme = scheme[:j]
	}
	rest := value[i+3:]
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	if j := strings.IndexAny(rest, "/?#"); j >= 0 {
		rest = rest[:j]
	}
	var out []Endpoint
	for _, hp := range strings.Split(rest, ",") { // postgres://h1:5432,h2:5432/db
		host, port := splitHostPort(hp)
		if host == "" || strings.ContainsAny(host, " \t") {
			continue
		}
		if port == 0 {
			port = defaultPorts[scheme]
		}
		if port == 0 {
			continue
		}
		out = append(out, Endpoint{Setting: name, Scheme: scheme, Host: host, Port: port})
	}
	return out
}

// splitHostPort splits "host:port", "[v6]:port", "host" or a bare IPv6
// address with a port after its last colon (as Node prints it).
func splitHostPort(s string) (string, int) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return "", 0
		}
		host := s[1:end]
		if p := strings.TrimPrefix(s[end+1:], ":"); p != "" {
			n, _ := strconv.Atoi(p)
			return host, n
		}
		return host, 0
	}
	i := strings.LastIndexByte(s, ':')
	if i < 0 {
		return s, 0
	}
	n, err := strconv.Atoi(s[i+1:])
	if err != nil || n <= 0 || n > 65535 {
		if strings.Count(s, ":") > 1 { // a bare IPv6 address
			return s, 0
		}
		return s[:i], 0
	}
	return s[:i], n
}

// ---- reading the output ---------------------------------------------------

type reachHit struct {
	pos     int
	host    string
	port    int
	reason  string
	product string // what the error's wording says, if anything
}

const hostPortPat = `(\[[0-9A-Fa-f:.%]+\]:\d+|[0-9A-Za-z_.%-]+(?::[0-9A-Za-z_.%-]*)*:\d+)`

var (
	// Node: "connect ECONNREFUSED 127.0.0.1:6379", "connect ETIMEDOUT fe80::1:5432".
	nodeConnectRE = regexp.MustCompile(`\bconnect (ECONNREFUSED|ETIMEDOUT|EHOSTUNREACH|ENETUNREACH) ` + hostPortPat)
	// Node's error object: code: 'ETIMEDOUT', syscall: 'connect', address: '10.0.0.249', port: 5432
	nodeObjRE = regexp.MustCompile(`code: '(ECONNREFUSED|ETIMEDOUT|EHOSTUNREACH|ENETUNREACH)',\s*syscall: 'connect',\s*address: '([^']+)',\s*port: (\d+)`)
	// Node: "getaddrinfo ENOTFOUND db", "getaddrinfo EAI_AGAIN redis".
	nodeLookupRE    = regexp.MustCompile(`\bgetaddrinfo (ENOTFOUND|EAI_AGAIN) ([0-9A-Za-z_.-]+)(?::(\d+))?`)
	nodeLookupObjRE = regexp.MustCompile(`code: '(ENOTFOUND|EAI_AGAIN)',\s*syscall: 'getaddrinfo',\s*hostname: '([^']+)'`)
	// Prisma: Can't reach database server at `db`:`5432` (or `db:5432`).
	prismaRE = regexp.MustCompile("Can't reach database server at `([^`]+)`(?::`(\\d+)`)?")
	// libpq 14+: connection to server at "db" (172.18.0.2), port 5432 failed: Connection refused
	libpqRE = regexp.MustCompile(`connection to server at "([^"]+)"(?: \([^)]*\))?, port (\d+) failed: ([^\n]*)`)
	// older libpq: could not connect to server: Connection refused / Is the server running on host "db" ... port 5432?
	libpqOldRE  = regexp.MustCompile(`could not connect to server: ([^\n]*)\s+Is the server running on host "([^"]+)"[^\n]*\s+[^\n]*?port (\d+)`)
	libpqNameRE = regexp.MustCompile(`could not translate host name "([^"]+)" to address`)
	// Go: dial tcp 10.0.0.249:5432: connect: connection refused (connectex on Windows).
	goDialRE   = regexp.MustCompile(`dial tcp ` + hostPortPat + `: (?:connect|connectex): ([^\n]*)`)
	goLookupRE = regexp.MustCompile(`\blookup ([0-9A-Za-z_.-]+)(?: on \S+)?: no such host`)
	// redis-py and similar: Error 111 connecting to redis:6379. Connection refused.
	connectingRE = regexp.MustCompile(`Error -?\d+ connecting to ([0-9A-Za-z_.-]+):(\d+)\. ([^\n]*)`)
)

func codeReason(code string) string {
	switch code {
	case "ECONNREFUSED":
		return ReachRefused
	case "ENOTFOUND", "EAI_AGAIN":
		return ReachNotFound
	}
	return ReachTimeout
}

func textReason(s string) string {
	l := strings.ToLower(s)
	switch {
	case strings.Contains(l, "refused"):
		return ReachRefused
	case strings.Contains(l, "timed out"), strings.Contains(l, "timeout"), strings.Contains(l, "no route"),
		strings.Contains(l, "unreachable"), strings.Contains(l, "connection attempt failed"):
		return ReachTimeout
	case strings.Contains(l, "no such host"), strings.Contains(l, "unknown host"), strings.Contains(l, "name or service not known"),
		strings.Contains(l, "nodename nor servname"), strings.Contains(l, "temporary failure in name resolution"):
		return ReachNotFound
	}
	return ReachUnknown
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// reachHits finds every "could not reach host:port" in text, in order.
func reachHits(text string) []reachHit {
	var hits []reachHit
	add := func(pos int, host string, port int, reason, product string) {
		host = strings.Trim(host, "[]")
		if host == "" {
			return
		}
		hits = append(hits, reachHit{pos: pos, host: host, port: port, reason: reason, product: product})
	}
	for _, m := range nodeConnectRE.FindAllStringSubmatchIndex(text, -1) {
		h, p := splitHostPort(text[m[4]:m[5]])
		add(m[0], h, p, codeReason(text[m[2]:m[3]]), "")
	}
	for _, m := range nodeObjRE.FindAllStringSubmatchIndex(text, -1) {
		add(m[0], text[m[4]:m[5]], atoi(text[m[6]:m[7]]), codeReason(text[m[2]:m[3]]), "")
	}
	for _, m := range nodeLookupRE.FindAllStringSubmatchIndex(text, -1) {
		port := 0
		if m[6] >= 0 {
			port = atoi(text[m[6]:m[7]])
		}
		add(m[0], text[m[4]:m[5]], port, ReachNotFound, "")
	}
	for _, m := range nodeLookupObjRE.FindAllStringSubmatchIndex(text, -1) {
		add(m[0], text[m[4]:m[5]], 0, ReachNotFound, "")
	}
	for _, m := range prismaRE.FindAllStringSubmatchIndex(text, -1) {
		h, p := splitHostPort(text[m[2]:m[3]])
		if m[4] >= 0 {
			p = atoi(text[m[4]:m[5]])
		}
		add(m[0], h, p, ReachUnknown, ReachDatabase)
	}
	for _, m := range libpqRE.FindAllStringSubmatchIndex(text, -1) {
		add(m[0], text[m[2]:m[3]], atoi(text[m[4]:m[5]]), textReason(text[m[6]:m[7]]), "postgres")
	}
	for _, m := range libpqOldRE.FindAllStringSubmatchIndex(text, -1) {
		add(m[0], text[m[4]:m[5]], atoi(text[m[6]:m[7]]), textReason(text[m[2]:m[3]]), "postgres")
	}
	for _, m := range libpqNameRE.FindAllStringSubmatchIndex(text, -1) {
		add(m[0], text[m[2]:m[3]], 0, ReachNotFound, "postgres")
	}
	for _, m := range goDialRE.FindAllStringSubmatchIndex(text, -1) {
		h, p := splitHostPort(text[m[2]:m[3]])
		r := textReason(text[m[4]:m[5]])
		if strings.Contains(strings.ToLower(text[m[4]:m[5]]), "actively refused") {
			r = ReachRefused
		}
		add(m[0], h, p, r, "")
	}
	for _, m := range goLookupRE.FindAllStringSubmatchIndex(text, -1) {
		add(m[0], text[m[2]:m[3]], 0, ReachNotFound, "")
	}
	for _, m := range connectingRE.FindAllStringSubmatchIndex(text, -1) {
		add(m[0], text[m[2]:m[3]], atoi(text[m[4]:m[5]]), textReason(text[m[6]:m[7]]), "")
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].pos < hits[j].pos })
	return hits
}

// ---- classifying ----------------------------------------------------------

// ReachInput is what FindUnreachable looks at.
type ReachInput struct {
	// Output is the new version's last lines.
	Output []string
	// Endpoints are the site's settings that are URLs (Endpoints).
	Endpoints []Endpoint
	// ThisPC reports whether a host is one of this PC's own names or
	// addresses besides localhost and loopback (nil: those only).
	ThisPC func(host string) bool
}

// FindUnreachable reads the output for an error saying a service could not
// be reached and explains it, or returns nil.
func FindUnreachable(in ReachInput) *Unreachable {
	hits := reachHits(strings.Join(in.Output, "\n"))
	if len(hits) == 0 {
		return nil
	}
	best, bestScore := -1, -1
	var bestEP *Endpoint
	for i, h := range hits {
		ep, exact := matchEndpoint(h, in.Endpoints)
		score := 0
		switch {
		case ep != nil && exact:
			score = 4
		case ep != nil:
			score = 2
		}
		if !linkLocal(h.host) {
			score++
		}
		if score > bestScore {
			best, bestScore, bestEP = i, score, ep
		}
	}
	h := hits[best]
	u := &Unreachable{Host: h.host, Port: h.port, Reason: h.reason}
	scheme := ""
	if bestEP != nil {
		u.Setting, scheme = bestEP.Setting, bestEP.Scheme
		if u.Port == 0 {
			u.Port = bestEP.Port
		}
	}
	u.Product = reachProduct(scheme, u.Setting, h.product, u.Port, u.Host)
	switch u.Product {
	case "postgres", "mysql", "mongodb", ReachDatabase:
		u.Kind = ReachDatabase
	case "redis":
		u.Kind = ReachRedis
	default:
		u.Kind = ReachOther
	}
	if u.Product == ReachDatabase {
		u.Product = ""
	}
	u.ThisPC = loopback(u.Host) || (in.ThisPC != nil && in.ThisPC(u.Host))
	u.DockerOnly = !u.ThisPC && (u.Reason == ReachNotFound || singleLabel(u.Host))
	u.Message = reachMessage(u)
	return u
}

// matchEndpoint finds the setting that points at h: same host and port
// (localhost counts as loopback), else, for a setting with a name rather
// than an address (and not a web address), the same port, since the name
// may have turned into the address in the error.
func matchEndpoint(h reachHit, eps []Endpoint) (*Endpoint, bool) {
	for i, e := range eps {
		if sameHost(e.Host, h.host) && (h.port == 0 || h.port == e.Port) {
			return &eps[i], true
		}
	}
	if h.port == 0 {
		return nil, false
	}
	for i, e := range eps {
		if e.Port == h.port && net.ParseIP(e.Host) == nil && e.Scheme != "http" && e.Scheme != "https" {
			return &eps[i], false
		}
	}
	return nil, false
}

func sameHost(a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	return loopback(a) && loopback(b)
}

func loopback(h string) bool {
	if strings.EqualFold(h, "localhost") || strings.HasSuffix(strings.ToLower(h), ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

func linkLocal(h string) bool {
	if i := strings.IndexByte(h, '%'); i >= 0 {
		h = h[:i]
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLinkLocalUnicast()
}

func singleLabel(h string) bool {
	return h != "" && !strings.Contains(h, ".") && net.ParseIP(h) == nil && !loopback(h) && !strings.Contains(h, ":")
}

// reachProduct names the service from the setting's scheme, its name, the
// error's wording, the port, or a one-word host name.
func reachProduct(scheme, setting, hint string, port int, host string) string {
	switch scheme {
	case "postgres", "postgresql", "postgis":
		return "postgres"
	case "mysql", "mariadb":
		return "mysql"
	case "mongodb", "mongodb+srv":
		return "mongodb"
	case "redis", "rediss", "valkey":
		return "redis"
	}
	up := strings.ToUpper(setting)
	switch {
	case strings.Contains(up, "REDIS"):
		return "redis"
	case strings.Contains(up, "POSTGRES"), strings.HasPrefix(up, "PG"):
		return "postgres"
	}
	if hint != "" && hint != ReachDatabase {
		return hint
	}
	switch port {
	case 5432:
		return "postgres"
	case 3306:
		return "mysql"
	case 27017:
		return "mongodb"
	case 6379:
		return "redis"
	}
	if hint == ReachDatabase || strings.Contains(up, "DATABASE") || strings.HasSuffix(up, "DB_URL") {
		return ReachDatabase
	}
	if port == 0 {
		switch strings.ToLower(host) {
		case "redis", "valkey", "cache":
			return "redis"
		case "postgres", "postgresql", "pg", "db", "database":
			return "postgres"
		case "mysql", "mariadb":
			return "mysql"
		case "mongo", "mongodb":
			return "mongodb"
		}
	}
	return ""
}

// NamesIn returns the names of names that appear as a whole word in output,
// in the order of names.
func NamesIn(names []string, output []string) []string {
	text := strings.Join(output, "\n")
	var out []string
	for _, k := range names {
		if k == "" {
			continue
		}
		for i := 0; ; {
			j := strings.Index(text[i:], k)
			if j < 0 {
				break
			}
			at, end := i+j, i+j+len(k)
			if (at == 0 || !wordByte(text[at-1])) && (end == len(text) || !wordByte(text[end])) {
				out = append(out, k)
				break
			}
			i = end
		}
	}
	return out
}

func wordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

// Address writes host and port for a sentence ([v6]:port, host:port, or
// host alone without a port).
func (u *Unreachable) Address() string {
	if u.Port == 0 {
		return u.Host
	}
	return net.JoinHostPort(u.Host, strconv.Itoa(u.Port))
}

func reachMessage(u *Unreachable) string {
	what := "a service it needs"
	switch u.Kind {
	case ReachDatabase:
		what = "its database"
	case ReachRedis:
		what = "its Redis server"
	}
	s := fmt.Sprintf("The app could not reach %s at %s", what, u.Address())
	if u.ThisPC && !loopback(u.Host) {
		s += " (this PC)"
	}
	if u.Setting != "" {
		s += fmt.Sprintf(", the address in this site's %s setting.", u.Setting)
	} else {
		s += "."
	}
	switch {
	case u.Reason == ReachNotFound && singleLabel(u.Host):
		s += fmt.Sprintf(" The name %s only works inside the project's own Docker setup, which doesn't run here.", u.Host)
	case u.Reason == ReachNotFound:
		s += " This PC can't find that name; it probably only works inside the project's own Docker setup or on another network."
	case u.ThisPC && u.Reason == ReachRefused:
		s += " Nothing on this PC is accepting connections there."
	case u.Reason == ReachRefused:
		s += " Nothing accepted the connection there."
	default:
		s += " Nothing answered there."
	}
	if u.DockerOnly && u.Reason != ReachNotFound {
		s += fmt.Sprintf(" The name %s usually only works inside the project's own Docker setup.", u.Host)
	}
	return s
}
