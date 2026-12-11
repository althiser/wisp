// Package github connects NextServer to GitHub (SPEC section 7, "GitHub
// connection"; docs/api.md section 12).
//
// The publisher registered one GitHub App; its client ID and short name are
// compiled in ([ClientID], [AppSlug]). No client secret exists anywhere.
//
// [Client] is the HTTP side: the device flow and token renewal on
// github.com, and the REST calls on api.github.com. Every request goes over
// HTTPS with certificate verification (Go's defaults; tests point the base
// URLs at a local fake), carries the generic User-Agent "NextServer" and no
// other identity, and records the rate-limit headers. Pagination follows
// Link rel="next" only on the API's own host. Errors are *[APIError] with a
// [Kind] the callers switch on (rate limited with its reset time, signed
// out, single sign-on required with GitHub's link, not found, unreachable).
//
// [Manager] owns the connection:
//
//   - [Manager.Connect] starts the device flow: the user code, the device
//     page and its expiry are in Status.SignIn; a goroutine polls at the
//     interval GitHub returns, adding 5 s on slow_down, and ends on a token,
//     expired_token, access_denied, a configuration error or the local
//     expiry. Connect again starts over with a new code.
//   - [Manager.ConnectToken] checks a pasted fine-grained personal access
//     token (GET /user, then the repository list) before saving it.
//   - Tokens are sealed with package secrets in one settings row
//     ("github.token", additional data "nextserver/github.token"): access
//     token, refresh token and both expiry times together, so a single row
//     write replaces the pair atomically. The token never appears in a log,
//     event, API answer or error.
//   - [Manager.Token] is the only way to a token. An app token is renewed
//     when less than RefreshBefore (10 minutes) remains, or after a request
//     was refused with 401 ([Manager.Rejected]). Renewal is single-flight:
//     one goroutine renews while the others wait for its result. GitHub
//     revokes the old pair on renewal, so the new pair is written to the
//     store before anyone uses it; if that write fails the pair is kept in
//     memory and written again before the next use. A refused renewal
//     (bad_refresh_token and the like) moves the connection to
//     "needs_signin" with a plain message and no further attempts; a
//     transient failure is returned to the caller, who retries later.
//   - Installations and the readable repositories are listed after
//     approval and cached for ReposMaxAge; [Manager.RefreshRepos] reloads
//     them. With a personal access token there are no installations; the
//     repositories come from GET /user/repos.
//   - [Manager.BranchHead] is the auto-deploy probe: GET
//     /repos/{o}/{r}/commits/{branch} with Accept application/vnd.github.sha
//     and If-None-Match, which GitHub answers 304 without counting against
//     the rate limit (spike S6).
//   - [Manager.Disconnect] forgets the tokens and everything listed.
//
// The manager also hands package source its token ([Manager.SourceToken]:
// "" when not connected, so public repositories are fetched anonymously).
package github
