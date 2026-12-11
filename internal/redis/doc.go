// Package redis runs one Redis server per site that enables Redis (spike
// S10): the pinned redis-windows msys2 build from package tools, its own
// port on 127.0.0.1, its own generated password, its own folder and memory
// cap. A site gets REDIS_URL = [URL] (redis://default:<pw>@127.0.0.1:<port>/0).
//
// Pure parts, used by any caller:
//   - [Config], [RenderConfig] and [RenderACL]: redis.conf (absolute paths
//     with forward slashes, always quoted; appendonly yes, appendfsync
//     everysec, maxmemory with noeviction, protected-mode, protected configs,
//     DEBUG and MODULE disabled) and users.acl (the default user with the
//     password's SHA-256, never the password itself).
//   - [NewPassword], [URL], [RedactURL], [Redact]: passwords never appear
//     in logs, errors or command lines (the server is started with
//     "redis.conf" relative to its folder; its output is redacted line by
//     line).
//   - [PickPort], [CheckPort], [PortInUseError]: port assignment from
//     [DefaultPortFirst]-[DefaultPortLast], avoiding assigned ports.
//   - [Conn], [Dial], [DialAuth]: a minimal RESP2 client (AUTH, PING,
//     SHUTDOWN, INFO, DBSIZE, BGSAVE) with no dependency; [ParseInfo].
//
// [Instance] (Windows) is one server process: [Instance.Start] writes the
// config, re-checks the port (a server there that accepts the instance's
// password is its own leftover and is shut down; anything else is a
// [PortInUseError]), starts redis-server through a proc.Runner and waits for
// an authenticated PING; [Instance.Stop] sends SHUTDOWN and ends the tree
// after StopTimeout ([ErrForcedStop]); [Instance.Info] and
// [Instance.Snapshot] serve status views and backups. The Runner and
// Options.Site decide whose account the server runs as: this process's
// (proc.Direct), the site's own worker service, or a dedicated worker.
// Crash supervision is the caller's: watch [Instance.Done]. Package engine
// (redis.go) runs one Instance per site that turns Redis on, inside the
// site's own runner, and supplies its URL to the site's processes.
package redis
