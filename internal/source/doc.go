// Package source fetches a site's code into a new release folder (SPEC
// section 7, "Fetching code").
//
// A [Spec] names where code comes from: a local folder ([ParseFolder]) or a
// public GitHub repository ([ParseGitHubURL], github.com only in Phase 1).
// A [Fetcher] first resolves a Spec to a [Revision] (for GitHub, the branch
// head commit) and then fetches that exact revision into a destination
// folder, returning a [Result] with the release reference (commit SHA, or a
// content fingerprint for folders), the commit details, and what was
// skipped.
//
//   - [Folder] copies the folder, leaving out node_modules, .next, dist and
//     .git (plus caller-supplied names), and fingerprints the content while
//     copying: the fingerprint is the release reference, so an unchanged
//     folder produces the same reference. Symlinks and junctions are not
//     followed; they are reported in Result.Skipped. Given the previous
//     copy and its [Manifest], unchanged asset files ([Linkable]) are
//     hard-linked from it instead of copied; assets are kept read-only so
//     a tool cannot change a shared file in place.
//   - [GitHub] uses the REST API without Git: repository metadata, the
//     branch head commit, then the tarball at that SHA, extracted with the
//     single top folder stripped. Unsafe or Windows-invalid names are
//     rejected, symlinks are reported and never created, and repositories
//     that use submodules or Git LFS are refused with a plain message
//     ([CodeSubmodules], [CodeLFS]). GitHub.Token supplies the stored
//     sign-in (anonymous when it returns ""); a 401 renews it once through
//     GitHub.Rejected, a 404 with a token is asked again anonymously (a
//     public repository the sign-in was not given), and the Authorization
//     header is removed whenever a redirect leaves the API host (the
//     archive download host gets only its own short-lived link).
//     [GitHub.ResolveCommit] pins a commit found by polling the branch.
//   - [Sources] dispatches on Spec.Kind and is what the deployer uses.
//
// Failures that a user can act on are returned as *[Error] with a stable
// Code (docs/api.md problem and deploy error codes) and a one-sentence
// Message.
package source
