// Package githubtest is a local fake of the parts of GitHub NextServer uses
// (spike S6 shapes): the device flow and token renewal on the "web" host,
// the REST API on the "api" host, and archive downloads on a third
// "codeload" host reached by a 302 redirect, so tests can check that the
// Authorization header never reaches it. The hosts differ by name
// (127.0.0.1 and localhost), as GitHub's do.
//
// Repositories hold commits as file maps; Push adds a commit to a branch.
// Branch probes with Accept application/vnd.github.sha honour If-None-Match
// and, like GitHub, a 304 does not count against the rate limit. Every
// request's path, method and Authorization header is recorded.
//
// A commit's file list is served by the git trees API (recursive, with
// git's blob SHAs and sizes; TruncateTrees answers truncated) and file
// contents by the git blobs API (raw or base64 JSON). APIDelay and
// ArchiveDelay slow every API answer or archive download down, as a slow
// connection would.
package githubtest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Commit is one commit of a fake repository.
type Commit struct {
	SHA     string
	Message string
	Author  string
	At      time.Time
	Files   map[string]string
	// Links are symlinks: path -> target (git mode 120000).
	Links map[string]string
}

// Repo is a fake repository.
type Repo struct {
	Owner, Name   string
	Private       bool
	DefaultBranch string
	Branches      map[string][]*Commit // newest last
	Installation  int64                // 0: not in any installation
	// Tags: name -> the tag (lightweight or annotated).
	Tags map[string]FakeTag
}

// FakeTag is a tag of a fake repository: the commit it points at and, for
// an annotated tag, the tag object's own SHA.
type FakeTag struct {
	Commit string
	Object string // == Commit for a lightweight tag
}

// Request is one recorded request.
type Request struct {
	Host, Method, Path, Auth, Accept, UserAgent, IfNoneMatch string
	Status                                                   int
}

// Server is the fake.
type Server struct {
	API, Web, Codeload *httptest.Server

	mu sync.Mutex
	// PageSize is the page size of every list (default 100).
	PageSize int
	repos    map[string]*Repo
	commits  map[string]*Commit
	// Installations: id -> account. AllRepos marks the installations
	// whose repository selection is "all" (else "selected").
	Installations map[int64]string
	AllRepos      map[int64]bool
	// Device flow: the answers PollDevice gets, in order; when empty it
	// answers authorization_pending. "ok" issues a token.
	DeviceAnswers []string
	// SlowDownInterval is the interval sent with slow_down (seconds).
	SlowDownInterval int
	// DeviceCodeStatus overrides the device code answer (404 = unknown app).
	DeviceCodeStatus int
	// AccessTTL and RefreshTTL are the issued lifetimes (seconds).
	AccessTTL, RefreshTTL int
	// RefuseRefresh makes every renewal answer bad_refresh_token.
	RefuseRefresh bool
	// RefreshDelay delays every renewal (to test single-flight).
	RefreshDelay time.Duration
	// RateRemaining is the core rate limit left; at 0 requests get 403.
	RateRemaining int
	RateReset     time.Time
	// SSO makes repository requests answer 403 with X-GitHub-SSO.
	SSO bool
	// TruncateTrees makes git trees answers incomplete ("truncated": true).
	TruncateTrees bool
	// APIDelay delays every API answer; ArchiveDelay every archive
	// download.
	APIDelay, ArchiveDelay time.Duration
	// FailBlobs makes blob requests for these SHAs answer with the given
	// HTTP status.
	FailBlobs map[string]int
	blobs     map[string]string // git blob SHA -> content

	access    map[string]string // access token -> login
	refresh   map[string]bool   // live refresh tokens
	pats      map[string]string // personal access tokens -> login
	n         int
	Refreshes int
	Polls     int
	Requests  []Request
}

// New starts the three hosts.
func New() *Server {
	s := &Server{PageSize: 100, repos: map[string]*Repo{}, commits: map[string]*Commit{}, blobs: map[string]string{}, Installations: map[int64]string{}, AllRepos: map[int64]bool{},
		AccessTTL: 28800, RefreshTTL: 15638400, RateRemaining: 5000, RateReset: time.Now().Add(time.Hour),
		access: map[string]string{}, refresh: map[string]bool{}, pats: map[string]string{}}
	s.API = httptest.NewServer(http.HandlerFunc(s.serveAPI))
	s.Web = httptest.NewServer(http.HandlerFunc(s.serveWeb))
	s.Codeload = newServerOn("localhost", http.HandlerFunc(s.serveCodeload))
	return s
}

// newServerOn starts a test server whose URL uses host instead of
// 127.0.0.1 (a different host name for redirect header rules).
func newServerOn(host string, h http.Handler) *httptest.Server {
	srv := httptest.NewUnstartedServer(h)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	srv.URL = "http://" + host + ":" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	return srv
}

// Close stops the hosts.
func (s *Server) Close() {
	s.API.Close()
	s.Web.Close()
	s.Codeload.Close()
}

// AddPAT registers a personal access token for login.
func (s *Server) AddPAT(token, login string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pats[token] = login
}

// RemovePAT makes a personal access token invalid (401).
func (s *Server) RemovePAT(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pats, token)
}

// IssueToken creates an access/refresh pair as a sign-in would.
func (s *Server) IssueToken(login string) (access, refresh string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.issueLocked(login)
}

func (s *Server) issueLocked(login string) (string, string) {
	s.n++
	a := fmt.Sprintf("ghu_fake%036d", s.n)
	r := fmt.Sprintf("ghr_fake%076d", s.n)
	s.access[a] = login
	s.refresh[r] = true
	return a, r
}

// RevokeAccess makes an access token invalid (401).
func (s *Server) RevokeAccess(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.access, token)
}

// AddRepo adds a repository with one commit on its default branch.
func (s *Server) AddRepo(owner, name, branch string, private bool, installation int64, files map[string]string) *Commit {
	s.mu.Lock()
	r := &Repo{Owner: owner, Name: name, Private: private, DefaultBranch: branch, Branches: map[string][]*Commit{}, Installation: installation}
	s.repos[strings.ToLower(owner+"/"+name)] = r
	s.mu.Unlock()
	return s.Push(owner, name, branch, "Initial commit", files)
}

// Push adds a commit to a branch (created if needed).
func (s *Server) Push(owner, name, branch, message string, files map[string]string) *Commit {
	return s.PushWithLinks(owner, name, branch, message, files, nil)
}

// PushWithLinks is Push with symlinks (path -> target) as well.
func (s *Server) PushWithLinks(owner, name, branch, message string, files, links map[string]string) *Commit {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.repos[strings.ToLower(owner+"/"+name)]
	h := sha1.New()
	fmt.Fprintf(h, "%s/%s/%s/%s/%d/%d", owner, name, branch, message, len(s.commits), time.Now().UnixNano())
	c := &Commit{SHA: hex.EncodeToString(h.Sum(nil)), Message: message, Author: "Ana", At: time.Now().UTC().Truncate(time.Second), Files: files, Links: links}
	s.commits[c.SHA] = c
	for _, body := range files {
		s.blobs[BlobSHA(body)] = body
	}
	for _, target := range links {
		s.blobs[BlobSHA(target)] = target
	}
	r.Branches[branch] = append(r.Branches[branch], c)
	return c
}

// Tag creates or moves a tag to commit sha (annotated: the tag has its
// own object, as git tag -a makes).
func (s *Server) Tag(owner, name, tag, sha string, annotated bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.repos[strings.ToLower(owner+"/"+name)]
	if r.Tags == nil {
		r.Tags = map[string]FakeTag{}
	}
	obj := sha
	if annotated {
		h := sha1.Sum([]byte("tag " + tag + sha))
		obj = hex.EncodeToString(h[:])
	}
	r.Tags[tag] = FakeTag{Commit: sha, Object: obj}
}

// DeleteTag removes a tag.
func (s *Server) DeleteTag(owner, name, tag string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.repos[strings.ToLower(owner+"/"+name)].Tags, tag)
}

// SetCommitTime changes a commit's date (to order tags).
func (s *Server) SetCommitTime(sha string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.commits[sha]; c != nil {
		c.At = at.UTC().Truncate(time.Second)
	}
}

// Head returns a branch's newest commit.
func (s *Server) Head(owner, name, branch string) *Commit {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs := s.repos[strings.ToLower(owner+"/"+name)].Branches[branch]
	return cs[len(cs)-1]
}

// Reqs returns the recorded requests.
func (s *Server) Reqs() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request{}, s.Requests...)
}

// Count returns how many recorded requests match the method and path prefix.
func (s *Server) Count(method, pathPrefix string) int {
	n := 0
	for _, r := range s.Reqs() {
		if r.Method == method && strings.HasPrefix(r.Path, pathPrefix) {
			n++
		}
	}
	return n
}

func (s *Server) record(r *http.Request, host string, status int) {
	s.Requests = append(s.Requests, Request{Host: host, Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"),
		Accept: r.Header.Get("Accept"), UserAgent: r.Header.Get("User-Agent"), IfNoneMatch: r.Header.Get("If-None-Match"), Status: status})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// ---- web host: device flow and renewal ----

func (s *Server) serveWeb(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.ParseForm()
	status := http.StatusOK
	defer func() { s.record(r, "web", status) }()
	if r.Form.Get("client_secret") != "" {
		status = 400
		writeJSON(w, status, map[string]string{"error": "client_secret_sent"})
		return
	}
	switch r.URL.Path {
	case "/login/device/code":
		if s.DeviceCodeStatus == 404 {
			status = 404
			writeJSON(w, 404, map[string]string{"error": "Not Found"})
			return
		}
		writeJSON(w, 200, map[string]any{"device_code": "dc_secret_123", "user_code": "WDJB-MJHT", "verification_uri": "https://github.com/login/device",
			"expires_in": 899, "interval": 1})
	case "/login/oauth/access_token":
		switch r.Form.Get("grant_type") {
		case "urn:ietf:params:oauth:grant-type:device_code":
			s.Polls++
			ans := "authorization_pending"
			if len(s.DeviceAnswers) > 0 {
				ans, s.DeviceAnswers = s.DeviceAnswers[0], s.DeviceAnswers[1:]
			}
			if ans == "ok" {
				a, rf := s.issueLocked("octo")
				writeJSON(w, 200, map[string]any{"access_token": a, "token_type": "bearer", "scope": "", "expires_in": s.AccessTTL,
					"refresh_token": rf, "refresh_token_expires_in": s.RefreshTTL})
				return
			}
			out := map[string]any{"error": ans}
			if ans == "slow_down" {
				out["interval"] = s.SlowDownInterval
			}
			writeJSON(w, 200, out)
		case "refresh_token":
			s.Refreshes++
			if s.RefreshDelay > 0 {
				s.mu.Unlock()
				time.Sleep(s.RefreshDelay)
				s.mu.Lock()
			}
			rt := r.Form.Get("refresh_token")
			if s.RefuseRefresh || !s.refresh[rt] {
				writeJSON(w, 200, map[string]string{"error": "bad_refresh_token"})
				return
			}
			delete(s.refresh, rt)
			// GitHub revokes the old access token too.
			var login string
			for a, l := range s.access {
				login = l
				delete(s.access, a)
			}
			a, rf := s.issueLocked(login)
			writeJSON(w, 200, map[string]any{"access_token": a, "token_type": "bearer", "expires_in": s.AccessTTL,
				"refresh_token": rf, "refresh_token_expires_in": s.RefreshTTL})
		default:
			writeJSON(w, 200, map[string]string{"error": "unsupported_grant_type"})
		}
	default:
		status = 404
		http.NotFound(w, r)
	}
}

// ---- api host ----

func (s *Server) login(r *http.Request) (string, bool) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return "", false
	}
	if l, ok := s.access[tok]; ok {
		return l, true
	}
	if l, ok := s.pats[tok]; ok {
		return l, true
	}
	return "", false
}

// appToken reports whether the request is signed in with an app token
// (not a personal access token).
func (s *Server) appToken(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	_, app := s.access[tok]
	return app
}

// visible: public repositories to everyone; private ones to a personal
// access token, and to an app token only when the repository is in one of
// the app's installations (as GitHub answers 404 for a repo the user did
// not choose).
func (s *Server) visible(r *Repo, authed, app bool) bool {
	if !r.Private {
		return true
	}
	if !authed {
		return false
	}
	if !app {
		return true
	}
	return r.Installation != 0
}

// BlobSHA is git's object name of a file with content body.
func BlobSHA(body string) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00%s", len(body), body)
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Server) delay(d *time.Duration) {
	s.mu.Lock()
	v := *d
	s.mu.Unlock()
	if v > 0 {
		time.Sleep(v)
	}
}

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request) {
	s.delay(&s.APIDelay)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := &statusRecorder{ResponseWriter: w, status: 200}
	defer func() { s.record(r, "api", rec.status) }()
	w = rec
	login, authed := s.login(r)
	if r.Header.Get("Authorization") != "" && !authed {
		writeJSON(w, 401, map[string]string{"message": "Bad credentials"})
		return
	}
	conditional := r.Header.Get("If-None-Match") != ""
	setRate := func() {
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(s.RateRemaining))
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(s.RateReset.Unix(), 10))
		w.Header().Set("X-RateLimit-Resource", "core")
	}
	if s.RateRemaining <= 0 {
		setRate()
		writeJSON(w, 403, map[string]string{"message": "API rate limit exceeded"})
		return
	}
	// Charged unless the answer is a 304 (decided below).
	charge := func() { s.RateRemaining--; setRate() }
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	switch {
	case r.URL.Path == "/user":
		charge()
		if !authed {
			writeJSON(w, 401, map[string]string{"message": "Requires authentication"})
			return
		}
		writeJSON(w, 200, map[string]any{"login": login, "name": "Octo Cat", "type": "User"})
	case r.URL.Path == "/user/installations":
		charge()
		var ins []map[string]any
		ids := make([]int64, 0, len(s.Installations))
		for id := range s.Installations {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, id := range ids {
			sel := "selected"
			if s.AllRepos[id] {
				sel = "all"
			}
			ins = append(ins, map[string]any{"id": id, "account": map[string]any{"login": s.Installations[id], "type": "User"},
				"repository_selection": sel, "html_url": fmt.Sprintf("https://github.com/settings/installations/%d", id), "suspended_at": nil})
		}
		items, more := paginate(ins, page, s.PageSize)
		s.link(w, r, page, more)
		writeJSON(w, 200, map[string]any{"total_count": len(ins), "installations": items})
	case len(parts) == 4 && parts[0] == "user" && parts[1] == "installations" && parts[3] == "repositories":
		charge()
		id, _ := strconv.ParseInt(parts[2], 10, 64)
		var rs []map[string]any
		for _, rp := range s.sortedRepos() {
			if rp.Installation == id {
				rs = append(rs, repoJSON(rp))
			}
		}
		items, more := paginate(rs, page, s.PageSize)
		s.link(w, r, page, more)
		writeJSON(w, 200, map[string]any{"total_count": len(rs), "repositories": items})
	case r.URL.Path == "/user/repos":
		charge()
		var rs []map[string]any
		for _, rp := range s.sortedRepos() {
			rs = append(rs, repoJSON(rp))
		}
		items, more := paginate(rs, page, s.PageSize)
		s.link(w, r, page, more)
		writeJSON(w, 200, items)
	case len(parts) >= 3 && parts[0] == "repos":
		rp := s.repos[strings.ToLower(parts[1]+"/"+parts[2])]
		if s.SSO && authed {
			charge()
			w.Header().Set("X-GitHub-SSO", "required; url=https://github.com/orgs/acme/sso?authorization_request=x")
			writeJSON(w, 403, map[string]string{"message": "Resource protected by organization SAML enforcement."})
			return
		}
		if rp == nil || !s.visible(rp, authed, s.appToken(r)) {
			charge()
			writeJSON(w, 404, map[string]string{"message": "Not Found"})
			return
		}
		s.serveRepo(w, r, rp, parts[3:], page, charge, setRate, conditional)
	default:
		writeJSON(w, 404, map[string]string{"message": "Not Found"})
	}
}

func (s *Server) serveRepo(w http.ResponseWriter, r *http.Request, rp *Repo, rest []string, page int, charge, setRate func(), conditional bool) {
	switch {
	case len(rest) == 0:
		charge()
		writeJSON(w, 200, repoJSON(rp))
	case rest[0] == "branches":
		charge()
		var names []string
		for b := range rp.Branches {
			names = append(names, b)
		}
		sort.Strings(names)
		var bs []map[string]any
		for _, b := range names {
			bs = append(bs, map[string]any{"name": b, "commit": map[string]string{"sha": rp.Branches[b][len(rp.Branches[b])-1].SHA}})
		}
		items, more := paginate(bs, page, s.PageSize)
		s.link(w, r, page, more)
		writeJSON(w, 200, items)
	case rest[0] == "git" && len(rest) >= 3 && rest[1] == "matching-refs" && rest[2] == "tags":
		prefix := strings.Join(rest[3:], "/")
		var names []string
		for n := range rp.Tags {
			if strings.HasPrefix(n, prefix) {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		refs := []map[string]any{}
		h := sha1.New()
		for _, n := range names {
			t := rp.Tags[n]
			typ := "commit"
			if t.Object != t.Commit {
				typ = "tag"
			}
			refs = append(refs, map[string]any{"ref": "refs/tags/" + n, "object": map[string]string{"sha": t.Object, "type": typ}})
			fmt.Fprintf(h, "%s=%s;", n, t.Object)
		}
		etag := `"` + hex.EncodeToString(h.Sum(nil)) + `"`
		if r.Header.Get("If-None-Match") == etag {
			setRate() // a 304 is free
			w.WriteHeader(http.StatusNotModified)
			return
		}
		charge()
		w.Header().Set("ETag", etag)
		items, more := paginate(refs, page, s.PageSize)
		s.link(w, r, page, more)
		writeJSON(w, 200, items)
	case rest[0] == "commits" && len(rest) >= 2:
		ref := strings.Join(rest[1:], "/")
		var c *Commit
		if cs, ok := rp.Branches[ref]; ok {
			c = cs[len(cs)-1]
		} else if t, ok := rp.Tags[strings.TrimPrefix(ref, "refs/tags/")]; ok {
			c = s.commits[t.Commit]
		} else if cc, ok := s.commits[ref]; ok {
			c = cc
		}
		if c == nil {
			charge()
			writeJSON(w, 422, map[string]string{"message": "No commit found for SHA: " + ref})
			return
		}
		if r.Header.Get("Accept") == "application/vnd.github.sha" {
			etag := `"` + c.SHA + `"`
			if r.Header.Get("If-None-Match") == etag {
				setRate() // a 304 is free
				w.WriteHeader(http.StatusNotModified)
				return
			}
			charge()
			w.Header().Set("ETag", etag)
			w.Header().Set("Content-Type", "application/vnd.github.sha; charset=utf-8")
			w.WriteHeader(200)
			w.Write([]byte(c.SHA))
			return
		}
		charge()
		writeJSON(w, 200, map[string]any{"sha": c.SHA, "commit": map[string]any{"message": c.Message + "\n\nbody",
			"author": map[string]any{"name": c.Author, "date": c.At}, "committer": map[string]any{"date": c.At}}})
	case rest[0] == "compare" && len(rest) >= 2:
		charge()
		base, head, ok := strings.Cut(strings.Join(rest[1:], "/"), "...")
		bc, hc := s.commits[base], s.commits[head]
		if !ok || bc == nil || hc == nil {
			writeJSON(w, 404, map[string]string{"message": "Not Found"})
			return
		}
		writeJSON(w, 200, map[string]any{"status": s.compareLocked(rp, base, head)})
	case rest[0] == "git" && len(rest) == 3 && rest[1] == "trees":
		charge()
		c := s.commits[rest[2]]
		if c == nil {
			writeJSON(w, 404, map[string]string{"message": "Not Found"})
			return
		}
		writeJSON(w, 200, map[string]any{"sha": rest[2], "tree": s.treeLocked(c, r.URL.Query().Get("recursive") != ""), "truncated": s.TruncateTrees})
	case rest[0] == "git" && len(rest) == 3 && rest[1] == "blobs":
		charge()
		if st := s.FailBlobs[rest[2]]; st != 0 {
			writeJSON(w, st, map[string]string{"message": "Server Error"})
			return
		}
		body, ok := s.blobs[rest[2]]
		if !ok {
			writeJSON(w, 404, map[string]string{"message": "Not Found"})
			return
		}
		if strings.HasPrefix(r.Header.Get("Accept"), "application/vnd.github.raw") {
			w.Header().Set("Content-Type", "application/vnd.github.raw")
			w.WriteHeader(200)
			w.Write([]byte(body))
			return
		}
		writeJSON(w, 200, map[string]any{"sha": rest[2], "size": len(body), "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(body))})
	case rest[0] == "tarball" && len(rest) == 2:
		charge()
		if _, ok := s.commits[rest[1]]; !ok {
			writeJSON(w, 404, map[string]string{"message": "Not Found"})
			return
		}
		http.Redirect(w, r, s.Codeload.URL+"/"+rp.Owner+"/"+rp.Name+"/legacy.tar.gz/"+rest[1]+"?token=SHORTLIVED", http.StatusFound)
	default:
		charge()
		writeJSON(w, 404, map[string]string{"message": "Not Found"})
	}
}

// treeLocked lists a commit's folders and files as the git trees API
// does: paths sorted, folders implied by the files, blobs with their size.
// Not recursive: the top level only.
func (s *Server) treeLocked(c *Commit, recursive bool) []map[string]any {
	type ent struct {
		path string
		dir  bool
		link bool
		body string
	}
	all := map[string]ent{}
	add := func(name string, e ent) {
		all[name] = e
		for d := name; strings.Contains(d, "/"); {
			d = d[:strings.LastIndex(d, "/")]
			all[d] = ent{path: d, dir: true}
		}
	}
	for name, body := range c.Files {
		add(name, ent{path: name, body: body})
	}
	for name, target := range c.Links {
		add(name, ent{path: name, body: target, link: true})
	}
	paths := make([]string, 0, len(all))
	for p := range all {
		if recursive || !strings.Contains(p, "/") {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	out := make([]map[string]any, 0, len(paths))
	for _, p := range paths {
		e := all[p]
		if e.dir {
			h := sha1.Sum([]byte("tree " + p))
			out = append(out, map[string]any{"path": p, "mode": "040000", "type": "tree", "sha": hex.EncodeToString(h[:])})
			continue
		}
		mode := "100644"
		if e.link {
			mode = "120000"
		}
		out = append(out, map[string]any{"path": p, "mode": mode, "type": "blob", "sha": BlobSHA(e.body), "size": len(e.body)})
	}
	if s.TruncateTrees && len(out) > 1 {
		out = out[:len(out)/2]
	}
	return out
}

// compareLocked is GitHub's compare status of head against base, from the
// order of commits on the repository's branches.
func (s *Server) compareLocked(rp *Repo, base, head string) string {
	if base == head {
		return "identical"
	}
	pos := func(cs []*Commit, sha string) int {
		for i, c := range cs {
			if c.SHA == sha {
				return i
			}
		}
		return -1
	}
	for _, cs := range rp.Branches {
		b, h := pos(cs, base), pos(cs, head)
		if b >= 0 && h >= 0 {
			if h > b {
				return "ahead"
			}
			return "behind"
		}
	}
	return "diverged"
}

func (s *Server) sortedRepos() []*Repo {
	var out []*Repo
	for _, r := range s.repos {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Owner+"/"+out[i].Name < out[j].Owner+"/"+out[j].Name })
	return out
}

func repoJSON(r *Repo) map[string]any {
	return map[string]any{"name": r.Name, "full_name": r.Owner + "/" + r.Name, "owner": map[string]any{"login": r.Owner},
		"private": r.Private, "default_branch": r.DefaultBranch, "pushed_at": time.Now().UTC().Format(time.RFC3339)}
}

func paginate[T any](items []T, page, size int) ([]T, bool) {
	if size <= 0 {
		size = 100
	}
	start := (page - 1) * size
	if start >= len(items) {
		return []T{}, false
	}
	end := min(start+size, len(items))
	return items[start:end], end < len(items)
}

func (s *Server) link(w http.ResponseWriter, r *http.Request, page int, more bool) {
	if !more {
		return
	}
	q := r.URL.Query()
	q.Set("page", strconv.Itoa(page+1))
	w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next"`, s.API.URL, r.URL.Path, q.Encode()))
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// ---- codeload host ----

func (s *Server) serveCodeload(w http.ResponseWriter, r *http.Request) {
	s.delay(&s.ArchiveDelay)
	s.mu.Lock()
	defer s.mu.Unlock()
	status := 200
	defer func() { s.record(r, "codeload", status) }()
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 4 || r.URL.Query().Get("token") == "" {
		status = 404
		http.NotFound(w, r)
		return
	}
	c := s.commits[parts[3]]
	if c == nil {
		status = 404
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/x-gzip")
	w.Write(commitTarball(parts[0]+"-"+parts[1]+"-"+c.SHA[:7], c))
}

// commitTarball is a commit's archive as GitHub builds it: paths the
// commit's .gitattributes files mark export-ignore are left out (see
// exportIgnored), symlinks are symlink entries.
func commitTarball(top string, c *Commit) []byte {
	files := map[string]string{}
	for n, b := range c.Files {
		if !exportIgnored(c.Files, n) {
			files[n] = b
		}
	}
	links := map[string]string{}
	for n, t := range c.Links {
		if !exportIgnored(c.Files, n) {
			links[n] = t
		}
	}
	return tarball(top, c.SHA, files, links)
}

// exportIgnored is a small, separate reading of export-ignore (so tests
// compare NextServer's own reading against it): every .gitattributes file
// above rel, top first, later lines winning; a pattern without a slash
// matches any one path segment (a folder's name excludes the folder), one
// with a slash is matched from the file's folder with path.Match, where a
// trailing "/**" matches everything inside and a trailing "/" a folder.
func exportIgnored(files map[string]string, rel string) bool {
	segs := strings.Split(rel, "/")
	ignored := false
	for depth := 0; depth < len(segs); depth++ {
		base := strings.Join(segs[:depth], "/")
		name := ".gitattributes"
		if base != "" {
			name = base + "/.gitattributes"
		}
		text, ok := files[name]
		if !ok {
			continue
		}
		sub := segs[depth:]
		for _, line := range strings.Split(text, "\n") {
			f := strings.Fields(line)
			if len(f) < 2 || strings.HasPrefix(f[0], "#") {
				continue
			}
			set := 0
			for _, a := range f[1:] {
				switch a {
				case "export-ignore":
					set = 1
				case "-export-ignore", "!export-ignore":
					set = -1
				}
			}
			if set == 0 || !patternHits(f[0], sub) {
				continue
			}
			ignored = set == 1
		}
	}
	return ignored
}

// patternHits: does pattern match sub (a path) or a folder above it?
func patternHits(pat string, sub []string) bool {
	if !strings.Contains(strings.TrimSuffix(pat, "/"), "/") {
		dirOnly := strings.HasSuffix(pat, "/")
		pat = strings.TrimSuffix(pat, "/")
		for i, seg := range sub {
			if ok, _ := path.Match(pat, seg); ok && (!dirOnly || i < len(sub)-1) {
				return true
			}
		}
		return false
	}
	pat = strings.TrimPrefix(pat, "/")
	full := strings.Join(sub, "/")
	if inner, ok := strings.CutSuffix(pat, "/**"); ok {
		return strings.HasPrefix(full, inner+"/")
	}
	dirOnly := strings.HasSuffix(pat, "/")
	pat = strings.TrimSuffix(pat, "/")
	for i := 1; i <= len(sub); i++ {
		if ok, _ := path.Match(pat, strings.Join(sub[:i], "/")); ok && (!dirOnly || i < len(sub)) {
			return true
		}
	}
	return false
}

// Tarball builds a GitHub-shaped tar.gz: a pax global header carrying the
// commit SHA, then every file under one top folder.
func Tarball(top, sha string, files map[string]string) []byte { return tarball(top, sha, files, nil) }

func tarball(top, sha string, files, links map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": sha}, Format: tar.FormatPAX})
	tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: top + "/", Mode: 0o755})
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		body := files[n]
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: top + "/" + n, Mode: 0o644, Size: int64(len(body)), ModTime: time.Unix(1700000000, 0)})
		tw.Write([]byte(body))
	}
	lnames := make([]string, 0, len(links))
	for n := range links {
		lnames = append(lnames, n)
	}
	sort.Strings(lnames)
	for _, n := range lnames {
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: top + "/" + n, Linkname: links[n], Mode: 0o777, ModTime: time.Unix(1700000000, 0)})
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}
