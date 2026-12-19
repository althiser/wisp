package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"wisp/internal/store"
)

const siteConfigFormat = "wisp-site"

// SiteConfig is site.json: what it takes to make the site again. It holds
// no secret.
type SiteConfig struct {
	Format  string `json:"format"`
	Version int    `json:"version"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Source  struct {
		Kind       string `json:"kind"` // store.SourceKind: local, github, git
		Location   string `json:"location"`
		Branch     string `json:"branch,omitempty"`
		TagPattern string `json:"tagPattern,omitempty"`
	} `json:"source"`
	RootDir       string                    `json:"rootDir"`
	Workspace     bool                      `json:"workspace"`
	OutputDir     string                    `json:"outputDir"`
	NodeVersion   string                    `json:"nodeVersion"`
	HealthPath    string                    `json:"healthPath"`
	Commands      ConfigCommands            `json:"commands"`
	Background    []store.BackgroundProcess `json:"backgroundProcesses"`
	Domains       []string                  `json:"domains"`
	AutoDeploy    bool                      `json:"autoDeploy"`
	CopyAllFiles  bool                      `json:"copyAllFiles"`
	LegacyOpenSSL bool                      `json:"legacyOpenSSL"`
	Standalone    bool                      `json:"standalone,omitempty"`
	// LiveFolder: served live from its source folder (store.Site.LiveFolder).
	LiveFolder bool `json:"liveFolder,omitempty"`
	// RedisMaxMemory is the Redis memory cap in bytes when the site has
	// Redis (on, or off with its data kept); 0 otherwise.
	RedisMaxMemory int64 `json:"redisMaxMemory,omitempty"`
	RedisOn        bool  `json:"redisOn,omitempty"`
}

// ConfigCommands are the site's commands.
type ConfigCommands struct {
	Install string `json:"install"`
	Build   string `json:"build"`
	Start   string `json:"start"`
	Release string `json:"release"`
	// ReleaseDir is the release command's folder ("" automatic, "." the
	// top folder; store.Commands.ReleaseDir).
	ReleaseDir string `json:"releaseDir,omitempty"`
}

// siteConfigOf builds site.json from the store.
func (m *Manager) siteConfigOf(ctx context.Context, s store.Site) (SiteConfig, error) {
	c := SiteConfig{Format: siteConfigFormat, Version: 1, Name: s.Name, Type: string(s.Type), RootDir: s.RootDir, Workspace: s.Workspace,
		OutputDir: s.OutputDir, NodeVersion: s.NodeVersion, HealthPath: s.HealthPath, Background: s.Background,
		AutoDeploy: s.AutoDeploy, CopyAllFiles: s.CopyAllFiles, LegacyOpenSSL: s.LegacyOpenSSL, Standalone: s.Standalone,
		LiveFolder: s.LiveFolder,
		Commands:   ConfigCommands{Install: s.Commands.Install, Build: s.Commands.Build, Start: s.Commands.Start, Release: s.Commands.Release, ReleaseDir: s.Commands.ReleaseDir}}
	c.Source.Kind, c.Source.Location, c.Source.Branch = string(s.SourceKind), s.SourceLocation, s.SourceBranch
	c.Source.TagPattern = s.TagPattern
	if c.Background == nil {
		c.Background = []store.BackgroundProcess{}
	}
	ds, err := m.o.Store.ListDomains(ctx, s.ID)
	if err != nil {
		return c, err
	}
	c.Domains = []string{}
	for _, d := range ds {
		c.Domains = append(c.Domains, d.Hostname)
	}
	if r, err := m.o.Store.GetSiteRedis(ctx, s.ID); err == nil {
		c.RedisMaxMemory, c.RedisOn = r.MaxMemory, r.Enabled
	} else if !errors.Is(err, store.ErrNotFound) {
		return c, err
	}
	return c, nil
}

// Change is one difference a site configuration restore would make.
type Change struct {
	Field, From, To string
}

// configChanges lists what restoring c over cur changes (labels and plain
// values). The source is listed for information; it is never changed.
func configChanges(cur, c SiteConfig) []Change {
	var out []Change
	add := func(field, from, to string) {
		if from != to {
			out = append(out, Change{Field: field, From: orNone(from), To: orNone(to)})
		}
	}
	src := func(x SiteConfig) string {
		s := x.Source.Location
		if x.Source.Branch != "" {
			s += " (" + x.Source.Branch + ")"
		}
		return s
	}
	add("Source", src(cur), src(c))
	add("Root folder", cur.RootDir, c.RootDir)
	add("Install command", cur.Commands.Install, c.Commands.Install)
	add("Build command", cur.Commands.Build, c.Commands.Build)
	add("Start command", cur.Commands.Start, c.Commands.Start)
	add("Release command", cur.Commands.Release, c.Commands.Release)
	add("Output folder", cur.OutputDir, c.OutputDir)
	add("Node version", cur.NodeVersion, c.NodeVersion)
	add("Health check path", cur.HealthPath, c.HealthPath)
	add("Background processes", describeBackground(cur.Background), describeBackground(c.Background))
	add("Domains", strings.Join(sorted(cur.Domains), ", "), strings.Join(sorted(c.Domains), ", "))
	add("Automatic deploys", onOff(cur.AutoDeploy), onOff(c.AutoDeploy))
	add("Copy every file on each deploy", onOff(cur.CopyAllFiles), onOff(c.CopyAllFiles))
	add("Legacy OpenSSL", onOff(cur.LegacyOpenSSL), onOff(c.LegacyOpenSSL))
	add("Start from the standalone build", onOff(cur.Standalone), onOff(c.Standalone))
	add("Serve live from this folder", onOff(cur.LiveFolder), onOff(c.LiveFolder))
	if c.RedisMaxMemory > 0 && cur.RedisMaxMemory > 0 {
		add("Redis memory limit", fmt.Sprintf("%d MB", cur.RedisMaxMemory>>20), fmt.Sprintf("%d MB", c.RedisMaxMemory>>20))
	}
	return out
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

func onOff(b bool) string {
	if b {
		return "On"
	}
	return "Off"
}

func sorted(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

func describeBackground(b []store.BackgroundProcess) string {
	parts := make([]string, 0, len(b))
	for _, p := range b {
		parts = append(parts, p.Name+": "+p.Command)
	}
	return strings.Join(parts, "; ")
}

// sourceAvailable: for a local folder whether it exists on this PC; nil
// for other kinds.
func sourceAvailable(c SiteConfig) *bool {
	if c.Source.Kind != string(store.SourceLocal) {
		return nil
	}
	fi, err := os.Stat(c.Source.Location)
	ok := err == nil && fi.IsDir()
	return &ok
}
