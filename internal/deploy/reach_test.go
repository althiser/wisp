package deploy

import (
	"encoding/json"
	"strings"
	"testing"
)

// The output of the real deploy that led to this feature (shortened).
var sampleOutput = []string{
	"    [errors]: [",
	"      Error: connect ETIMEDOUT fe80::fad1:8ecd:8a89:4123:5432",
	"          at createConnectionError (node:net:1652:14) {",
	"        errno: -4039,",
	"        code: 'ETIMEDOUT',",
	"        syscall: 'connect',",
	"        address: 'fe80::fad1:8ecd:8a89:4123',",
	"        port: 5432",
	"      },",
	"      Error: connect ETIMEDOUT 10.0.0.249:5432",
	"          at createConnectionError (node:net:1652:14) {",
	"        code: 'ETIMEDOUT', syscall: 'connect', address: '10.0.0.249', port: 5432",
	"      }",
	"    ]",
}

func TestFindUnreachable(t *testing.T) {
	const pw = "hunter2"
	vars := map[string]string{
		"DATABASE_URL":        "postgresql://app:" + pw + "@devbox.local:5432/app?schema=public",
		"REDIS_URL":           "redis://:" + pw + "@redis:6379/0",
		"NEXT_PUBLIC_APP_URL": "https://shop.example.com",
		"ASSET_DIR":           "./uploads",
		"MONGO":               "mongodb://u:" + pw + "@10.1.1.1/db",
	}
	eps := Endpoints(vars)
	for _, e := range eps {
		if strings.Contains(e.Host, pw) || strings.Contains(e.Host, "@") {
			t.Fatalf("endpoint keeps a password: %+v", e)
		}
	}
	ipv4DB := map[string]string{"DATABASE_URL": "postgres://app:" + pw + "@10.0.0.249:5432/app"}
	cases := []struct {
		name    string
		vars    map[string]string
		output  []string
		thisPC  string
		want    *Unreachable // Message checked separately
		message string
	}{
		{"sample with a name in DATABASE_URL", vars, sampleOutput, "",
			&Unreachable{Kind: ReachDatabase, Product: "postgres", Host: "10.0.0.249", Port: 5432, Setting: "DATABASE_URL", Reason: ReachTimeout},
			"The app could not reach its database at 10.0.0.249:5432, the address in this site's DATABASE_URL setting. Nothing answered there."},
		{"IPv4 in DATABASE_URL", ipv4DB, []string{"Error: connect ETIMEDOUT 10.0.0.249:5432"}, "",
			&Unreachable{Kind: ReachDatabase, Product: "postgres", Host: "10.0.0.249", Port: 5432, Setting: "DATABASE_URL", Reason: ReachTimeout},
			"The app could not reach its database at 10.0.0.249:5432, the address in this site's DATABASE_URL setting. Nothing answered there."},
		{"IPv4 that is this PC", ipv4DB, []string{"Error: connect ECONNREFUSED 10.0.0.249:5432"}, "10.0.0.249",
			&Unreachable{Kind: ReachDatabase, Product: "postgres", Host: "10.0.0.249", Port: 5432, Setting: "DATABASE_URL", Reason: ReachRefused, ThisPC: true},
			"The app could not reach its database at 10.0.0.249:5432 (this PC), the address in this site's DATABASE_URL setting. Nothing on this PC is accepting connections there."},
		{"IPv6 link-local only", nil, []string{"Error: connect ETIMEDOUT fe80::fad1:8ecd:8a89:4123:5432"}, "",
			&Unreachable{Kind: ReachDatabase, Product: "postgres", Host: "fe80::fad1:8ecd:8a89:4123", Port: 5432, Reason: ReachTimeout},
			"The app could not reach its database at [fe80::fad1:8ecd:8a89:4123]:5432. Nothing answered there."},
		{"Redis on localhost, no setting", nil, []string{"[ioredis] Unhandled error event: Error: connect ECONNREFUSED 127.0.0.1:6379", "    at TCPConnectWrap.afterConnect [as oncomplete] (node:net:1555:16)"}, "",
			&Unreachable{Kind: ReachRedis, Product: "redis", Host: "127.0.0.1", Port: 6379, Reason: ReachRefused, ThisPC: true},
			"The app could not reach its Redis server at 127.0.0.1:6379. Nothing on this PC is accepting connections there."},
		{"ENOTFOUND db with DATABASE_URL", map[string]string{"DATABASE_URL": "postgres://u:" + pw + "@db:5432/app"}, []string{"Error: getaddrinfo ENOTFOUND db", "  errno: -3008, code: 'ENOTFOUND', syscall: 'getaddrinfo', hostname: 'db'"}, "",
			&Unreachable{Kind: ReachDatabase, Product: "postgres", Host: "db", Port: 5432, Setting: "DATABASE_URL", Reason: ReachNotFound, DockerOnly: true},
			"The app could not reach its database at db:5432, the address in this site's DATABASE_URL setting. The name db only works inside the project's own Docker setup, which doesn't run here."},
		{"ENOTFOUND redis, own REDIS_URL", vars, []string{"Error: getaddrinfo ENOTFOUND redis"}, "",
			&Unreachable{Kind: ReachRedis, Product: "redis", Host: "redis", Port: 6379, Setting: "REDIS_URL", Reason: ReachNotFound, DockerOnly: true}, ""},
		{"ENOTFOUND db, no setting", nil, []string{"getaddrinfo ENOTFOUND db"}, "",
			&Unreachable{Kind: ReachDatabase, Product: "postgres", Host: "db", Reason: ReachNotFound, DockerOnly: true},
			"The app could not reach its database at db. The name db only works inside the project's own Docker setup, which doesn't run here."},
		{"ENOTFOUND a full name", nil, []string{"getaddrinfo ENOTFOUND db.internal.example"}, "",
			&Unreachable{Kind: ReachOther, Host: "db.internal.example", Reason: ReachNotFound, DockerOnly: true}, ""},
		{"Prisma, host name", nil, []string{"Error: P1001: Can't reach database server at `postgres`:`5432`"}, "",
			&Unreachable{Kind: ReachDatabase, Product: "postgres", Host: "postgres", Port: 5432, Reason: ReachUnknown, DockerOnly: true}, ""},
		{"libpq", nil, []string{`psql: error: connection to server at "localhost" (::1), port 5433 failed: Connection refused`}, "",
			&Unreachable{Kind: ReachDatabase, Product: "postgres", Host: "localhost", Port: 5433, Reason: ReachRefused, ThisPC: true}, ""},
		{"Go on Windows", nil, []string{"dial tcp 192.168.1.20:3306: connectex: No connection could be made because the target machine actively refused it."}, "",
			&Unreachable{Kind: ReachDatabase, Product: "mysql", Host: "192.168.1.20", Port: 3306, Reason: ReachRefused}, ""},
		{"web address is not a port match", map[string]string{"API": "https://api.example.com"}, []string{"connect ETIMEDOUT 1.2.3.4:443"}, "",
			&Unreachable{Kind: ReachOther, Host: "1.2.3.4", Port: 443, Reason: ReachTimeout}, ""},
		{"no match", vars, []string{"▲ Next.js 16.4.6", "Error: REDIS_URL is not set.", "TypeError: cannot read properties of undefined"}, "", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var me func(string) bool
			if c.thisPC != "" {
				me = func(h string) bool { return h == c.thisPC }
			}
			got := FindUnreachable(ReachInput{Output: c.output, Endpoints: Endpoints(c.vars), ThisPC: me})
			if c.want == nil {
				if got != nil {
					t.Fatalf("got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("nothing found")
			}
			msg := got.Message
			got.Message = ""
			if *got != *c.want {
				t.Fatalf("got  %+v\nwant %+v", *got, *c.want)
			}
			if c.message != "" && msg != c.message {
				t.Fatalf("message\n got %q\nwant %q", msg, c.message)
			}
			b, _ := json.Marshal(got)
			if strings.Contains(msg, pw) || strings.Contains(string(b), pw) || strings.Contains(msg, "://") || strings.Contains(string(b), "://") {
				t.Fatalf("value leaked: %s / %s", msg, b)
			}
		})
	}
}

func TestEndpoints(t *testing.T) {
	eps := Endpoints(map[string]string{
		"REDIS_URL":    "rediss://default:p@ss@cache.example.com/0",
		"DATABASE_URL": "postgres://u:p@h1:5433,h2/app",
		"PLAIN":        "hello",
		"PATHISH":      "file:///C:/x",
		"V6":           "postgres://u:p@[::1]:5432/app",
	})
	var got []string
	for _, e := range eps {
		got = append(got, e.Setting+"="+e.Scheme+"|"+e.Host+"|"+itoa(e.Port))
	}
	want := "DATABASE_URL=postgres|h1|5433 DATABASE_URL=postgres|h2|5432 REDIS_URL=rediss|cache.example.com|6379 V6=postgres|::1|5432"
	if strings.Join(got, " ") != want {
		t.Fatalf("got  %s\nwant %s", strings.Join(got, " "), want)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestNamesInAndMissingSentence(t *testing.T) {
	names := []string{"TUNNEL_TOKEN", "APP_URL", "ENABLE_DEV_ROUTES", "ASSET_DIR"}
	if got := NamesIn(names, sampleOutput); len(got) != 0 {
		t.Fatalf("names in the sample: %v", got)
	}
	if got := NamesIn([]string{"APP_URL", "URL", "APP"}, []string{"Missing NEXT_PUBLIC_APP_URL; APP_URL: required"}); strings.Join(got, ",") != "APP_URL" {
		t.Fatalf("whole words: %v", got)
	}
	if s := MissingEnvSentence(nil); s != "" {
		t.Fatal(s)
	}
	if s := MissingEnvSentence([]string{"APP_URL"}); s != "The app's output names a setting the project lists that has no value here yet (APP_URL); add it under Environment variables in the site's settings, then deploy again." {
		t.Fatal(s)
	}
	if s := MissingEnvSentence([]string{"A", "B"}); !strings.Contains(s, "settings the project lists that have no value here yet (A, B); add them") {
		t.Fatal(s)
	}
}
