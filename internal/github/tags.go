package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Following tags (SPEC section 7, "Triggers"): a GitHub site can deploy
// the newest tag whose name matches a glob pattern (v*, release-*)
// instead of its branch head.
//
//   - The tags are read with GET /repos/{owner}/{repo}/git/matching-refs/
//     tags/<prefix> (prefix: the pattern up to its first wildcard), with an
//     ETag: an unchanged list is a 304, which costs no rate limit.
//   - The pattern is matched against the whole tag name with path.Match
//     (* matches any run of characters except /, ? one character, [...] a
//     class).
//   - Newest is by the tagged commit's date, newest first; tags of the
//     same date by name, semver-aware (v1.10.0 after v1.9.0, 1.0.0 after
//     1.0.0-rc.2), highest first.
//   - Each tag's commit and date is one request (GET commits/<tag>, which
//     follows annotated tags), remembered per tag object, so only new tags
//     cost requests. At most MaxResolvedTags (by name, highest first) are
//     resolved per answer, so a repo with thousands of tags stays cheap.

// MaxResolvedTags bounds how many matching tags are dated per answer.
const MaxResolvedTags = 30

// Tag is a matching tag with its commit.
type Tag struct {
	Name        string    `json:"name"`
	SHA         string    `json:"sha"` // the tagged commit (40 hex)
	CommittedAt time.Time `json:"committedAt"`
}

// TagList is an answer about a repo's matching tags, newest first.
type TagList struct {
	Tags        []Tag
	ETag        string
	NotModified bool // nothing changed since etag (Tags is empty)
}

// ValidTagPattern reports whether p can be used as a tag pattern: a glob
// path.Match accepts, without spaces, slashes at the ends or "..", at most
// 100 characters.
func ValidTagPattern(p string) bool {
	if p == "" || len(p) > 100 || strings.ContainsAny(p, " \t\r\n\\~^:") || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, "..") {
		return false
	}
	_, err := path.Match(p, "x")
	return err == nil
}

// MatchTag reports whether tag name matches pattern.
func MatchTag(pattern, name string) bool {
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}

// tagPrefix is the literal start of pattern (before its first wildcard).
func tagPrefix(pattern string) string {
	if i := strings.IndexAny(pattern, "*?[\\"); i >= 0 {
		return pattern[:i]
	}
	return pattern
}

// tagRef is one entry of matching-refs.
type tagRef struct {
	Name string
	Obj  string // the tag or commit object
}

// MatchingTagRefs lists the tags starting with prefix, conditionally on
// etag (a 304 costs no rate limit).
func (c *Client) MatchingTagRefs(ctx context.Context, token, owner, repo, prefix, etag string) (refs []tagRef, newETag string, notModified bool, err error) {
	p := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/git/matching-refs/tags"
	if prefix != "" {
		parts := strings.Split(prefix, "/")
		for i, s := range parts {
			parts[i] = url.PathEscape(s)
		}
		p += "/" + strings.Join(parts, "/")
	}
	p += "?per_page=100"
	resp, err := c.do(ctx, token, http.MethodGet, p, "", etag)
	if err != nil {
		return nil, "", false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotModified:
		return nil, etag, true, nil
	case http.StatusOK:
	default:
		return nil, "", false, ResponseError(resp, fmt.Sprintf("The repo %s/%s does not exist, or NextServer may not read it.", owner, repo))
	}
	var page []struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&page); err != nil {
		return nil, "", false, &APIError{Kind: KindServer, Message: "GitHub sent an answer NextServer could not read.", cause: err.Error()}
	}
	for _, r := range page {
		refs = append(refs, tagRef{Name: strings.TrimPrefix(r.Ref, "refs/tags/"), Obj: r.Object.SHA})
	}
	// Further pages (rare: over 100 tags with this prefix) are read
	// without an ETag; the first page's ETag still tells a change.
	newETag = resp.Header.Get("ETag")
	for next := nextLink(resp.Header); next != ""; {
		r2, err := c.do(ctx, token, http.MethodGet, next, "", "")
		if err != nil {
			return nil, "", false, err
		}
		if r2.StatusCode != http.StatusOK {
			e := ResponseError(r2, "GitHub could not list the tags.")
			r2.Body.Close()
			return nil, "", false, e
		}
		var more []struct {
			Ref    string `json:"ref"`
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		err = json.NewDecoder(io.LimitReader(r2.Body, 16<<20)).Decode(&more)
		next = nextLink(r2.Header)
		r2.Body.Close()
		if err != nil {
			return nil, "", false, &APIError{Kind: KindServer, Message: "GitHub sent an answer NextServer could not read.", cause: err.Error()}
		}
		for _, r := range more {
			refs = append(refs, tagRef{Name: strings.TrimPrefix(r.Ref, "refs/tags/"), Obj: r.Object.SHA})
		}
	}
	return refs, newETag, false, nil
}

// CommitOf returns the commit ref names (a tag, branch or SHA; annotated
// tags are followed) and its committer date.
func (c *Client) CommitOf(ctx context.Context, token, owner, repo, ref string) (string, time.Time, error) {
	var out struct {
		SHA    string `json:"sha"`
		Commit struct {
			Committer struct {
				Date time.Time `json:"date"`
			} `json:"committer"`
		} `json:"commit"`
	}
	parts := strings.Split(ref, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	p := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/commits/" + strings.Join(parts, "/")
	if _, err := c.getJSON(ctx, token, p, "GitHub doesn't have "+ref+".", &out); err != nil {
		return "", time.Time{}, err
	}
	return out.SHA, out.Commit.Committer.Date, nil
}

// CompareTagNames orders tag names semver-aware: -1 when a < b. A leading
// v is ignored; numbers compare by value; a version without a pre-release
// part (1.0.0) is above the same version with one (1.0.0-rc.2).
func CompareTagNames(a, b string) int {
	ta, tb := strings.TrimPrefix(strings.TrimPrefix(a, "v"), "V"), strings.TrimPrefix(strings.TrimPrefix(b, "v"), "V")
	ca, pa, hasA := strings.Cut(ta, "-")
	cb, pb, hasB := strings.Cut(tb, "-")
	if c := naturalCompare(ca, cb); c != 0 {
		return c
	}
	switch {
	case hasA && !hasB:
		return -1
	case !hasA && hasB:
		return 1
	}
	if c := naturalCompare(pa, pb); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

// naturalCompare compares strings with runs of digits as numbers.
func naturalCompare(a, b string) int {
	for a != "" && b != "" {
		da, db := digits(a), digits(b)
		switch {
		case da > 0 && db > 0:
			na, _ := strconv.ParseUint(strings.TrimLeft(a[:da], "0")+"0", 10, 64)
			nb, _ := strconv.ParseUint(strings.TrimLeft(b[:db], "0")+"0", 10, 64)
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			a, b = a[da:], b[db:]
		default:
			if a[0] != b[0] {
				if a[0] < b[0] {
					return -1
				}
				return 1
			}
			a, b = a[1:], b[1:]
		}
	}
	switch {
	case a == "" && b == "":
		return 0
	case a == "":
		return -1
	}
	return 1
}

func digits(s string) int {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}

// SortTags orders tags newest first: by commit date, then by name,
// semver-aware, highest first.
func SortTags(tags []Tag) {
	sort.SliceStable(tags, func(i, j int) bool {
		if !tags[i].CommittedAt.Equal(tags[j].CommittedAt) {
			return tags[i].CommittedAt.After(tags[j].CommittedAt)
		}
		return CompareTagNames(tags[i].Name, tags[j].Name) > 0
	})
}

// tagCache remembers each tag object's commit and date.
type tagCache struct {
	mu sync.Mutex
	m  map[string]Tag // owner/repo\x00tag\x00object -> resolved
}

var resolvedTags = &tagCache{m: map[string]Tag{}}

// tagsWith lists the tags matching pattern with token ("" anonymous),
// newest first; etag makes it conditional.
func (m *Manager) tagsWith(ctx context.Context, tok, owner, repo, pattern, etag string) (TagList, error) {
	return ListTags(ctx, m.c, tok, owner, repo, pattern, etag)
}

// ListTags lists the tags of owner/repo matching pattern through c with
// token ("" anonymous), newest first; etag makes it conditional.
func ListTags(ctx context.Context, c *Client, tok, owner, repo, pattern, etag string) (TagList, error) {
	refs, newETag, notModified, err := c.MatchingTagRefs(ctx, tok, owner, repo, tagPrefix(pattern), etag)
	if err != nil {
		return TagList{}, err
	}
	if notModified {
		return TagList{ETag: newETag, NotModified: true}, nil
	}
	var match []tagRef
	for _, r := range refs {
		if MatchTag(pattern, r.Name) {
			match = append(match, r)
		}
	}
	sort.SliceStable(match, func(i, j int) bool { return CompareTagNames(match[i].Name, match[j].Name) > 0 })
	if len(match) > MaxResolvedTags {
		match = match[:MaxResolvedTags]
	}
	out := TagList{Tags: []Tag{}, ETag: newETag}
	repoKey := strings.ToLower(owner + "/" + repo)
	for _, r := range match {
		key := repoKey + "\x00" + r.Name + "\x00" + r.Obj
		resolvedTags.mu.Lock()
		t, ok := resolvedTags.m[key]
		resolvedTags.mu.Unlock()
		if !ok {
			sha, at, err := c.CommitOf(ctx, tok, owner, repo, r.Name)
			if err != nil {
				if IsKind(err, KindNotFound) {
					continue // deleted meanwhile, or not a commit
				}
				return TagList{}, err
			}
			t = Tag{Name: r.Name, SHA: sha, CommittedAt: at}
			resolvedTags.mu.Lock()
			if len(resolvedTags.m) > 20000 {
				resolvedTags.m = map[string]Tag{}
			}
			resolvedTags.m[key] = t
			resolvedTags.mu.Unlock()
		}
		out.Tags = append(out.Tags, t)
	}
	SortTags(out.Tags)
	return out, nil
}

// Tags lists a repository's tags matching pattern, newest first (see the
// top of this file). Not connected, it reads a public repository
// anonymously; etag "" asks unconditionally.
func (m *Manager) Tags(ctx context.Context, owner, repo, pattern, etag string) (TagList, error) {
	if !ValidTagPattern(pattern) {
		return TagList{}, &Error{Kind: KindInvalidInput, Message: "Enter a tag pattern such as v* or release-*."}
	}
	var out TagList
	call := func(tok string) error {
		var err error
		out, err = m.tagsWith(ctx, tok, owner, repo, pattern, etag)
		return err
	}
	m.mu.Lock()
	connected := m.state == StateConnected
	m.mu.Unlock()
	var err error
	if connected {
		err = m.withToken(ctx, call)
	} else {
		err = call("")
		m.noteRate(err)
	}
	if err != nil {
		if IsKind(err, KindNotFound) {
			return TagList{}, &Error{Kind: KindNotFoundErr, Message: "This repo does not exist, or NextServer may not read it."}
		}
		var ge *Error
		if errors.As(err, &ge) {
			return TagList{}, err
		}
		return TagList{}, repoErr(err)
	}
	return out, nil
}

// WatchTags probes a repo's matching tags for auto-deploy, conditionally on
// etag. It needs a connection, like BranchHead.
func (m *Manager) WatchTags(ctx context.Context, owner, repo, pattern, etag string) (TagList, error) {
	var out TagList
	err := m.withToken(ctx, func(tok string) error {
		var err error
		out, err = m.tagsWith(ctx, tok, owner, repo, pattern, etag)
		return err
	})
	return out, err
}
