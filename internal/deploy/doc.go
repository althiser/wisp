// Package deploy runs the deploy pipeline of SPEC section 7 as explicit,
// recorded steps, one deploy per site at a time and one build at a time
// across all sites.
//
// Steps (names and statuses as in docs/api.md section 6.1):
//
//	node, nextjs:      fetch, install, build*, release*, start, health, swap, drain**, prune
//	static:            fetch, install, build*, swap, prune
//	rollback (node):   start, health, swap, drain**
//	rollback (static): swap
//	static, live:      swap (live.go: a static site served live from its
//	                   source folder; nothing is copied)
//
// (* only when the site has that command; ** only when a release was
// already serving when the deploy was created).
//
//   - fetch: package source pins the revision (GitHub branch head, a folder
//     snapshot, or for a redeploy the current release's commit or copied
//     snapshot) into sites/<site>/releases/<ref>; package detect re-checks
//     the tree for blocking problems and the pnpm version.
//   - install: portable Node and pnpm are installed if missing (progress in
//     the step detail), then the install command runs with the lockfile
//     frozen. pnpm's frozen-lockfile errors become error code
//     lockfile_mismatch with a plain message.
//   - build and release: the site's variables are present, plus a stable
//     per-site NEXT_SERVER_ACTIONS_ENCRYPTION_KEY and NEXTSERVER_RELEASE_ID.
//   - start and health: the supervisor launches the release on a fresh port
//     of the site's block and polls the health path (below 500, 60 s).
//   - swap: the proxy is switched atomically (supervisor.Promote, or a
//     folder switch for static sites). Cancelling is refused from here on.
//   - drain: the old release is drained (no request in flight, up to 30 s)
//     and stopped with the graceful stop sequence.
//   - prune: release folders beyond the newest three plus the current one
//     are deleted (rows stay, status pruned).
//
// A failure before swap leaves the current release serving and records the
// failed step and a one-sentence reason (Meta.Error); a failure in drain or
// prune is logged but the deploy still succeeds. Each deploy writes its own
// log (logs.OpenDeploy). Deploys waiting for the build slot are "queued";
// [Deployer.QueuePosition] gives their 1-based position. [Deployer.Recover]
// marks deploys cut short by a restart as failed with code "interrupted".
//
// The step list, error, source and rollback details live in the deploy
// row's Meta JSON ([Meta]); release details in the release row's Meta
// ([ReleaseMeta]). [Deployer.Launch] is the supervisor.Resolver: it turns a
// release into an executable, arguments and a from-scratch environment.
package deploy
