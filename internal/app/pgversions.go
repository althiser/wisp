//go:build windows

package app

import (
	"context"
	"net/url"

	"nextserver/internal/api"
	"nextserver/internal/postgres"
	"nextserver/internal/svc"
)

// api.PostgresVersionsBackend: several PostgreSQL versions and extension
// packs (SPEC section 22, docs/api.md section 10.5).

var _ api.PostgresVersionsBackend = (*backend)(nil)

func serviceName(s postgres.Status) string {
	if s.Default {
		return svc.PostgresServiceName
	}
	return svc.PostgresServiceNameFor(s.Major)
}

// serverStatusOut is a server's status without its measurements (events).
func serverStatusOut(s postgres.Status) api.PostgresServer {
	return api.PostgresServer{Postgres: postgresOut(s), Major: s.Major, Default: s.Default, Service: serviceName(s), Packs: []string{}}
}

func serverInfoOut(in postgres.ServerInfo) api.PostgresServer {
	out := serverStatusOut(in.Status)
	if in.DiskBytes >= 0 {
		v := in.DiskBytes
		out.DiskBytes = &v
	}
	if in.MemoryBytes >= 0 {
		v := in.MemoryBytes
		out.MemoryBytes = &v
	}
	if in.Connections >= 0 {
		v := in.Connections
		out.Connections = &v
	}
	out.Databases = in.Databases
	out.Packs = append([]string{}, in.Packs...)
	return out
}

func packOut(p postgres.Pack) api.ExtensionPack {
	src := p.URL
	if u, err := url.Parse(p.URL); err == nil {
		src = u.Host
	}
	return api.ExtensionPack{ID: p.ID, Name: p.Name, Extension: p.Extension, Extensions: append([]string{}, p.Provides...),
		Version: p.Version, Major: p.PGMajor, SizeBytes: p.Size, Preload: p.Preload != "",
		License: api.PackLicense{Name: p.License.Name, URL: p.License.URL, Summary: p.License.Summary}, Source: src}
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (b *backend) PostgresServers(ctx context.Context) (api.PostgresServers, error) {
	var out api.PostgresServers
	for _, in := range b.a.pg.Servers(ctx) {
		// The default server shows once it was ever turned on.
		if in.Default && in.State == postgres.StateOff && in.DataDir == "" {
			continue
		}
		out.Servers = append(out.Servers, serverInfoOut(in))
	}
	for _, v := range b.a.pg.AvailableVersions() {
		out.Available = append(out.Available, api.PostgresVersion{Major: v.Major, Version: v.Version})
	}
	return out, nil
}

func (b *backend) InstallPostgresServer(ctx context.Context, major, port int) (api.PostgresServer, error) {
	s, err := b.a.pg.InstallServer(ctx, major, port)
	if err != nil {
		return api.PostgresServer{}, pgErr(err)
	}
	return serverStatusOut(s), nil
}

func (b *backend) PostgresServerAction(ctx context.Context, major int, action string) (api.PostgresServer, error) {
	var s postgres.Status
	var err error
	switch action {
	case "start":
		s, err = b.a.pg.StartServer(ctx, major)
	case "stop":
		s, err = b.a.pg.StopServer(ctx, major)
	default:
		s, err = b.a.pg.RestartServer(ctx, major)
	}
	if err != nil {
		return api.PostgresServer{}, pgErr(err)
	}
	return serverStatusOut(s), nil
}

func (b *backend) RemovePostgresServer(ctx context.Context, major int) error {
	return pgErr(b.a.pg.RemoveServer(ctx, major))
}

func (b *backend) PostgresDatabases(ctx context.Context) (api.PostgresDatabases, error) {
	dbs, old, err := b.a.pg.Databases(ctx)
	if err != nil {
		return api.PostgresDatabases{}, pgErr(err)
	}
	var out api.PostgresDatabases
	for _, d := range dbs {
		db := d.Database
		out.Databases = append(out.Databases, api.PostgresDatabaseRow{Database: *databaseOut(&db), Site: nonEmpty(d.Site)})
	}
	for _, o := range old {
		out.OldCopies = append(out.OldCopies, api.OldDatabase{Name: o.Name, Server: o.Server, MovedTo: o.MovedTo, Site: nonEmpty(o.Site), MovedAt: api.T(o.MovedAt)})
	}
	return out, nil
}

func (b *backend) MoveDatabase(ctx context.Context, name string, major int, confirmRestart bool) (api.MoveResult, error) {
	r, err := b.a.pg.MoveDatabase(ctx, name, major, confirmRestart)
	if err != nil {
		return api.MoveResult{}, pgErr(err)
	}
	return api.MoveResult{Database: *databaseOut(r.Database), From: r.From, To: r.To, Site: nonEmpty(r.Site)}, nil
}

func (b *backend) DropOldDatabase(ctx context.Context, major int, name, confirm string) error {
	return pgErr(b.a.pg.DropOldDatabase(ctx, major, name, confirm))
}

func (b *backend) ExtensionPacks(_ context.Context, major int) ([]api.ExtensionPack, error) {
	var out []api.ExtensionPack
	for _, p := range b.a.pg.Packs(major) {
		out = append(out, packOut(p))
	}
	return out, nil
}

func (b *backend) PlanPack(ctx context.Context, database, pack string) (api.PackPlan, error) {
	p, err := b.a.pg.PlanPack(ctx, database, pack)
	if err != nil {
		return api.PackPlan{}, pgErr(err)
	}
	return api.PackPlan{Pack: packOut(p.Pack), Database: p.Database, Server: p.Server, RestartNeeded: p.RestartNeeded,
		Sites: append([]string{}, p.Sites...), Installed: p.Installed}, nil
}

func (b *backend) InstallPack(ctx context.Context, database, pack string, confirmRestart bool) (api.Database, error) {
	d, err := b.a.pg.InstallPack(ctx, database, pack, confirmRestart)
	if err != nil {
		return api.Database{}, pgErr(err)
	}
	return *databaseOut(d), nil
}
