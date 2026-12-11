//go:build windows

package engine

import (
	"context"
	"errors"
	"strings"

	"nextserver/internal/store"
)

// SetSiteLabel changes how a site is shown: its display name and group.
// Nil fields are left as they are. The site's name (its identity for the
// service, folders and .localhost address) does not change.
func (e *Engine) SetSiteLabel(ctx context.Context, name string, displayName, group *string) (Site, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Site{}, err
	}
	l, err := e.st.GetSiteLabel(ctx, s.ID)
	if err != nil {
		return Site{}, err
	}
	if displayName != nil {
		if l.DisplayName, err = store.NormaliseLabel(*displayName); err != nil {
			return Site{}, fieldErr(CodeInvalidInput, "displayName", "Use up to 60 characters, without control characters.")
		}
		if l.DisplayName == s.Name {
			l.DisplayName = ""
		}
	}
	if group != nil {
		if l.Group, err = store.NormaliseLabel(*group); err != nil {
			return Site{}, fieldErr(CodeInvalidInput, "group", "Use up to 60 characters, without control characters.")
		}
		// Reuse the spelling of an existing group typed in another case.
		if l.Group != "" {
			if existing := e.findGroup(ctx, l.Group); existing != "" {
				l.Group = existing
			}
		}
	}
	if _, err := e.st.SetSiteLabel(ctx, l); err != nil {
		return Site{}, err
	}
	e.notify.siteChanged(s.Name, e.publishSite)
	return e.siteView(ctx, s)
}

// findGroup returns the stored spelling of group (case-insensitive), or "".
func (e *Engine) findGroup(ctx context.Context, group string) string {
	sites, err := e.st.ListSites(ctx)
	if err != nil {
		return ""
	}
	for _, s := range sites {
		if l, err := e.st.GetSiteLabel(ctx, s.ID); err == nil && l.Group != "" && equalFold(l.Group, group) {
			return l.Group
		}
	}
	return ""
}

// RenameGroup renames a group ("" as the new name ungroups its sites).
func (e *Engine) RenameGroup(ctx context.Context, from, to string) error {
	if _, err := store.NormaliseLabel(to); err != nil {
		return fieldErr(CodeInvalidInput, "to", "Use up to 60 characters, without control characters.")
	}
	ids, err := e.st.RenameSiteGroup(ctx, from, to)
	if err != nil {
		return fieldErr(CodeInvalidInput, "from", "There is no group with that name.")
	}
	if len(ids) == 0 {
		return errf(CodeNotFound, "There is no group with that name.")
	}
	for _, id := range ids {
		s, err := e.st.GetSite(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err == nil {
			e.notify.siteChanged(s.Name, e.publishSite)
		}
	}
	return nil
}

func equalFold(a, b string) bool { return strings.EqualFold(a, b) }
