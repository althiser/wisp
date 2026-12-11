package redis

import (
	"strconv"
	"strings"
	"time"
)

// Info is an instance's state for a status view.
type Info struct {
	Version          string
	Uptime           time.Duration
	UsedMemory       int64 // bytes (used_memory)
	MaxMemory        int64 // bytes, 0 = no cap
	ConnectedClients int
	// Keys is DBSIZE of database 0 (the one REDIS_URL names); KeysAllDBs
	// adds up every database in the keyspace section.
	Keys       int64
	KeysAllDBs int64
	// Persistence.
	Loading              bool
	AOFEnabled           bool
	AOFLastWriteOK       bool // aof_last_write_status:ok
	AOFRewriteInProgress bool
	RDBLastSaveOK        bool      // rdb_last_bgsave_status:ok
	RDBLastSave          time.Time // rdb_last_save_time
	RDBSaveInProgress    bool
	ChangesSinceSave     int64
}

// ParseInfo parses an INFO reply ("key:value" lines, "# Section" headers
// and blank lines ignored).
func ParseInfo(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || line[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if ok {
			out[k] = v
		}
	}
	return out
}

// infoFrom builds Info from parsed INFO fields (Keys is filled by the
// caller from DBSIZE).
func infoFrom(m map[string]string) Info {
	i64 := func(k string) int64 { n, _ := strconv.ParseInt(m[k], 10, 64); return n }
	in := Info{
		Version:              m["redis_version"],
		Uptime:               time.Duration(i64("uptime_in_seconds")) * time.Second,
		UsedMemory:           i64("used_memory"),
		MaxMemory:            i64("maxmemory"),
		ConnectedClients:     int(i64("connected_clients")),
		Loading:              m["loading"] == "1",
		AOFEnabled:           m["aof_enabled"] == "1",
		AOFLastWriteOK:       m["aof_last_write_status"] == "ok",
		AOFRewriteInProgress: m["aof_rewrite_in_progress"] == "1",
		RDBLastSaveOK:        m["rdb_last_bgsave_status"] == "ok",
		RDBSaveInProgress:    m["rdb_bgsave_in_progress"] == "1",
		ChangesSinceSave:     i64("rdb_changes_since_last_save"),
	}
	if t := i64("rdb_last_save_time"); t > 0 {
		in.RDBLastSave = time.Unix(t, 0)
	}
	for k, v := range m {
		if !strings.HasPrefix(k, "db") {
			continue
		}
		if _, err := strconv.Atoi(k[2:]); err != nil {
			continue
		}
		// db0:keys=3,expires=0,avg_ttl=0,subexpiry=0
		for _, part := range strings.Split(v, ",") {
			if n, ok := strings.CutPrefix(part, "keys="); ok {
				c, _ := strconv.ParseInt(n, 10, 64)
				in.KeysAllDBs += c
			}
		}
	}
	return in
}
