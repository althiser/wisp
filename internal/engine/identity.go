package engine

// IssueCheckToken returns a one-time token and the body the proxy answers
// GET /.well-known/wisp-check/<token> with (any host, for five
// minutes): the Cloudflare check uses it to prove a name reaches this
// WISP (SPEC section 16).
func (e *Engine) IssueCheckToken() (token, want string) { return e.proxy.IssueCheckToken() }
