package github

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Repo access states (RepoAccess.State).
const (
	AccessOK          = "ok"            // signed in and the repo can be read
	AccessNotSignedIn = "not_signed_in" // not connected, or GitHub needs a new sign-in
	AccessNoAccess    = "no_access"     // signed in, but the repo isn't among those NextServer may read
	AccessNotFound    = "not_found"     // the repo doesn't exist
	// AccessBranchMissing: the repo can be read, but the branch no longer
	// exists on GitHub.
	AccessBranchMissing = "branch_missing"
	AccessError         = "error" // GitHub couldn't be asked (network, rate limit, single sign-on)
)

// How the local commit relates to the branch head (RepoAccess.Relation).
const (
	RelationSame         = "same"
	RelationLocalBehind  = "local_behind"
	RelationLocalAheadOr = "local_ahead_or_different"
	RelationUnknown      = "unknown"
)

// RepoAccess is whether NextServer can deploy owner/repo's branch from
// GitHub and watch it, checked without downloading anything.
type RepoAccess struct {
	State string
	// Message is one plain sentence for the user ("" when State is ok and
	// nothing needs saying).
	Message string
	// InstallURL is where the user chooses the repos the app may read
	// (no_access with an app sign-in; not_signed_in: ""), else "".
	InstallURL string
	// CanDeploy: the code can be fetched now (ok, or a public repo while
	// NextServer isn't signed in: deploys work, automatic deploys wait for
	// a sign-in).
	CanDeploy bool
	// BranchHead is the branch's head commit ("" when the branch is not
	// given or could not be read).
	BranchHead string
	// Relation is how localCommit relates to BranchHead.
	Relation string
	// DefaultBranch is the repo's default branch once the repo could be
	// read, else "".
	DefaultBranch string
}

// RepoAccess checks whether owner/repo (and branch, if given) can be read
// with the current connection, and how localCommit (if given) relates to
// the branch head: a repository lookup, a branch probe and, when the two
// commits differ, one comparison. Without a connection the repository is
// looked up anonymously (public repositories still deploy). Nothing is
// downloaded. It never returns a token or an error: failures are State
// "error" with GitHub's sentence.
func (m *Manager) RepoAccess(ctx context.Context, owner, repo, branch, localCommit string) RepoAccess {
	full := owner + "/" + repo
	out := RepoAccess{Relation: RelationUnknown}
	m.mu.Lock()
	state, method := m.state, m.cfg.Method
	installs := append([]Installation{}, m.installs...)
	limited := m.o.Now().Before(m.rateUntil)
	until := m.rateUntil
	slug := m.o.AppSlug
	m.mu.Unlock()
	if limited {
		out.State = AccessError
		out.Message = fmt.Sprintf("GitHub's request limit was reached; check again after %s.", until.Local().Format("15:04"))
		return out
	}
	connected := state == StateConnected
	// call runs fn with the token when connected, else anonymously.
	call := func(fn func(tok string) error) error {
		if connected {
			return m.withToken(ctx, fn)
		}
		err := fn("")
		m.noteRate(err)
		return err
	}
	fail := func(err error) RepoAccess {
		out.State = AccessError
		switch {
		case errors.Is(err, ErrNeedsSignIn):
			out.State, out.Message = AccessNotSignedIn, "GitHub needs you to sign in again before NextServer can read "+full+"."
		case errors.Is(err, ErrNotConnected):
			out.State, out.Message = AccessNotSignedIn, "NextServer isn't signed in to GitHub."
		default:
			if e, ok := AsAPIError(err); ok {
				out.Message = e.Message
			} else if ctx.Err() != nil {
				out.Message = "The check was cancelled."
			} else {
				out.Message = "NextServer couldn't ask GitHub about " + full + "."
			}
		}
		return out
	}

	err := call(func(tok string) error {
		r, err := m.c.GetRepo(ctx, tok, owner, repo)
		out.DefaultBranch = r.DefaultBranch
		return err
	})
	switch {
	case err == nil:
	case IsKind(err, KindNotFound):
		switch {
		case !connected && state == StateNeedsSignIn:
			out.State, out.Message = AccessNotSignedIn, "GitHub needs you to sign in again before NextServer can read "+full+"."
		case !connected:
			out.State, out.Message = AccessNotSignedIn, "NextServer isn't signed in to GitHub, so it can only read public repos, and "+full+" isn't one it can see. Connect GitHub to deploy from it."
		case method == MethodToken:
			out.State, out.Message = AccessNoAccess, "The GitHub token NextServer uses can't read "+full+". Give the token access to it on GitHub (or check that the repo still exists), then check again."
		default:
			var on *Installation
			for i := range installs {
				if strings.EqualFold(installs[i].Account, owner) {
					on = &installs[i]
				}
			}
			if on != nil && on.Selection == "all" && !on.Suspended {
				out.State, out.Message = AccessNotFound, full+" doesn't exist on GitHub any more, or it was renamed."
				return out
			}
			out.State, out.Message = AccessNoAccess, "NextServer can't see "+full+" yet. Choose it in NextServer's GitHub app on GitHub, then check again. If the repo was renamed or deleted, import from the folder instead."
			out.InstallURL = InstallURL(slug)
			if on != nil && on.ManageURL != "" {
				out.InstallURL = on.ManageURL
			}
		}
		return out
	default:
		return fail(err)
	}

	// The repository can be read.
	out.CanDeploy = true
	if connected {
		out.State = AccessOK
	} else if state == StateNeedsSignIn {
		out.State, out.Message = AccessNotSignedIn, full+" is public, so NextServer can deploy it, but GitHub needs you to sign in again before NextServer can watch it for pushes."
	} else {
		out.State, out.Message = AccessNotSignedIn, full+" is public, so NextServer can deploy it, but it watches for pushes only while signed in to GitHub. Connect GitHub to deploy automatically on push."
	}
	if branch == "" {
		return out
	}
	err = call(func(tok string) error {
		h, err := m.c.BranchHead(ctx, tok, owner, repo, branch, "")
		out.BranchHead = h.SHA
		return err
	})
	if err != nil {
		out.CanDeploy, out.BranchHead = false, ""
		if IsKind(err, KindNotFound) {
			out.State, out.Message = AccessBranchMissing, "The branch "+branch+" no longer exists on GitHub."
			return out
		}
		return fail(err)
	}
	if localCommit == "" {
		return out
	}
	if strings.EqualFold(localCommit, out.BranchHead) {
		out.Relation = RelationSame
		return out
	}
	var status string
	err = call(func(tok string) error {
		var err error
		status, err = m.c.Compare(ctx, tok, owner, repo, localCommit, out.BranchHead)
		return err
	})
	switch {
	case err == nil:
		switch status {
		case "ahead": // the branch is ahead of the local commit
			out.Relation = RelationLocalBehind
		case "identical":
			out.Relation = RelationSame
		case "behind", "diverged":
			out.Relation = RelationLocalAheadOr
		}
	case IsKind(err, KindNotFound):
		// GitHub doesn't have the local commit: it was never pushed.
		out.Relation = RelationLocalAheadOr
	}
	return out
}
