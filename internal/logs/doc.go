// Package logs writes per-site and per-deploy log files and serves them back:
// live follow, last-N-lines and substring search (SPEC section 5, "Logs").
//
// A [Log] is one line-oriented file. Each line on disk is
//
//	2026-11-14T10:00:00.000Z out | text of the line
//
// (UTC timestamp, stream tag, " | ", text). [Log.Stream] returns a
// [StreamWriter] (an io.Writer) for one stream (for example "out" and "err" from proc.Spec) that
// splits arbitrary output fragments into lines; [Log.WriteLine] writes one
// whole line (for NextServer's own messages, tag "sys").
//
// App logs rotate: when the file would pass MaxBytes it becomes <name>.1,
// older files shift up, and at most MaxFiles files are kept (defaults 10 MB
// and 5, see [DefaultOptions]). Deploy logs ([OpenDeploy]) do not rotate.
//
// Writers never block on readers: each live subscriber ([Log.Subscribe],
// [Log.Follow]) has a bounded buffer, and lines that do not fit are dropped
// for that subscriber and counted ([Subscription.Dropped]). Stream writers
// never return an error (a failing log must not stall a child's output
// pipe); the last write error is available from [Log.Err].
//
// Exported surface: [Open], [OpenDeploy], [Options], [DefaultOptions],
// [Line], [ParseLine], [Log] (Path, Stream, WriteLine, Tail, Search,
// Subscribe, Follow, Err, Close), [StreamWriter] (Write, Flush, Close),
// [Subscription] (C, Dropped, Close).
package logs
