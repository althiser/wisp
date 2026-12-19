//go:build windows

package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"wisp/internal/detect"
	"wisp/internal/dotenv"
	"wisp/internal/store"
)

// ParseEnv parses pasted .env text (POST /api/env/parse). Nothing is
// stored.
func ParseEnv(text string) ParsedEnv {
	res := dotenv.Parse(text)
	out := ParsedEnv{Vars: []KeyValue{}, Invalid: []InvalidLine{}}
	for _, v := range res.Vars {
		out.Vars = append(out.Vars, KeyValue{Key: v.Key, Value: v.Value})
	}
	for _, b := range res.Invalid {
		out.Invalid = append(out.Invalid, InvalidLine{Line: b.Line, Reason: b.Reason})
	}
	return out
}

// buildTimeKey reports whether changing k needs a rebuild on a site of type
// t (docs/api.md section 5.6).
func buildTimeKey(t store.SiteType, k string) bool {
	switch t {
	case store.SiteStatic:
		return true
	case store.SiteNext:
		return strings.HasPrefix(k, "NEXT_PUBLIC_")
	}
	return false
}

func (e *Engine) envList(ctx context.Context, s store.Site) (EnvList, error) {
	vars, err := e.st.ListEnvVars(ctx, s.ID)
	if err != nil {
		return EnvList{}, err
	}
	out := EnvList{Vars: []EnvVar{}}
	for _, v := range vars {
		out.Vars = append(out.Vars, EnvVar{Key: v.Key, BuildTime: buildTimeKey(s.Type, v.Key), UpdatedAt: T(v.UpdatedAt)})
	}
	if pm := parseSiteMeta(s.Meta).Pending; pm != nil {
		out.Pending = &Pending{Action: pm.Action, Reasons: append([]string{}, pm.Reasons...)}
	}
	return out, nil
}

// ListEnv lists the site's variables without values.
func (e *Engine) ListEnv(ctx context.Context, name string) (EnvList, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return EnvList{}, err
	}
	return e.envList(ctx, s)
}

// RevealEnv returns one variable's value.
func (e *Engine) RevealEnv(ctx context.Context, name, key string) (string, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return "", err
	}
	vars, err := e.st.ListEnvVars(ctx, s.ID)
	if err != nil {
		return "", err
	}
	for _, v := range vars {
		if v.Key == key {
			pt, err := e.o.Secrets.Open(v.Ciphertext, envAAD(s.ID, key))
			if err != nil {
				return "", fmt.Errorf("decrypt variable %s: %w", key, err)
			}
			return string(pt), nil
		}
	}
	return "", errf(CodeNotFound, "There is no variable with that name.")
}

// PatchEnv sets and deletes variables (validated first, then applied) and
// records the pending restart or rebuild. It returns the new list and the
// changed keys that need a rebuild. Setting a key to its current value or
// deleting a missing key is not a change.
func (e *Engine) PatchEnv(ctx context.Context, name string, p EnvPatch) (EnvList, []string, error) {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return EnvList{}, nil, err
	}
	rebuild, err := e.applyEnv(ctx, &s, p, nil)
	if err != nil {
		return EnvList{}, nil, err
	}
	list, err := e.envList(ctx, s)
	return list, rebuild, err
}

// SetDatabaseVar binds a connection change to the site that requested it.
// A move commits its server records with the variable. No fallible reads
// follow the commit: callers discard the candidate database on error.
func (e *Engine) SetDatabaseVar(ctx context.Context, name string, siteID int64, key, value string, move *store.DatabaseMove) error {
	unlock := e.lockSite(name)
	defer unlock()
	s, err := e.getSite(ctx, name)
	if err != nil {
		return err
	}
	if s.ID != siteID {
		return errf(CodeNotFound, "The original site no longer exists.")
	}
	_, err = e.applyEnv(ctx, &s, EnvPatch{Set: map[string]string{key: value}}, move)
	return err
}

// applyEnv runs under the site lock and publishes only committed changes.
func (e *Engine) applyEnv(ctx context.Context, s *store.Site, p EnvPatch, move *store.DatabaseMove) ([]string, error) {
	if err := validateEnv(p.Set, "set."); err != nil {
		return nil, err
	}
	for i, k := range p.Delete {
		if _, both := p.Set[k]; both {
			return nil, fieldErr(CodeInvalidInput, fmt.Sprintf("delete.%d", i), fmt.Sprintf("%s is both set and deleted.", k))
		}
	}
	cur, err := e.st.ListEnvVars(ctx, s.ID)
	if err != nil {
		return nil, err
	}
	have := map[string]store.EnvVar{}
	for _, v := range cur {
		have[v.Key] = v
	}
	var changed []string
	patch := store.EnvPatch{SiteID: s.ID}
	keys := make([]string, 0, len(p.Set))
	for k := range p.Set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := p.Set[k]
		if old, ok := have[k]; ok {
			if pt, err := e.o.Secrets.Open(old.Ciphertext, envAAD(s.ID, k)); err == nil && string(pt) == v {
				continue
			}
		}
		ct, err := e.o.Secrets.Seal([]byte(v), envAAD(s.ID, k))
		if err != nil {
			return nil, err
		}
		patch.Set = append(patch.Set, store.EnvVar{Key: k, Ciphertext: ct})
		changed = append(changed, k)
	}
	for _, k := range p.Delete {
		if _, ok := have[k]; ok {
			patch.Delete = append(patch.Delete, k)
			changed = append(changed, k)
		}
	}
	rebuildKeys := []string{}
	for _, k := range changed {
		if buildTimeKey(s.Type, k) {
			rebuildKeys = append(rebuildKeys, k)
		}
	}
	sm := parseSiteMeta(s.Meta)
	// A hidden name given a value is no longer hidden.
	unhid := false
	if len(sm.EnvHidden) > 0 {
		var keep []string
		for _, k := range sm.EnvHidden {
			if _, set := p.Set[k]; set {
				unhid = true
				continue
			}
			keep = append(keep, k)
		}
		sm.EnvHidden = keep
	}
	if len(changed) > 0 || unhid {
		if len(changed) > 0 {
			switch {
			case len(rebuildKeys) > 0 && s.CurrentReleaseID != 0:
				sm.addPending("rebuild", "env")
			case len(rebuildKeys) < len(changed) && e.processLive(s.Name):
				sm.addPending("restart", "env")
			}
		}
		s.Meta = sm.encode()
		patch.Meta = &s.Meta
	}
	if move != nil {
		err = e.st.CommitDatabaseMove(ctx, *move, patch)
	} else if patch.Meta != nil {
		err = e.st.ApplyEnvPatch(ctx, patch)
	}
	if err != nil {
		return nil, err
	}
	if patch.Meta != nil {
		e.notify.siteChanged(s.Name, e.publishSite)
	}
	return rebuildKeys, nil
}

// SetHiddenEnv replaces the names the site's environment page hides
// (section 8 "PUT /api/sites/{name}/env/hidden"). Names that are not in
// the example file, that the site has a value for, or that WISP
// supplies are dropped silently. It returns the updated site.
func (e *Engine) SetHiddenEnv(ctx context.Context, name string, names []string) (Site, error) {
	unlock := e.lockSite(name)
	s, err := e.getSite(ctx, name)
	if err != nil {
		unlock()
		return Site{}, err
	}
	sm := parseSiteMeta(s.Meta)
	vars, err := e.st.ListEnvVars(ctx, s.ID)
	if err != nil {
		unlock()
		return Site{}, err
	}
	have := map[string]bool{}
	for _, v := range vars {
		have[strings.ToUpper(v.Key)] = true
	}
	sup := e.supplies(ctx, s.ID)
	var keep []string
	for _, k := range keepNames(sm.EnvExample.Names(), names) {
		if !have[strings.ToUpper(k)] && !providedEnv(k, sup) {
			keep = append(keep, k)
		}
	}
	before := sm.encode()
	sm.EnvHidden = keep
	if after := sm.encode(); after != before {
		if err := e.st.SetSiteMeta(ctx, s.ID, after); err != nil {
			unlock()
			return Site{}, err
		}
	}
	unlock()
	e.notify.siteChanged(name, e.publishSite)
	return e.GetSite(ctx, name)
}

// Variables returns every variable of a site with its value (secrets
// export). Never log the result.
func (e *Engine) Variables(ctx context.Context, name string) (map[string]string, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return nil, err
	}
	return envSource{e}.SiteVars(ctx, s)
}

// ImportEnvFiles copies the values of a folder site's real env files (in
// its app folder and the source top; detect.ReadEnvFiles picks the best
// file for a name set in several) into the site's variables. Names the
// site already has keep their value unless overwrite is set. Values are
// never logged.
func (e *Engine) ImportEnvFiles(ctx context.Context, name string, overwrite bool) (EnvImportResult, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return EnvImportResult{}, err
	}
	if s.SourceKind != store.SourceLocal {
		return EnvImportResult{}, errf(CodeInvalidState, "Only sites from a folder on this PC have env files to use.")
	}
	vals := detect.ReadEnvFiles(s.SourceLocation, s.RootDir)
	if len(vals) == 0 {
		return EnvImportResult{}, errf(CodeNotFound, "There are no env files with settings in the site's folder.")
	}
	cur, err := e.st.ListEnvVars(ctx, s.ID)
	if err != nil {
		return EnvImportResult{}, err
	}
	have := map[string]bool{}
	for _, v := range cur {
		have[strings.ToUpper(v.Key)] = true
	}
	sup := e.supplies(ctx, s.ID)
	set := map[string]string{}
	res := EnvImportResult{Imported: []EnvImported{}, Kept: []string{}}
	names := make([]string, 0, len(vals))
	for k := range vals {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v := vals[k]
		if validateEnv(map[string]string{k: v.Value}, "") != nil {
			continue
		}
		// A development file's NODE_ENV, or its DATABASE_URL when the site
		// has a managed database (REDIS_URL while its Redis is on), must not
		// replace what WISP supplies.
		if providedEnv(k, sup) {
			continue
		}
		if have[strings.ToUpper(k)] && !overwrite {
			res.Kept = append(res.Kept, k)
			continue
		}
		set[k] = v.Value
		res.Imported = append(res.Imported, EnvImported{Name: k, File: v.File, Folder: nullStr(v.Folder)})
	}
	list, rebuild, err := e.PatchEnv(ctx, name, EnvPatch{Set: set})
	if err != nil {
		return EnvImportResult{}, err
	}
	// The files may have changed since the last deploy read them.
	fresh := detect.FindEnvFiles(s.SourceLocation, s.RootDir)
	unlock := e.lockSite(name)
	if cur, err := e.st.GetSite(ctx, s.ID); err == nil {
		sm := parseSiteMeta(cur.Meta)
		sm.EnvChecked, sm.EnvFiles = true, fresh
		e.st.SetSiteMeta(ctx, s.ID, sm.encode())
	}
	unlock()
	e.notify.siteChanged(name, e.publishSite)
	res.EnvList, res.RebuildKeys = list, rebuild
	return res, nil
}
