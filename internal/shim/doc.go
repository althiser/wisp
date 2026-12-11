// Package shim gives Node apps a graceful-shutdown signal without a console
// (spike S3): a preload script, loaded through NODE_OPTIONS, connects to a
// private per-process named pipe; NextServer sends "shutdown" and the script
// raises SIGTERM inside the app.
//
// Typical use by the supervisor for one start of one process:
//
//	shimPath, _ := shim.Install(layout.ShimDir())   // once at startup
//	pipe, _ := shim.Listen("blog", shim.Options{})  // per process
//	pipe.Apply(env, shimPath)                        // NODE_OPTIONS + pipe name
//	p, _ := runner.Start(ctx, spec)                  // spec.Env = env.Slice()
//	pipe.SetRootPID(p.PID())
//	...
//	res, err := pipe.Shutdown(ctx)                   // then wait up to 30 s,
//	p.Terminate()                                    // then kill the tree
//	pipe.Close()
//
// Only the root process may take the pipe: the server checks the client's
// process ID (GetNamedPipeClientProcessId) and its "hello <pid>" line
// against the PID given to SetRootPID, and drops any other client. The pipe
// is local-only (PIPE_REJECT_REMOTE_CLIENTS), first-instance-only, and has a
// protected DACL: SYSTEM and the running account, plus any [Options]
// ExtraSIDs (in service mode, the site's virtual account SID).
//
// Exported surface: [Script], [Install], [NodeOptionsRequire], [EnvPipe],
// [Listen], [Options], [Pipe] (Name, Apply, SetRootPID, Ready, Connections,
// Shutdown, Close), [Result], [ErrNotConnected].
package shim
