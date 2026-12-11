//go:build windows

package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"nextserver/internal/store"
)

// MoveResult is what a move between versions did.
type MoveResult struct {
	Database *Database
	From, To int
	Site     string // "" when no site owns the database
}

// MoveDatabase moves a database to the server of another major version
// (SPEC section 22, "Move to version…"): the packs it records are installed
// in the target first (or the move stops, naming the missing one), the
// newest pg_dump dumps it, the target's own pg_restore restores it (the
// newest one when the target is older than the archive), and the site's
// setting is switched to the new address. The old database stays on its
// server, listed as an old copy, until the user deletes it. A restore that
// fails (an older version lacking something the database uses) removes the
// half-made copy and changes nothing else; its first error is in the
// message. The site keeps running: writes made while the copy is taken are
// not carried over, so it is best done with the site stopped.
func (f *Manager) MoveDatabase(ctx context.Context, name string, to int, confirmRestart bool) (MoveResult, error) {
	f.opMu.Lock()
	defer f.opMu.Unlock()
	d, err := f.o.Store.GetDatabase(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return MoveResult{}, &Error{Kind: KindNotFound, Message: "There's no database with that name."}
	}
	if err != nil {
		return MoveResult{}, err
	}
	src, err := f.serverOf(d)
	if err != nil {
		return MoveResult{}, err
	}
	dst, err := f.server(to)
	if err != nil {
		return MoveResult{}, err
	}
	res := MoveResult{From: src.major, To: to}
	if d.SiteID != 0 {
		if s, err := f.o.Store.GetSite(ctx, d.SiteID); err == nil {
			res.Site = s.Name
		}
	}
	if src.major == to {
		return res, fieldError("major", fmt.Sprintf("The database is already on PostgreSQL %d.", to))
	}
	for _, s := range []*server{src, dst} {
		if s.Status().State != StateRunning {
			return res, invalidState(fmt.Sprintf("Start PostgreSQL %d first.", s.major))
		}
	}
	olds, err := f.o.Store.ListOldDatabases(ctx)
	if err != nil {
		return res, err
	}
	for _, o := range olds {
		if o.Server == to && o.Name == name {
			return res, invalidState(fmt.Sprintf("PostgreSQL %d still has the old copy of %s. Delete it first.", to, name))
		}
	}
	// 1. The packs, or stop before anything changes.
	want, err := f.mapPacks(d.Packs, to)
	if err != nil {
		return res, err
	}
	if err := f.installPackFiles(ctx, dst, want, confirmRestart); err != nil {
		return res, err
	}
	// 2. The dump, with the newest pg_dump.
	newest, ok := f.newestBuild()
	if !ok {
		return res, invalidState("Turn on the built-in database server first.")
	}
	work, err := moveWorkDir(f.o.Layout.BackupStaging())
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(work)
	file := filepath.Join(work, "database.dump")
	if err := src.dump(ctx, newest, name, file); err != nil {
		f.log.Warn("move: pg_dump", "database", name, "err", err)
		return res, invalidState("The database couldn't be copied out of PostgreSQL " + fmt.Sprint(src.major) + ". Details are in the service log. Nothing was changed.")
	}
	// 3. The database and role on the target, then the restore.
	pw, err := f.o.Secrets.Open(d.Password, dbAAD(name))
	if err != nil {
		return res, fmt.Errorf("read the password of database %s: %w", name, err)
	}
	verifier, err := newVerifier(string(pw))
	if err != nil {
		return res, err
	}
	sql, err := createSQL(name, verifier, false)
	if err != nil {
		return res, err
	}
	dpg, dc, dpw, err := dst.running(ctx)
	if err != nil {
		return res, err
	}
	if r, err := dst.psql(ctx, dpg, dc.Port, dpw, "postgres", sql); err != nil {
		dst.dropQuietly(ctx, dpg, dc.Port, dpw, name)
		if strings.Contains(r.Stderr, "already exists") {
			return res, invalidState(fmt.Sprintf("PostgreSQL %d already has a database or login named %s. Nothing was changed.", to, name))
		}
		return res, fmt.Errorf("create database %s on PostgreSQL %d: %w", name, to, err)
	}
	client := dpg
	if to < src.major {
		client = newest // an older pg_restore may not read a newer archive
	}
	if err := dst.pgRestore(ctx, client, dc.Port, dpw, name, name, file, restoreOpts{client: client, packs: want}); err != nil {
		dst.dropQuietly(context.WithoutCancel(ctx), dpg, dc.Port, dpw, name)
		f.log.Warn("move: pg_restore", "database", name, "to", to, "err", err)
		reason := err.Error()
		var te *RestoreToolError
		if errors.As(err, &te) {
			reason = te.Reason()
		}
		msg := fmt.Sprintf("PostgreSQL %d couldn't take this database: %s.", to, strings.TrimSuffix(reason, "."))
		if to < src.major {
			msg += fmt.Sprintf(" It probably uses something PostgreSQL %d doesn't have.", to)
		}
		return res, &Error{Kind: KindMoveFailed, Message: msg + " Nothing was changed."}
	}
	// 4. Switch: the record, the old copy, the site's setting.
	ids := mergeIDs(nil, want)
	if err := f.o.Store.SetDatabaseServer(ctx, name, to, ids); err != nil {
		dst.dropQuietly(context.WithoutCancel(ctx), dpg, dc.Port, dpw, name)
		return res, err
	}
	if err := f.o.Store.PutOldDatabase(ctx, store.OldDatabase{Server: src.major, Name: name, MovedTo: to, Site: res.Site}); err != nil {
		f.log.Warn("record the old copy", "database", name, "err", err)
	}
	if res.Site != "" {
		if err := f.o.Env.SetVar(ctx, res.Site, d.EnvKey, ConnectionURL(name, string(pw), dc.Port, name)); err != nil {
			return res, fmt.Errorf("set %s on site %s: %w", d.EnvKey, res.Site, err)
		}
	}
	d.Server, d.Packs = to, ids
	res.Database = dst.view(d)
	go dst.refreshStats(context.Background())
	f.log.Info("moved database", "database", name, "from", src.major, "to", to, "site", res.Site)
	if res.Site != "" {
		f.publish(Event{Kind: EventDatabase, Site: res.Site, Database: res.Database})
	}
	return res, nil
}

func moveWorkDir(staging string) (string, error) {
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return "", err
	}
	var rnd [6]byte
	rand.Read(rnd[:])
	dir := filepath.Join(staging, "move-"+hex.EncodeToString(rnd[:]))
	return dir, os.Mkdir(dir, 0o700)
}

// DropOldDatabase deletes the old copy a move left on a server; confirm
// must be the database name.
func (f *Manager) DropOldDatabase(ctx context.Context, major int, name, confirm string) error {
	f.opMu.Lock()
	defer f.opMu.Unlock()
	olds, err := f.o.Store.ListOldDatabases(ctx)
	if err != nil {
		return err
	}
	found := false
	for _, o := range olds {
		if o.Server == major && o.Name == name {
			found = true
		}
	}
	if !found {
		return &Error{Kind: KindNotFound, Message: "There's no old copy of that database."}
	}
	if confirm != name {
		return fieldError("confirm", "Type the database's name to confirm.")
	}
	if d, err := f.o.Store.GetDatabase(ctx, name); err == nil && f.majorOf(d) == major {
		return invalidState("The database lives on this version again; it can't be deleted as an old copy.")
	}
	srv, err := f.server(major)
	if err != nil {
		return err
	}
	pg, c, pw, err := srv.running(ctx)
	if err != nil {
		return invalidState(fmt.Sprintf("Start PostgreSQL %d to delete the old copy.", major))
	}
	sql, err := dropSQL(name)
	if err != nil {
		return err
	}
	if _, err := srv.psql(ctx, pg, c.Port, pw, "postgres", sql); err != nil {
		return fmt.Errorf("drop the old copy of %s: %w", name, err)
	}
	f.log.Info("deleted the old copy of a moved database", "database", name, "server", major)
	return f.o.Store.DeleteOldDatabase(ctx, major, name)
}
