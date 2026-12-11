// Package docker is NextServer's client for the Docker Engine on this PC
// (SPEC section 14, "Import from Docker"; Phase 4 build plan, piece 1). It
// speaks raw HTTP over the engine's named pipe with go-winio; there is no
// Docker SDK. It was ported from spike S9 (spikes\s9-docker), which proved
// it against Docker Desktop 4.75 (engine 29.5.2, API 1.54) as a signed-in
// user and as LocalSystem.
//
// # Finding the engine
//
// [New] takes [Options] and does not connect. The first call looks for the
// engine: DOCKER_HOST if it is an npipe:// URL for a local pipe, otherwise
// \\.\pipe\docker_engine and then \\.\pipe\dockerDesktopLinuxEngine
// ([DefaultPipes]). The Windows-containers pipe is never tried: it answers
// HTTP 500 while Windows containers are off (S9 check 1a), and NextServer
// does not import Windows containers. A missing pipe, or one whose /version
// fails with an error status, moves on to the next; a pipe that refuses
// access or does not answer stops the search. The pipe and API version are
// kept until the engine goes away, then found again.
//
// Calls go to /v<version>/..., the engine's ApiVersion capped at
// [MaxAPIVersion] (1.54, what S9 saw). An engine below [MinAPIVersion]
// (1.44, Docker Engine 25; engine 29 refuses older clients itself) is
// refused with [KindTooOld].
//
// # Time limits
//
// Every call runs under Options.Timeout (default 10 s), with the pipe dial
// bounded by Options.DialTimeout; S9 saw a missing pipe fail at once and a
// silent pipe time out on its deadline. Streams (exec output and archives)
// must send their headers within Timeout, then have no overall limit beyond
// the caller's context: they end when nothing arrives for
// Options.StreamIdle (default 2 minutes), so a large pg_dump can run as long
// as it keeps producing.
//
// # Errors
//
// Failures are *[Error] with a [Kind]: not running (the pipe does not
// exist; Docker Desktop runs only while a user is signed in, S9), not
// answering (timeout, busy pipe or dropped connection; Docker may be
// starting), access denied (the pipe's ACL; S9 found SYSTEM, Administrators,
// the installing user and docker-users allowed), engine error (status and
// Docker's own "message", which may be empty), not found (container, image,
// exec or path), container stopped, too old, interrupted stream, and
// cancelled. [Explain] gives the UI one plain sentence for each. Errors
// never carry an exec's environment.
//
// # What it can do
//
//   - Read: [Client.Ping], [Client.Version], [Client.Info],
//     [Client.ListContainers], [Client.InspectContainer],
//     [Client.InspectImage], [Client.VolumeSizes] (/system/df?type=volume;
//     unknown sizes are -1).
//   - Run one of a closed set of commands in a running container
//     ([Client.Exec]): [PostgresVersion], [PsqlQuery] with one of three fixed
//     read-only queries, and [PgDump] (custom format). [Command] has no
//     exported fields, so callers cannot build another argv. psql and
//     pg_dump run with default_transaction_read_only=on and never prompt;
//     a password ([Command.WithPassword]) travels only in the exec create
//     body, never on the command line. User and database names that psql
//     would read as a connection string are refused. The exec uses the
//     hijacked connection (Upgrade: tcp, 101); the multiplexed stream is
//     split as it arrives, stdout to the caller's io.Writer (never held
//     whole; S9 streamed 9.7 MB with a peak heap of about 5 MB) and stderr
//     kept up to Options.StderrLimit. The exit code comes from exec
//     inspect.
//   - Stream a path out of a container as tar ([Client.Archive]), with the
//     X-Docker-Container-Path-Stat header decoded; this works on stopped
//     containers.
//   - Change exactly three things, for Switch over and Switch back:
//     [Client.Stop], [Client.Start] and [Client.UpdateRestartPolicy]. Each
//     takes a container ID (not a name), inspects the container immediately
//     before acting and refuses, sending nothing, if it is gone or the ID
//     now resolves to another container.
//
// # What it cannot do, and why
//
//   - No delete, create, kill, rename, pause, network or volume change, and
//     no image pull or build: NextServer never deletes or rebuilds anything
//     in Docker (SPEC section 14, "Rules").
//   - No arbitrary commands and no arbitrary SQL: only the API's own
//     operations run in containers. Even a read-only session can be talked
//     out of read-only mode by multi-statement SQL, so the queries are fixed
//     too.
//   - No stdin to an exec: Docker Desktop's pipe proxy drops the half-close
//     that would end it ("The pipe is being closed", S9 check 5b). Dumps are
//     validated and restored locally instead.
//   - No TTY execs: the stream is always the multiplexed form.
//   - No Docker on another PC (tcp:// or ssh:// DOCKER_HOST), and no Windows
//     containers.
//
// The package's tests run without Docker against a fake engine on a
// message-mode named pipe, the mode Docker's own listener uses.
package docker
