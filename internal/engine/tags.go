//go:build windows

package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"nextserver/internal/github"
	"nextserver/internal/store"
)

// Following tags (SPEC section 7, "Triggers"; docs/api.md 5.1 and 12.4): a
// GitHub site can deploy the newest tag matching a glob pattern instead of
// its branch head. The pattern is stored with the site (TagPattern); the
// poller watches the matching tags (autodeploy.go), and create, Deploy
// latest and an import's deploy take the newest matching tag.

// tagPatternIn validates a source's tag pattern ("" = follow the branch).
func tagPatternIn(src SourceInput, kind store.SourceKind) (string, error) {
	tp := strings.TrimSpace(src.TagPattern)
	if tp == "" {
		return "", nil
	}
	if kind != store.SourceGitHub {
		return "", fieldErr(CodeInvalidInput, "source.tagPattern", "Only sites from GitHub can follow tags.")
	}
	if !github.ValidTagPattern(tp) {
		return "", fieldErr(CodeInvalidInput, "source.tagPattern", "Enter a tag pattern such as v* or release-*.")
	}
	return tp, nil
}

// newestTag returns the newest tag of owner/repo matching pattern.
func (e *Engine) newestTag(ctx context.Context, repo, pattern string) (Tag, error) {
	tags, err := e.listTags(ctx, repo, pattern)
	if err != nil {
		return Tag{}, err
	}
	if len(tags) == 0 {
		return Tag{}, errf(CodeInvalidState, fmt.Sprintf("No tag of %s matches %s yet. Push one, or follow a branch instead.", repo, pattern))
	}
	return tags[0], nil
}

func (e *Engine) listTags(ctx context.Context, repo, pattern string) ([]Tag, error) {
	if e.o.GitHub == nil {
		return nil, errf(CodeInvalidState, "NextServer can't read tags from GitHub in this mode.")
	}
	owner, name, _ := strings.Cut(repo, "/")
	l, err := e.o.GitHub.ListTags(ctx, owner, name, pattern)
	if err != nil {
		var se sentenceError
		if errors.As(err, &se) && se.Sentence() != "" {
			return nil, errf(CodeSourceProblem, se.Sentence())
		}
		return nil, err
	}
	if l.Tags == nil {
		return []Tag{}, nil
	}
	return l.Tags, nil
}

// MatchingTags lists the tags of a GitHub repo ("https://github.com/o/r"
// or "o/r") matching pattern, newest first: the settings and add-site
// preview (docs/api.md 12.4).
func (e *Engine) MatchingTags(ctx context.Context, repo, pattern string) ([]Tag, error) {
	repo = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(repo), "https://github.com/"), "/")
	if strings.Count(repo, "/") != 1 {
		return nil, fieldErr(CodeInvalidInput, "repo", "Enter a GitHub repo, like acme/shop.")
	}
	pattern = strings.TrimSpace(pattern)
	if !github.ValidTagPattern(pattern) {
		return nil, fieldErr(CodeInvalidInput, "pattern", "Enter a tag pattern such as v* or release-*.")
	}
	return e.listTags(ctx, repo, pattern)
}
