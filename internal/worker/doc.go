// Package worker runs site processes through per-site worker processes
// (SPEC section 3, "Site workers"), so site code never runs with the main
// service's rights.
//
// The main process owns one named pipe per site; the site's worker (the same
// exe in "worker" mode, in production a service on the site's own account)
// connects to it and starts processes on request. The worker makes no
// decisions and manages no files: it creates, resumes, kills and reports.
//
// # Where the jobs live
//
// Every process tree is in two kill-on-close jobs, one nested in the other:
//
//  1. The worker starts the root suspended and assigns it to a job of its
//     own (W). Children are created as the worker's account by the worker,
//     because the main service cannot obtain that account's token (spike S8).
//  2. The worker reports the process ID. The main process opens the process
//     and checks that it really is the worker's child (parent process ID,
//     creation time after the worker's, same token user), so a worker taken
//     over by site code cannot make the main process adopt or kill an
//     unrelated process. It then assigns it to a job of its own (M, which
//     nests inside W) and only then tells the worker to resume it. So no
//     descendant can be created outside both jobs.
//
// M is authoritative: Terminate, Stats, the exit code (from the main
// process's own handle) and the "root exited, kill the rest" rule all use M
// and never depend on the worker's cooperation, which is what SPEC section 3
// means by "keeps its processes in a job it owns". Because M is kill-on-close
// and held only by the main process, every tree dies if the main process
// dies, however it dies; the worker then sees its pipe break and exits.
// W gives the same guarantee in the other direction: if the worker dies, its
// trees die with it at once (the main process also terminates them and
// reports the loss), and it lets the worker serve kill and list requests.
//
// # Protocol
//
// Frames are a 4-byte little-endian length, a type byte and a payload of
// fixed-width integers, uvarints and length-prefixed strings; see
// protocol.go. The worker sends hello (protocol version, its process ID)
// first and the main process answers welcome; a version mismatch ends the
// connection. Requests: start (path, arguments, directory, complete
// environment, which streams to capture), resume or abort a created process,
// kill a tree, list, shutdown. Events: created (process ID, still
// suspended), started, start failed, data (stream, bytes), exited (all output
// sent), list reply. Any number of trees may be active per site.
//
// Both ends use overlapped I/O with separate read and write operations, so
// a pending read never blocks a write. Output is flow-controlled per
// process: the worker never has more than 256 KiB of a tree's output
// unacknowledged and the main process acknowledges only after the caller's
// writer has taken it. A tree that prints faster than its log is written
// blocks in its own write call; neither process buffers more than the
// window per tree (plus a 64-frame send queue in the worker).
//
// The pipe is created by the main process as the single instance
// (FILE_FLAG_FIRST_PIPE_INSTANCE, remote clients rejected) with a protected
// DACL admitting only SYSTEM, Administrators and the site's account (which
// gets read/write data but not create-instance). The main process accepts a
// connection only from the process ID its [Launcher] reported, and the
// hello must carry the same ID.
//
// Exported surface:
//   - [Serve]: the worker side; [WorkerArgs] and [ParseWorkerArgs] for the
//     "worker --site <name> --pipe <name>" command line; [ErrDisconnected].
//   - [Runner] (a [proc.Runner]), [NewRunner], [Config];
//     [Runner.StopSite], [Runner.Processes], [Runner.Close];
//     [Runner.Account] and [Runner.RemoveSite] (the engine's site
//     isolation: shutdown-pipe account, cleanup on delete through a
//     launcher that is a [SiteRemover]);
//     [ErrWorkerLost], [ErrUnexpectedClient], [ErrClosed].
//   - [Launcher], the seam to the service glue, and [ProcessLauncher]
//     ([NewProcessLauncher]) which runs workers as plain child processes.
//   - [WorkerProcess], [ProtocolVersion].
package worker
