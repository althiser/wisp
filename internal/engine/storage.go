package engine

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"time"
)

// Storage is a site's storage folder (docs/api.md 5.8): files the site
// keeps between deploys, NEXTSERVER_STORAGE in every process of the site.
type Storage struct {
	Path string `json:"path"`
	// Bytes and Files are the size of what is in it.
	Bytes int64 `json:"bytes"`
	Files int64 `json:"files"`
	// Complete is false when counting stopped early (a very large folder);
	// Bytes and Files are then what was counted.
	Complete bool `json:"complete"`
}

// storageCountTime bounds how long SiteStorage counts.
const storageCountTime = 3 * time.Second

// SiteStorage returns the site's storage folder and its size. The folder
// is created with the site (and at the next deploy or start for a site made
// before it existed); one that is missing counts as empty.
func (e *Engine) SiteStorage(ctx context.Context, name string) (Storage, error) {
	s, err := e.getSite(ctx, name)
	if err != nil {
		return Storage{}, err
	}
	dir := e.layout.SiteStorage(s.Name)
	out := Storage{Path: dir, Complete: true}
	ctx, cancel := context.WithTimeout(ctx, storageCountTime)
	defer cancel()
	stop := errors.New("stop")
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir {
				return err
			}
			return nil // an entry the service can't read: skip it
		}
		if ctx.Err() != nil {
			return stop
		}
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				out.Bytes += fi.Size()
				out.Files++
			}
		}
		return nil
	})
	if errors.Is(err, stop) {
		out.Complete = false
	}
	return out, nil
}
