package redis

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// Defaults for a site instance.
const (
	// DefaultMaxMemory caps an instance's data (maxmemory). With the
	// noeviction policy BullMQ needs, writes fail with an OOM error once it
	// is full; nothing is evicted silently.
	DefaultMaxMemory int64 = 256 << 20
	// DefaultDatabases is Redis's own default; REDIS_URL uses database 0.
	DefaultDatabases = 16
)

// File names inside an instance folder ([Config.Dir]).
const (
	ConfigFileName = "redis.conf"
	ACLFileName    = "users.acl"
	DataDirName    = "data"
	TempDirName    = "tmp"
)

// Config describes one site's Redis instance. Everything the server writes
// lives under Dir: the generated redis.conf and users.acl, data\ (dump.rdb
// and appendonlydir\) and tmp\ (the msys2 runtime's TEMP). The server log
// goes to standard output, which the runner captures, so no log file grows
// in Dir.
type Config struct {
	// Port is the TCP port on 127.0.0.1.
	Port int
	// Password is the default user's password. Only its SHA-256 is written
	// to disk (ACL "#<hash>"), so any characters are allowed.
	Password string
	// Dir is the instance folder: an absolute local path. It may contain
	// spaces and non-ASCII letters.
	Dir string
	// MaxMemory is maxmemory in bytes; 0 means DefaultMaxMemory.
	MaxMemory int64
	// Databases is the number of logical databases; 0 means
	// DefaultDatabases.
	Databases int
}

// ConfigPath, ACLPath, DataDir and TempDir are the instance's files.
func (c Config) ConfigPath() string { return filepath.Join(c.Dir, ConfigFileName) }
func (c Config) ACLPath() string    { return filepath.Join(c.Dir, ACLFileName) }
func (c Config) DataDir() string    { return filepath.Join(c.Dir, DataDirName) }
func (c Config) TempDir() string    { return filepath.Join(c.Dir, TempDirName) }

func (c Config) maxMemory() int64 {
	if c.MaxMemory <= 0 {
		return DefaultMaxMemory
	}
	return c.MaxMemory
}

func (c Config) databases() int {
	if c.Databases <= 0 {
		return DefaultDatabases
	}
	return c.Databases
}

// Validate checks the fields. Its errors never contain the password.
func (c Config) Validate() error {
	var errs []error
	if c.Port < 1024 || c.Port > 65535 {
		errs = append(errs, fmt.Errorf("redis: port %d is outside 1024-65535", c.Port))
	}
	if c.Password == "" {
		errs = append(errs, errors.New("redis: the password is empty"))
	}
	if !filepath.IsAbs(c.Dir) || strings.HasPrefix(c.Dir, `\\`) {
		errs = append(errs, fmt.Errorf("redis: instance folder %q is not an absolute local path", c.Dir))
	} else if strings.ContainsFunc(c.Dir, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '"' }) {
		errs = append(errs, fmt.Errorf("redis: instance folder %q contains a control character or quote", c.Dir))
	}
	if c.MaxMemory < 0 || c.MaxMemory > 0 && c.MaxMemory < 1<<20 {
		errs = append(errs, fmt.Errorf("redis: maxmemory %d is below 1 MB", c.MaxMemory))
	}
	if c.Databases < 0 || c.Databases > 1024 {
		errs = append(errs, fmt.Errorf("redis: %d databases is out of range", c.Databases))
	}
	return errors.Join(errs...)
}

// confPath turns a Windows path into the form the msys2 build reads in its
// config file: forward slashes (C:/x/y), always double-quoted so spaces are
// safe. Redis's config parser (sdssplitargs) unescapes \\ and \" inside
// double quotes; Validate already refused quotes and control characters,
// and backslashes are gone, so the escaping below is belt and braces.
func confPath(p string) string {
	return confQuote(filepath.ToSlash(filepath.Clean(p)))
}

func confQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, c)
			} else {
				b.WriteByte(c) // UTF-8 bytes pass through unchanged
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// RenderConfig returns redis.conf for c (spike S10's launch config). The
// server is started with its working directory at c.Dir, but every path is
// absolute anyway: relative paths in the msys2 build resolve inside "dir".
//
// Hardening beyond the spike: CONFIG SET of protected settings (dir,
// dbfilename, ...), DEBUG and MODULE are refused for every connection, so a
// client with the password cannot make the server write files elsewhere or
// load code. All other commands, including FLUSHALL, stay enabled for the
// default user; isolation comes from one process per site.
func RenderConfig(c Config) (string, error) {
	return renderConfig(c, false)
}

// renderConfig with rdbOnly writes "appendonly no": the one start of a
// restore, because a server with appendonly yes and no AOF ignores
// dump.rdb and starts empty (seen live with 8.10.3).
func renderConfig(c Config, rdbOnly bool) (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	appendonly := "appendonly yes"
	if rdbOnly {
		appendonly = "appendonly no"
	}
	lines := []string{
		"# Generated by NextServer; rewritten at every start. Do not edit.",
		"bind 127.0.0.1",
		"protected-mode yes",
		"port " + strconv.Itoa(c.Port),
		"daemonize no",
		"loglevel notice",
		`logfile ""`,
		"databases " + strconv.Itoa(c.databases()),
		"aclfile " + confPath(c.ACLPath()),
		"dir " + confPath(c.DataDir()),
		"dbfilename dump.rdb",
		"save 3600 1 300 100 60 10000",
		appendonly,
		`appenddirname "appendonlydir"`,
		"appendfsync everysec",
		"aof-load-truncated yes",
		"maxmemory " + strconv.FormatInt(c.maxMemory(), 10),
		"maxmemory-policy noeviction",
		"enable-protected-configs no",
		"enable-debug-command no",
		"enable-module-command no",
		"",
	}
	return strings.Join(lines, "\n"), nil
}

// RenderACL returns users.acl: the default user, on, with the SHA-256 of
// password (never the password itself), all keys, all channels and all
// commands.
func RenderACL(password string) (string, error) {
	if password == "" {
		return "", errors.New("redis: the password is empty")
	}
	return "user default on #" + PasswordHash(password) + " ~* &* +@all\n", nil
}

// PasswordHash is the lower-case hex SHA-256 Redis ACL "#<hash>" expects.
func PasswordHash(password string) string {
	h := sha256.Sum256([]byte(password))
	return hex.EncodeToString(h[:])
}
