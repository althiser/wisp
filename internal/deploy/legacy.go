//go:build windows

package deploy

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"nextserver/internal/proc"
)

// Older build tools (SPEC section 7, "Older build tools"): webpack 4, and
// with it Create React App 3 and 4, Vue CLI 4 and Next.js 11 and older,
// hash with MD4, which the OpenSSL 3 in Node 17 and later turns off. Their
// build fails with "error:0308010C:digital envelope routines::unsupported"
// (ERR_OSSL_EVP_UNSUPPORTED). Node's --openssl-legacy-provider turns it back
// on. NextServer adds it to NODE_OPTIONS and runs the build once more; if
// that works, the site keeps the setting (store.Site.LegacyOpenSSL) and
// later deploys use it from the start.

// LegacyOpenSSLOption is the Node option that turns the legacy OpenSSL
// provider on.
const LegacyOpenSSLOption = "--openssl-legacy-provider"

// legacyOpenSSLFailure is a build failure that names OpenSSL's refusal of
// a legacy hash.
type legacyOpenSSLFailure struct{ err error }

func (e *legacyOpenSSLFailure) Error() string { return e.err.Error() }
func (e *legacyOpenSSLFailure) Unwrap() error { return e.err }

// legacyOpenSSLError reports whether build output shows the error.
func legacyOpenSSLError(text string) bool {
	return strings.Contains(text, "ERR_OSSL_EVP_UNSUPPORTED") || strings.Contains(text, "0308010C")
}

// nodeMajor returns the major version of "v26.13.1" (0 if unknown).
func nodeMajor(v string) int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexByte(v, '.'); i >= 0 {
		v = v[:i]
	}
	n, _ := strconv.Atoi(v)
	return n
}

// legacyOpenSSLSupported: Node 17 and later know the option (and need it);
// older Node rejects it in NODE_OPTIONS and never has the problem.
func legacyOpenSSLSupported(nodeVersion string) bool { return nodeMajor(nodeVersion) >= 17 }

// hasLegacyOpenSSL reports whether env's NODE_OPTIONS has the option.
func hasLegacyOpenSSL(env *proc.Env) bool {
	v, _ := env.Get("NODE_OPTIONS")
	for _, f := range strings.Fields(v) {
		if f == LegacyOpenSSLOption {
			return true
		}
	}
	return false
}

// withLegacyOpenSSL appends the option to NODE_OPTIONS (keeping the
// site's own options) unless it is there.
func withLegacyOpenSSL(env *proc.Env) {
	if !hasLegacyOpenSSL(env) {
		env.AppendSpaced("NODE_OPTIONS", LegacyOpenSSLOption)
	}
}

// legacyOpenSSLRecovery retries a build that failed on OpenSSL's legacy
// hash refusal with the option in NODE_OPTIONS.
func (j *job) legacyOpenSSLRecovery(b *built) recovery {
	return recovery{
		match: func(err error) bool {
			var lf *legacyOpenSSLFailure
			if b.legacy || !errors.As(err, &lf) || !legacyOpenSSLSupported(b.ts.node.Version) || b.env == nil {
				return false
			}
			b.legacy = true
			return true
		},
		start: "This project uses an older build tool (such as webpack 4) that Node " + strings.TrimPrefix(b.ts.node.Version, "v") +
			" refuses to run as it is; NextServer is running the build again with NODE_OPTIONS=" + LegacyOpenSSLOption + ", which lets it work.",
		prepare: func(ctx context.Context) error {
			env := b.env.Clone()
			withLegacyOpenSSL(env)
			b.env = env
			if b.installed != nil {
				return restore(ctx, b.rel.Folder, b.installed, false)
			}
			return nil
		},
		couldNot: "NextServer could not prepare the build again",
		remember: j.legacyOpenSSLFromNowOn,
	}
}

// legacyOpenSSLFromNowOn turns the site's setting on after a build that
// only worked with the option.
func (j *job) legacyOpenSSLFromNowOn(ctx context.Context) {
	s, err := j.d.o.Store.GetSite(ctx, j.site.ID)
	if err != nil {
		return
	}
	if !s.LegacyOpenSSL {
		s.LegacyOpenSSL = true
		if _, err := j.d.o.Store.UpdateSite(ctx, s); err != nil {
			j.d.log.Warn("turn on legacy OpenSSL", "site", s.Name, "err", err)
			return
		}
	}
	j.sys(`The build worked that way, so "Older build tools" is now on for this site (site Settings, under Source): later deploys use it from the start.`)
}
