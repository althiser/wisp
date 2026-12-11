package redis

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestRenderConfig(t *testing.T) {
	c := Config{Port: 6380, Password: "pw", Dir: `C:\NextServer\sites\my shop\redis`}
	got, err := RenderConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"bind 127.0.0.1\n",
		"protected-mode yes\n",
		"port 6380\n",
		"daemonize no\n",
		`logfile ""` + "\n",
		`aclfile "C:/NextServer/sites/my shop/redis/users.acl"` + "\n",
		`dir "C:/NextServer/sites/my shop/redis/data"` + "\n",
		"appendonly yes\n",
		"appendfsync everysec\n",
		"maxmemory 268435456\n",
		"maxmemory-policy noeviction\n",
		"databases 16\n",
		"enable-protected-configs no\n",
		"enable-debug-command no\n",
		"enable-module-command no\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("config lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `\`) || strings.Contains(got, "pw") {
		t.Fatalf("backslash or password in config:\n%s", got)
	}
	c.MaxMemory, c.Databases = 64<<20, 4
	got, _ = RenderConfig(c)
	if !strings.Contains(got, "maxmemory 67108864\n") || !strings.Contains(got, "databases 4\n") {
		t.Fatalf("limits not applied:\n%s", got)
	}
}

func TestConfQuote(t *testing.T) {
	for in, want := range map[string]string{
		`C:/a b/c`:     `"C:/a b/c"`,
		`C:/ünïcode/x`: `"C:/ünïcode/x"`,
		`a"b\c`:        `"a\"b\\c"`,
		"a\nb\x01":     `"a\nb\x01"`,
	} {
		if got := confQuote(in); got != want {
			t.Errorf("confQuote(%q) = %s, want %s", in, got, want)
		}
	}
	if got := confPath(`C:\x\..\y z\redis`); got != `"C:/y z/redis"` {
		t.Errorf("confPath = %s", got)
	}
}

func TestConfigValidate(t *testing.T) {
	ok := Config{Port: 6380, Password: "pw", Dir: `D:\data\redis\a`}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	secret := "s3cret-value"
	for name, c := range map[string]Config{
		"low port":   {Port: 80, Password: secret, Dir: ok.Dir},
		"high port":  {Port: 70000, Password: secret, Dir: ok.Dir},
		"no pw":      {Port: 6380, Dir: ok.Dir},
		"relative":   {Port: 6380, Password: secret, Dir: `redis\a`},
		"unc":        {Port: 6380, Password: secret, Dir: `\\server\share\redis`},
		"newline":    {Port: 6380, Password: secret, Dir: "C:\\a\nb"},
		"tiny mem":   {Port: 6380, Password: secret, Dir: ok.Dir, MaxMemory: 1000},
		"databases":  {Port: 6380, Password: secret, Dir: ok.Dir, Databases: 5000},
		"negative":   {Port: 6380, Password: secret, Dir: ok.Dir, MaxMemory: -1},
		"quote path": {Port: 6380, Password: secret, Dir: `C:\a"b`},
	} {
		err := c.Validate()
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: error leaks the password: %v", name, err)
		}
		if _, rerr := RenderConfig(c); rerr == nil {
			t.Errorf("%s: RenderConfig accepted", name)
		}
	}
}

func TestRenderACL(t *testing.T) {
	// Passwords that would need escaping in a plain ACL line: spaces,
	// quotes, the rule prefixes > < # %, a newline and non-ASCII.
	for _, pw := range []string{"plain", `sp ace"quote'`, `>gt<lt#hash%pct~til&amp`, "new\nline\r\x00nul", "ünïcödé\\back"} {
		got, err := RenderACL(pw)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.Sum256([]byte(pw))
		want := "user default on #" + hex.EncodeToString(h[:]) + " ~* &* +@all\n"
		if got != want {
			t.Errorf("RenderACL(%q) = %q, want %q", pw, got, want)
		}
		if strings.Count(got, "\n") != 1 || strings.Contains(got, pw) {
			t.Errorf("ACL for %q holds the password or a stray line: %q", pw, got)
		}
	}
	if _, err := RenderACL(""); err == nil {
		t.Fatal("empty password accepted")
	}
}

func TestPasswordAndURL(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		p := NewPassword(PasswordLength)
		if len(p) != PasswordLength || strings.Trim(p, passwordAlphabet) != "" {
			t.Fatalf("bad password %q", p)
		}
		if seen[p] {
			t.Fatal("repeated password")
		}
		seen[p] = true
	}
	if got := URL("abcDEF123", 6381); got != "redis://default:abcDEF123@127.0.0.1:6381/0" {
		t.Fatalf("URL = %s", got)
	}
	// A hand-set password with URL-special characters round-trips.
	pw := "p@ss:w/rd?#% x"
	u, err := url.Parse(URL(pw, 6382))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := u.User.Password(); got != pw || u.User.Username() != "default" || u.Host != "127.0.0.1:6382" || u.Path != "/0" {
		t.Fatalf("parsed back %q %+v", got, u)
	}
}

func TestRedact(t *testing.T) {
	pw := "Secr3tSecr3t"
	full := URL(pw, 6380)
	if got := RedactURL(full); got != "redis://default:xxxxx@127.0.0.1:6380/0" {
		t.Fatalf("RedactURL = %s", got)
	}
	text := "connect " + full + " failed; also rediss://u:other@host:1/2 and redis://nopw@h:1"
	got := RedactURL(text)
	if strings.Contains(got, pw) || strings.Contains(got, "other") || !strings.Contains(got, "rediss://u:xxxxx@host") || !strings.Contains(got, "redis://nopw@h:1") {
		t.Fatalf("RedactURL(text) = %s", got)
	}
	if got := RedactURL("redis://127.0.0.1:6380/0"); got != "redis://127.0.0.1:6380/0" {
		t.Fatalf("no user: %s", got)
	}
	odd := "p@ss w/rd"
	got = Redact("raw "+odd+" and encoded "+URL(odd, 1), odd)
	if strings.Contains(got, odd) || strings.Contains(got, url.UserPassword("u", odd).String()[2:]) {
		t.Fatalf("Redact = %s", got)
	}
	if Redact("x", "") != "x" {
		t.Fatal("empty password redacts")
	}
}

func TestPickPort(t *testing.T) {
	busy := map[int]bool{6381: true, 6383: true}
	check := func(p int) error {
		if busy[p] {
			return errors.New("busy")
		}
		return nil
	}
	if p, err := PickPort(0, 0, []int{6380, 6382}, check); err != nil || p != 6384 {
		t.Fatalf("PickPort = %d, %v", p, err)
	}
	if p, err := PickPort(7000, 7001, nil, check); err != nil || p != 7000 {
		t.Fatalf("PickPort = %d, %v", p, err)
	}
	if _, err := PickPort(6380, 6383, []int{6380, 6382}, check); !errors.Is(err, ErrNoFreePort) {
		t.Fatalf("full range: %v", err)
	}
	if _, err := PickPort(80, 90, nil, check); err == nil {
		t.Fatal("privileged range accepted")
	}
	e := error(&PortInUseError{Port: 6380, Holder: "node.exe"})
	if !errors.Is(e, ErrPortInUse) || e.Error() != "port 6380 on 127.0.0.1 is already used by node.exe" {
		t.Fatalf("PortInUseError: %v", e)
	}
}

func TestOutputWriter(t *testing.T) {
	var sink strings.Builder
	w := newOutputWriter("hunter2", &sink)
	w.Write([]byte("1:M 15 Nov * Ready\r\npart"))
	w.Write([]byte("ial hun"))
	w.Write([]byte("ter2 line\n"))
	w.Write([]byte("last"))
	w.Flush()
	if sink.String() != "1:M 15 Nov * Ready\npartial xxxxx line\nlast\n" {
		t.Fatalf("output %q", sink.String())
	}
	for i := range 100 {
		w.Write([]byte("l" + string(rune('0'+i%10)) + "\n"))
	}
	if n := len(w.Tail(0)); n != tailLines {
		t.Fatalf("tail kept %d lines", n)
	}
	if got := w.Tail(2); len(got) != 2 || got[1] != "l9" {
		t.Fatalf("Tail(2) = %v", got)
	}
}

func TestInfoParse(t *testing.T) {
	raw := "# Server\r\nredis_version:8.10.3\r\nuptime_in_seconds:42\r\n\r\n# Clients\r\nconnected_clients:3\r\n" +
		"# Memory\r\nused_memory:1048576\r\nmaxmemory:268435456\r\n# Persistence\r\nloading:0\r\naof_enabled:1\r\n" +
		"aof_last_write_status:ok\r\naof_rewrite_in_progress:0\r\nrdb_last_bgsave_status:ok\r\nrdb_bgsave_in_progress:0\r\n" +
		"rdb_last_save_time:1763200000\r\nrdb_changes_since_last_save:7\r\n# Keyspace\r\ndb0:keys=3,expires=1,avg_ttl=0,subexpiry=0\r\n" +
		"db5:keys=10,expires=0,avg_ttl=0\r\ndbx:keys=99\r\n"
	in := infoFrom(ParseInfo(raw))
	if in.Version != "8.10.3" || in.Uptime.Seconds() != 42 || in.ConnectedClients != 3 || in.UsedMemory != 1<<20 || in.MaxMemory != 256<<20 {
		t.Fatalf("server/memory %+v", in)
	}
	if !in.AOFEnabled || !in.AOFLastWriteOK || in.AOFRewriteInProgress || !in.RDBLastSaveOK || in.RDBSaveInProgress || in.Loading ||
		in.ChangesSinceSave != 7 || in.RDBLastSave.Unix() != 1763200000 {
		t.Fatalf("persistence %+v", in)
	}
	if in.KeysAllDBs != 13 {
		t.Fatalf("keys %d", in.KeysAllDBs)
	}
}
