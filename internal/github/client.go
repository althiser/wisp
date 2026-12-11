package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The GitHub App registered by the publisher. A client ID is a public
// identifier; there is no client secret. Declared as var so self-builders
// can override them via -ldflags "-X nextserver/internal/github.ClientID=...".
var (
	ClientID = "Iv23lizecO8Ls6SiEr8p"
	AppSlug  = "windows-easy-next-server"
)

// Official endpoints.
const (
	OfficialAPI = "https://api.github.com"
	OfficialWeb = "https://github.com"
)

// UserAgent is sent with every request; it names no user or machine.
const UserAgent = "NextServer"

// InstallURL is where the user installs the app on accounts and picks
// repositories.
func InstallURL(slug string) string { return OfficialWeb + "/apps/" + slug + "/installations/new" }

// Kind classifies an APIError.
type Kind string

// Error kinds.
const (
	KindUnauthorized Kind = "unauthorized" // 401: the token is not accepted
	KindNotFound     Kind = "not_found"
	KindRateLimited  Kind = "rate_limited"
	KindSSO          Kind = "sso_required" // an organisation's single sign-on
	KindForbidden    Kind = "forbidden"
	KindUnreachable  Kind = "unreachable" // network failure
	KindServer       Kind = "server"      // 5xx or an unreadable answer
	KindOAuth        Kind = "oauth"       // the device flow or renewal answered with an error code
)

// APIError is a failed GitHub request. Message is one plain sentence; it
// never contains a token.
type APIError struct {
	Kind    Kind
	Status  int
	Message string
	// OAuthCode is GitHub's error code for KindOAuth (authorization_pending,
	// slow_down, expired_token, access_denied, bad_refresh_token, ...).
	OAuthCode string
	// Interval is a slow_down answer's new polling interval (0 if none).
	Interval time.Duration
	// ResetAt is when a rate limit ends (KindRateLimited).
	ResetAt time.Time
	// SSOURL is GitHub's single sign-on link (KindSSO), if it sent one.
	SSOURL string
	cause  string
}

func (e *APIError) Error() string {
	if e.cause != "" {
		return e.Message + " (" + e.cause + ")"
	}
	return e.Message
}

// RetryAt is when a rate-limited request may be tried again (zero if not
// rate limited).
func (e *APIError) RetryAt() time.Time { return e.ResetAt }

// AsAPIError returns err as *APIError if it is one.
func AsAPIError(err error) (*APIError, bool) {
	var e *APIError
	ok := errors.As(err, &e)
	return e, ok
}

// IsKind reports whether err is an *APIError of kind k.
func IsKind(err error, k Kind) bool {
	e, ok := AsAPIError(err)
	return ok && e.Kind == k
}

// RateLimit is the last rate-limit state GitHub reported.
type RateLimit struct {
	Limit     int
	Remaining int
	ResetAt   time.Time
	At        time.Time // when it was read; zero if never
}

// Client talks to GitHub. It is safe for concurrent use.
type Client struct {
	// APIBase defaults to OfficialAPI and WebBase to OfficialWeb. Tests point
	// them at a local fake.
	APIBase string
	WebBase string
	// HTTP defaults to a client with sane timeouts and Go's TLS defaults
	// (certificate verification on). Go drops the Authorization header when
	// a redirect leaves the host.
	HTTP     *http.Client
	ClientID string

	mu   sync.Mutex
	rate RateLimit
}

var defaultHTTP = &http.Client{
	Timeout: 60 * time.Second,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	},
}

func (c *Client) api() string {
	if c.APIBase != "" {
		return strings.TrimRight(c.APIBase, "/")
	}
	return OfficialAPI
}

func (c *Client) web() string {
	if c.WebBase != "" {
		return strings.TrimRight(c.WebBase, "/")
	}
	return OfficialWeb
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTP
}

func (c *Client) clientID() string {
	if c.ClientID != "" {
		return c.ClientID
	}
	return ClientID
}

// Rate returns the last rate-limit state seen.
func (c *Client) Rate() RateLimit {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rate
}

func (c *Client) noteRate(h http.Header) {
	lim, err1 := strconv.Atoi(h.Get("X-RateLimit-Limit"))
	rem, err2 := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	if err1 != nil || err2 != nil {
		return
	}
	r := RateLimit{Limit: lim, Remaining: rem, At: time.Now()}
	if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		r.ResetAt = time.Unix(reset, 0)
	}
	c.mu.Lock()
	c.rate = r
	c.mu.Unlock()
}

func unreachable(err error) *APIError {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // the URL is not needed in a message
	}
	return &APIError{Kind: KindUnreachable, Message: "GitHub could not be reached; check the server's internet connection.", cause: err.Error()}
}

// ---- device flow and renewal (github.com) ----------------------------------

// DeviceCode is a started device flow.
type DeviceCode struct {
	DeviceCode      string // secret: never shown, logged or returned
	UserCode        string
	VerificationURI string
	ExpiresIn       time.Duration
	Interval        time.Duration
}

// Token is a user access token answer.
type Token struct {
	Access           string
	Refresh          string // "" when tokens do not expire
	ExpiresIn        time.Duration
	RefreshExpiresIn time.Duration
}

func (c *Client) postForm(ctx context.Context, path string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.web()+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return unreachable(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return unreachable(err)
	}
	if resp.StatusCode == http.StatusNotFound {
		// A wrong client ID answers 404 (spike S6): a publisher bug.
		return &APIError{Kind: KindOAuth, Status: 404, OAuthCode: "not_found", Message: "GitHub does not know this app; NextServer's GitHub settings are wrong."}
	}
	if resp.StatusCode >= 500 {
		return &APIError{Kind: KindServer, Status: resp.StatusCode, Message: "GitHub answered with an error; try again later.", cause: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	var e struct {
		Error    string `json:"error"`
		Interval int    `json:"interval"`
	}
	if json.Unmarshal(body, &e) != nil {
		return &APIError{Kind: KindServer, Status: resp.StatusCode, Message: "GitHub sent an answer NextServer could not read.", cause: fmt.Sprintf("HTTP %d, not JSON", resp.StatusCode)}
	}
	if e.Error != "" {
		return &APIError{Kind: KindOAuth, Status: resp.StatusCode, OAuthCode: e.Error, Interval: time.Duration(e.Interval) * time.Second,
			Message: oauthMessage(e.Error)}
	}
	if resp.StatusCode != http.StatusOK {
		return &APIError{Kind: KindServer, Status: resp.StatusCode, Message: "GitHub answered with an error; try again later.", cause: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return &APIError{Kind: KindServer, Message: "GitHub sent an answer NextServer could not read.", cause: err.Error()}
	}
	return nil
}

func oauthMessage(code string) string {
	switch code {
	case "authorization_pending":
		return "Waiting for approval on GitHub."
	case "slow_down":
		return "GitHub asked NextServer to check less often."
	case "expired_token":
		return "The code expired before it was entered."
	case "access_denied":
		return "The request was declined on GitHub."
	case "device_flow_disabled", "incorrect_client_credentials", "unsupported_grant_type", "not_found":
		return "GitHub refused NextServer's app settings."
	case "bad_refresh_token":
		return "GitHub no longer accepts the saved sign-in."
	case "incorrect_device_code":
		return "GitHub did not recognise the sign-in request."
	}
	return "GitHub refused the sign-in (" + code + ")."
}

// StartDevice starts the device flow.
func (c *Client) StartDevice(ctx context.Context) (DeviceCode, error) {
	var r struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	if err := c.postForm(ctx, "/login/device/code", url.Values{"client_id": {c.clientID()}}, &r); err != nil {
		return DeviceCode{}, err
	}
	if r.DeviceCode == "" || r.UserCode == "" || r.VerificationURI == "" {
		return DeviceCode{}, &APIError{Kind: KindServer, Message: "GitHub sent an answer NextServer could not read.", cause: "device code answer incomplete"}
	}
	dc := DeviceCode{DeviceCode: r.DeviceCode, UserCode: r.UserCode, VerificationURI: r.VerificationURI,
		ExpiresIn: time.Duration(r.ExpiresIn) * time.Second, Interval: time.Duration(r.Interval) * time.Second}
	if dc.ExpiresIn <= 0 {
		dc.ExpiresIn = 15 * time.Minute
	}
	if dc.Interval <= 0 {
		dc.Interval = 5 * time.Second
	}
	return dc, nil
}

type tokenAnswer struct {
	AccessToken           string `json:"access_token"`
	RefreshToken          string `json:"refresh_token"`
	ExpiresIn             int    `json:"expires_in"`
	RefreshTokenExpiresIn int    `json:"refresh_token_expires_in"`
}

func (t tokenAnswer) token() (Token, error) {
	if t.AccessToken == "" {
		return Token{}, &APIError{Kind: KindServer, Message: "GitHub sent an answer NextServer could not read.", cause: "no access token"}
	}
	return Token{Access: t.AccessToken, Refresh: t.RefreshToken, ExpiresIn: time.Duration(t.ExpiresIn) * time.Second,
		RefreshExpiresIn: time.Duration(t.RefreshTokenExpiresIn) * time.Second}, nil
}

// PollDevice asks once whether the user approved the device code. While
// waiting it returns a KindOAuth error with OAuthCode
// authorization_pending or slow_down.
func (c *Client) PollDevice(ctx context.Context, deviceCode string) (Token, error) {
	var r tokenAnswer
	err := c.postForm(ctx, "/login/oauth/access_token", url.Values{
		"client_id":   {c.clientID()},
		"device_code": {deviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}, &r)
	if err != nil {
		return Token{}, err
	}
	return r.token()
}

// RefreshToken renews a user access token with the client ID alone (proven
// in spike S6). GitHub revokes the old pair.
func (c *Client) RefreshToken(ctx context.Context, refresh string) (Token, error) {
	var r tokenAnswer
	err := c.postForm(ctx, "/login/oauth/access_token", url.Values{
		"client_id":     {c.clientID()},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
	}, &r)
	if err != nil {
		return Token{}, err
	}
	return r.token()
}

// RefusedRenewal reports whether err means GitHub will never accept the
// refresh token again (the user must sign in again).
func RefusedRenewal(err error) bool {
	e, ok := AsAPIError(err)
	if !ok || e.Kind != KindOAuth {
		return false
	}
	switch e.OAuthCode {
	case "bad_refresh_token", "incorrect_client_credentials", "invalid_grant", "unauthorized_client", "access_denied", "expired_token":
		return true
	}
	return false
}

// ---- REST (api.github.com) --------------------------------------------------

// do sends an API request. path is relative to the API base, or an
// absolute URL on the API's own host (pagination).
func (c *Client) do(ctx context.Context, token, method, path, accept, etag string) (*http.Response, error) {
	u := path
	if !strings.HasPrefix(path, "https://") && !strings.HasPrefix(path, "http://") {
		u = c.api() + path
	} else if !sameHost(path, c.api()) {
		return nil, fmt.Errorf("github: refusing to follow a link to another host")
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, unreachable(err)
	}
	c.noteRate(resp.Header)
	return resp, nil
}

func sameHost(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && strings.EqualFold(ua.Host, ub.Host) && ua.Scheme == ub.Scheme
}

// ResponseError maps a non-2xx API response to *APIError (reading at most
// 64 KB of the body). notFound is the sentence for 404.
func ResponseError(resp *http.Response, notFound string) *APIError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var m struct {
		Message string `json:"message"`
	}
	json.Unmarshal(body, &m)
	cause := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, m.Message)
	if sso := resp.Header.Get("X-GitHub-SSO"); sso != "" && resp.StatusCode == http.StatusForbidden {
		link := ""
		if _, rest, ok := strings.Cut(sso, "url="); ok {
			link = strings.TrimSpace(rest)
		}
		return &APIError{Kind: KindSSO, Status: resp.StatusCode, SSOURL: link, cause: cause,
			Message: "This organisation uses single sign-on; authorise it on GitHub, then try again."}
	}
	if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) &&
		(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "") {
		reset := time.Now().Add(time.Minute)
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			reset = time.Now().Add(time.Duration(s) * time.Second)
		} else if r, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			reset = time.Unix(r, 0)
		}
		mins := int(time.Until(reset).Minutes()) + 1
		if mins < 1 {
			mins = 1
		}
		return &APIError{Kind: KindRateLimited, Status: resp.StatusCode, ResetAt: reset, cause: cause,
			Message: fmt.Sprintf("GitHub's request limit has been reached; NextServer tries again in %d minutes.", mins)}
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return &APIError{Kind: KindUnauthorized, Status: 401, Message: "GitHub no longer accepts the saved sign-in.", cause: cause}
	case http.StatusNotFound, http.StatusUnprocessableEntity:
		return &APIError{Kind: KindNotFound, Status: resp.StatusCode, Message: notFound, cause: cause}
	case http.StatusForbidden:
		return &APIError{Kind: KindForbidden, Status: 403, Message: "GitHub refused access to this repo.", cause: cause}
	}
	return &APIError{Kind: KindServer, Status: resp.StatusCode, Message: fmt.Sprintf("GitHub answered with an error (HTTP %d); try again later.", resp.StatusCode), cause: cause}
}

// getJSON GETs path into v (one page).
func (c *Client) getJSON(ctx context.Context, token, path, notFound string, v any) (http.Header, error) {
	resp, err := c.do(ctx, token, http.MethodGet, path, "", "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, ResponseError(resp, notFound)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(v); err != nil {
		return nil, &APIError{Kind: KindServer, Message: "GitHub sent an answer NextServer could not read.", cause: err.Error()}
	}
	return resp.Header, nil
}

// nextLink returns the rel="next" URL of a Link header, or "".
func nextLink(h http.Header) string {
	for _, part := range strings.Split(h.Get("Link"), ",") {
		segs := strings.Split(part, ";")
		if len(segs) < 2 {
			continue
		}
		u := strings.Trim(strings.TrimSpace(segs[0]), "<>")
		for _, s := range segs[1:] {
			if strings.TrimSpace(s) == `rel="next"` {
				return u
			}
		}
	}
	return ""
}

// maxPages bounds pagination (100 per page: 5,000 items).
const maxPages = 50

// pages GETs path and every next page; each page is decoded by decode.
func (c *Client) pages(ctx context.Context, token, path, notFound string, decode func(json.RawMessage) error) error {
	next := path
	for i := 0; next != "" && i < maxPages; i++ {
		var raw json.RawMessage
		h, err := c.getJSON(ctx, token, next, notFound, &raw)
		if err != nil {
			return err
		}
		if err := decode(raw); err != nil {
			return &APIError{Kind: KindServer, Message: "GitHub sent an answer NextServer could not read.", cause: err.Error()}
		}
		next = nextLink(h)
	}
	return nil
}

// User is the signed-in account.
type User struct {
	Login string `json:"login"`
	Name  string `json:"name"`
	Type  string `json:"type"`
}

// User returns the token's account.
func (c *Client) User(ctx context.Context, token string) (User, error) {
	var u User
	_, err := c.getJSON(ctx, token, "/user", "GitHub does not know this account.", &u)
	return u, err
}

// Installation is one account the app is installed on.
type Installation struct {
	ID          int64
	Account     string
	AccountType string // User or Organization
	Selection   string // all or selected
	ManageURL   string
	Suspended   bool
}

// Installations lists the app's installations the user can see.
func (c *Client) Installations(ctx context.Context, token string) ([]Installation, error) {
	out := []Installation{}
	err := c.pages(ctx, token, "/user/installations?per_page=100", "GitHub could not list the app's installations.", func(raw json.RawMessage) error {
		var page struct {
			Installations []struct {
				ID      int64 `json:"id"`
				Account struct {
					Login string `json:"login"`
					Type  string `json:"type"`
				} `json:"account"`
				RepositorySelection string     `json:"repository_selection"`
				HTMLURL             string     `json:"html_url"`
				SuspendedAt         *time.Time `json:"suspended_at"`
			} `json:"installations"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return err
		}
		for _, in := range page.Installations {
			out = append(out, Installation{ID: in.ID, Account: in.Account.Login, AccountType: in.Account.Type,
				Selection: in.RepositorySelection, ManageURL: in.HTMLURL, Suspended: in.SuspendedAt != nil})
		}
		return nil
	})
	return out, err
}

// Repo is a repository NextServer may read.
type Repo struct {
	Owner         string
	Name          string
	Private       bool
	DefaultBranch string
	PushedAt      time.Time
}

// FullName is "owner/name".
func (r Repo) FullName() string { return r.Owner + "/" + r.Name }

type repoJSON struct {
	Name  string `json:"name"`
	Owner struct {
		Login string `json:"login"`
	} `json:"owner"`
	Private       bool      `json:"private"`
	DefaultBranch string    `json:"default_branch"`
	PushedAt      time.Time `json:"pushed_at"`
	Archived      bool      `json:"archived"`
}

func (r repoJSON) repo() Repo {
	return Repo{Owner: r.Owner.Login, Name: r.Name, Private: r.Private, DefaultBranch: r.DefaultBranch, PushedAt: r.PushedAt}
}

// InstallationRepos lists the repositories of one installation.
func (c *Client) InstallationRepos(ctx context.Context, token string, id int64) ([]Repo, error) {
	out := []Repo{}
	path := fmt.Sprintf("/user/installations/%d/repositories?per_page=100", id)
	err := c.pages(ctx, token, path, "GitHub could not list the repositories of an installation.", func(raw json.RawMessage) error {
		var page struct {
			Repositories []repoJSON `json:"repositories"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return err
		}
		for _, r := range page.Repositories {
			out = append(out, r.repo())
		}
		return nil
	})
	return out, err
}

// UserRepos lists the repositories a personal access token can read.
func (c *Client) UserRepos(ctx context.Context, token string) ([]Repo, error) {
	out := []Repo{}
	err := c.pages(ctx, token, "/user/repos?per_page=100&sort=pushed", "GitHub could not list the repositories.", func(raw json.RawMessage) error {
		var page []repoJSON
		if err := json.Unmarshal(raw, &page); err != nil {
			return err
		}
		for _, r := range page {
			out = append(out, r.repo())
		}
		return nil
	})
	return out, err
}

// Branches lists a repository's branch names.
func (c *Client) Branches(ctx context.Context, token, owner, repo string) ([]string, error) {
	out := []string{}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/branches?per_page=100"
	err := c.pages(ctx, token, path, "This repo does not exist, or NextServer may not read it.", func(raw json.RawMessage) error {
		var page []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return err
		}
		for _, b := range page {
			out = append(out, b.Name)
		}
		return nil
	})
	return out, err
}

// GetRepo reads one repository.
func (c *Client) GetRepo(ctx context.Context, token, owner, repo string) (Repo, error) {
	var r repoJSON
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	if _, err := c.getJSON(ctx, token, path, "This repo does not exist, or NextServer may not read it.", &r); err != nil {
		return Repo{}, err
	}
	return r.repo(), nil
}

// Head is the answer of a branch probe.
type Head struct {
	SHA         string // "" when NotModified
	ETag        string
	NotModified bool
}

// BranchHead asks for the branch's head commit SHA, conditionally on etag.
// A 304 answer does not count against the rate limit (spike S6).
func (c *Client) BranchHead(ctx context.Context, token, owner, repo, branch, etag string) (Head, error) {
	parts := strings.Split(branch, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/commits/" + strings.Join(parts, "/")
	resp, err := c.do(ctx, token, http.MethodGet, path, "application/vnd.github.sha", etag)
	if err != nil {
		return Head{}, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotModified:
		return Head{ETag: etag, NotModified: true}, nil
	case http.StatusOK:
		b, err := io.ReadAll(io.LimitReader(resp.Body, 256))
		if err != nil {
			return Head{}, unreachable(err)
		}
		sha := strings.TrimSpace(string(b))
		if len(sha) != 40 || strings.Trim(sha, "0123456789abcdef") != "" {
			return Head{}, &APIError{Kind: KindServer, Message: "GitHub sent an answer NextServer could not read.", cause: "branch head is not a SHA"}
		}
		return Head{SHA: sha, ETag: resp.Header.Get("ETag")}, nil
	}
	return Head{}, ResponseError(resp, fmt.Sprintf("The branch %s no longer exists in %s/%s, or NextServer may not read it.", branch, owner, repo))
}

// Compare reports how head relates to base: "ahead" (head has commits
// base lacks, and base is in head's history), "behind", "identical" or
// "diverged". A base GitHub doesn't have is a KindNotFound error. One
// request; only the first commit of the list is asked for.
func (c *Client) Compare(ctx context.Context, token, owner, repo, base, head string) (string, error) {
	var out struct {
		Status string `json:"status"`
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/compare/" + url.PathEscape(base) + "..." + url.PathEscape(head) + "?per_page=1"
	if _, err := c.getJSON(ctx, token, path, "GitHub doesn't have that commit.", &out); err != nil {
		return "", err
	}
	return out.Status, nil
}

// Sentence is the plain sentence for users (no cause, no token).
func (e *APIError) Sentence() string { return e.Message }
