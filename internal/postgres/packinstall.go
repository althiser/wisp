//go:build windows

package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"nextserver/internal/store"
	"nextserver/internal/tools"
)

// PackFetcher downloads a file and checks its SHA-256 (normally
// *tools.Manager's Download).
type PackFetcher interface {
	Download(ctx context.Context, url, path, sha string, size int64, tool, version string, progress tools.ProgressFunc) error
}

// Packs returns the packs for a major version (0: every pack).
func (f *Manager) Packs(major int) []Pack {
	var out []Pack
	for _, p := range f.packs {
		if major == 0 || p.PGMajor == major {
			out = append(out, p)
		}
	}
	return out
}

// PackPlan is what installing a pack into a database will do: shown with
// the licence before the user agrees.
type PackPlan struct {
	Pack     Pack
	Database string
	Server   int
	// RestartNeeded: the pack must load at server start, so the server
	// restarts; Sites lose their database for that moment.
	RestartNeeded bool
	Sites         []string
	// Installed: the database already has the pack.
	Installed bool
}

// resolvePack finds the pack for a database: by ID, or by extension name
// for the database's server version.
func (f *Manager) resolvePack(ctx context.Context, dbName, pack string) (store.Database, *server, Pack, error) {
	d, err := f.o.Store.GetDatabase(ctx, dbName)
	if errors.Is(err, store.ErrNotFound) {
		return store.Database{}, nil, Pack{}, &Error{Kind: KindNotFound, Message: "There's no database with that name."}
	}
	if err != nil {
		return store.Database{}, nil, Pack{}, err
	}
	srv, err := f.serverOf(d)
	if err != nil {
		return d, nil, Pack{}, err
	}
	p, ok := packByID(f.packs, pack)
	if !ok {
		if p, ok = packFor(f.packs, pack, srv.major); !ok {
			if ms := majorsWith(f.packs, pack); len(ms) > 0 {
				return d, srv, Pack{}, &Error{Kind: KindPackMissing, Message: fmt.Sprintf("No Windows build of %s is available for PostgreSQL %d yet. There is one for PostgreSQL %d: move the database to that version first.", pack, srv.major, ms[0])}
			}
			return d, srv, Pack{}, &Error{Kind: KindPackMissing, Message: fmt.Sprintf("No Windows build of %s is available for PostgreSQL %d yet.", pack, srv.major)}
		}
	}
	if p.PGMajor != srv.major {
		return d, srv, Pack{}, &Error{Kind: KindPackMissing, Message: fmt.Sprintf("The %s pack %s is for PostgreSQL %d; this database is on PostgreSQL %d.", p.Name, p.Version, p.PGMajor, srv.major)}
	}
	return d, srv, p, nil
}

// sitesOn lists the sites whose databases live on a server.
func (f *Manager) sitesOn(ctx context.Context, major int) []string {
	dbs, _ := f.o.Store.ListDatabases(ctx)
	var out []string
	for _, d := range dbs {
		if d.SiteID == 0 || f.majorOf(d) != major {
			continue
		}
		if s, err := f.o.Store.GetSite(ctx, d.SiteID); err == nil {
			out = append(out, s.Name)
		}
	}
	sort.Strings(out)
	return out
}

func preloadList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// missingPreload lists the libraries the packs must preload that the
// server does not load yet.
func missingPreload(c config, packs []Pack) []string {
	have := preloadList(c.Preload)
	var out []string
	for _, p := range packs {
		if p.Preload != "" && !slices.Contains(have, p.Preload) && !slices.Contains(out, p.Preload) {
			out = append(out, p.Preload)
		}
	}
	return out
}

// PlanPack says what installing pack (an ID, or an extension name for the
// database's version) into a database does.
func (f *Manager) PlanPack(ctx context.Context, dbName, pack string) (PackPlan, error) {
	d, srv, p, err := f.resolvePack(ctx, dbName, pack)
	if err != nil {
		return PackPlan{}, err
	}
	plan := PackPlan{Pack: p, Database: d.Name, Server: srv.major, Installed: slices.Contains(d.Packs, p.ID)}
	if len(missingPreload(srv.config(), []Pack{p})) > 0 {
		plan.RestartNeeded = true
		plan.Sites = f.sitesOn(ctx, srv.major)
	}
	return plan, nil
}

// InstallPack installs a pack into a database: its files into the server's
// build (lib, share\extension, ...), then, when it must load at start,
// shared_preload_libraries and a restart of the server (only with
// confirmRestart; else a KindRestartRequired error naming the sites), then
// CREATE EXTENSION in the database. The database records the pack.
func (f *Manager) InstallPack(ctx context.Context, dbName, pack string, confirmRestart bool) (*Database, error) {
	f.opMu.Lock()
	defer f.opMu.Unlock()
	d, srv, p, err := f.resolvePack(ctx, dbName, pack)
	if err != nil {
		return nil, err
	}
	if srv.Status().State != StateRunning {
		return nil, invalidState(fmt.Sprintf("Start PostgreSQL %d first.", srv.major))
	}
	if err := f.installPackFiles(ctx, srv, []Pack{p}, confirmRestart); err != nil {
		return nil, err
	}
	if err := f.createExtension(ctx, srv, d.Name, p.Extension); err != nil {
		return nil, err
	}
	d.Packs = mergeIDs(d.Packs, []Pack{p})
	if err := f.o.Store.SetDatabasePacks(ctx, d.Name, d.Packs); err != nil {
		return nil, err
	}
	f.log.Info("installed extension pack", "database", d.Name, "pack", p.ID)
	out := srv.view(d)
	if d.SiteID != 0 {
		if s, err := f.o.Store.GetSite(ctx, d.SiteID); err == nil {
			f.publish(Event{Kind: EventDatabase, Site: s.Name, Database: out})
		}
	}
	return out, nil
}

// installPackFiles puts packs into a server: the restart question first
// (nothing is changed when it is refused), then download and copy, then
// the preload and restart. The caller holds f.opMu.
func (f *Manager) installPackFiles(ctx context.Context, srv *server, packs []Pack, confirmRestart bool) error {
	c := srv.config()
	need := missingPreload(c, packs)
	if len(need) > 0 && !confirmRestart {
		var names []string
		for _, p := range packs {
			if slices.Contains(need, p.Preload) {
				names = append(names, p.Name)
			}
		}
		sites := f.sitesOn(ctx, srv.major)
		msg := fmt.Sprintf("%s must load when PostgreSQL %d starts, so the server restarts", strings.Join(names, " and "), srv.major)
		if len(sites) > 0 {
			msg += " and these sites lose their database for a moment: " + strings.Join(sites, ", ")
		}
		return &Error{Kind: KindRestartRequired, Message: msg + ".", Sites: sites}
	}
	pg, ok := srv.installed()
	if !ok {
		return invalidState(fmt.Sprintf("PostgreSQL %d isn't installed yet.", srv.major))
	}
	for _, p := range packs {
		if err := f.fetchPack(ctx, p); err != nil {
			f.log.Warn("download extension pack", "pack", p.ID, "err", err)
			return &Error{Kind: KindPackMissing, Message: fmt.Sprintf("The %s pack couldn't be downloaded. Check the internet connection and try again. Nothing was changed.", p.Name)}
		}
	}
	for _, p := range packs {
		if _, err := applyPackFiles(f.packDir(p.ID), pg.Dir); err != nil {
			return fmt.Errorf("copy the %s pack into PostgreSQL %d: %w", p.Name, srv.major, err)
		}
		if err := f.o.Store.AddPGServerPack(ctx, srv.major, p.ID); err != nil {
			return err
		}
	}
	if len(need) == 0 {
		return nil
	}
	c.Preload = strings.Join(append(preloadList(c.Preload), need...), ",")
	if err := srv.saveConfig(ctx, c); err != nil {
		return err
	}
	if srv.Status().State == StateOff {
		return nil
	}
	f.log.Info("restarting PostgreSQL to load a pack", "major", srv.major, "preload", c.Preload)
	if _, err := srv.Restart(ctx); err != nil {
		return err
	}
	if !srv.waitRunning(2 * srv.o.ReadyTimeout) {
		return invalidState(fmt.Sprintf("PostgreSQL %d didn't start again after loading the pack. Details are in its log.", srv.major))
	}
	return nil
}

// createExtension runs CREATE EXTENSION in db as the superuser.
func (f *Manager) createExtension(ctx context.Context, srv *server, db, ext string) error {
	pg, c, pw, err := srv.running(ctx)
	if err != nil {
		return err
	}
	id, err := quoteIdent(ext)
	if err != nil {
		return err
	}
	if _, err := quoteIdent(db); err != nil {
		return err
	}
	if res, err := srv.psql(ctx, pg, c.Port, pw, db, "CREATE EXTENSION IF NOT EXISTS "+id+" CASCADE;\n"); err != nil {
		f.log.Warn("create extension", "database", db, "extension", ext, "err", err, "stderr", res.Stderr)
		return fmt.Errorf("CREATE EXTENSION %s in %s: %w", ext, db, err)
	}
	return nil
}

type packMarkerFile struct {
	ID     string   `json:"id"`
	SHA256 string   `json:"sha256"`
	Files  []string `json:"files"`
}

// fetchPack downloads, checks and unpacks a pack into tools\packs\<id>
// unless it is there already.
func (f *Manager) fetchPack(ctx context.Context, p Pack) error {
	dir := f.packDir(p.ID)
	if b, err := os.ReadFile(filepath.Join(dir, packMarker)); err == nil {
		var mk packMarkerFile
		if json.Unmarshal(b, &mk) == nil && mk.ID == p.ID && strings.EqualFold(mk.SHA256, p.SHA256) {
			return nil
		}
	}
	if f.o.PackFiles == nil {
		return errors.New("no downloader for extension packs")
	}
	staging := f.o.Layout.StagingDir()
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}
	var rnd [6]byte
	rand.Read(rnd[:])
	work := filepath.Join(staging, "pack-"+p.ID+"-"+hex.EncodeToString(rnd[:]))
	if err := os.Mkdir(work, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(work)
	zipPath := filepath.Join(work, "pack.zip")
	if err := f.o.PackFiles.Download(ctx, p.URL, zipPath, p.SHA256, p.Size, "pack", p.ID, nil); err != nil {
		return err
	}
	content := filepath.Join(work, "content")
	files, err := unpackPack(p, zipPath, content)
	if err != nil {
		return err
	}
	b, _ := json.MarshalIndent(packMarkerFile{ID: p.ID, SHA256: p.SHA256, Files: files}, "", "  ")
	if err := os.WriteFile(filepath.Join(content, packMarker), b, 0o644); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	os.RemoveAll(dir)
	return os.Rename(content, dir)
}
