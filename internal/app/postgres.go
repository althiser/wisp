//go:build windows

package app

import (
	"context"
	"errors"
	"net/http"

	"wisp/internal/api"
	"wisp/internal/engine"
	"wisp/internal/postgres"
	"wisp/internal/store"
)

// siteEnv gives the PostgreSQL manager the engine's variable store: a
// change records the site's pending restart or rebuild, like PATCH /env.
type siteEnv struct{ e *engine.Engine }

func (s siteEnv) SetVar(ctx context.Context, site, key, value string) error {
	_, _, err := s.e.PatchEnv(ctx, site, engine.EnvPatch{Set: map[string]string{key: value}})
	return err
}

func (s siteEnv) SetVarForSite(ctx context.Context, site string, siteID int64, key, value string) error {
	return s.e.SetDatabaseVar(ctx, site, siteID, key, value, nil)
}

func (s siteEnv) CommitDatabaseMove(ctx context.Context, move store.DatabaseMove, url string) error {
	return s.e.SetDatabaseVar(ctx, move.Site, move.Source.SiteID, move.Source.EnvKey, url, &move)
}

func (s siteEnv) GetVar(ctx context.Context, site, key string) (string, bool, error) {
	v, err := s.e.RevealEnv(ctx, site, key)
	var ee *engine.Error
	if errors.As(err, &ee) && ee.Code == engine.CodeNotFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

func (s siteEnv) DeleteVar(ctx context.Context, site, key string) error {
	_, _, err := s.e.PatchEnv(ctx, site, engine.EnvPatch{Delete: []string{key}})
	return err
}

// pgErr maps the manager's refusals to API errors.
func pgErr(err error) error {
	var pe *postgres.Error
	if !errors.As(err, &pe) {
		return errOut(err)
	}
	status, code := http.StatusBadRequest, api.CodeInvalidInput
	switch pe.Kind {
	case postgres.KindInvalidState:
		status, code = http.StatusConflict, api.CodeInvalidState
	case postgres.KindPortInUse:
		status, code = http.StatusConflict, api.CodePortInUse
	case postgres.KindNotFound:
		status, code = http.StatusNotFound, api.CodeNotFound
	case postgres.KindVariableExists:
		status, code = http.StatusConflict, api.CodeVariableExists
	case postgres.KindRestartRequired:
		status, code = http.StatusConflict, api.CodeRestartRequired
	case postgres.KindPackMissing:
		status, code = http.StatusConflict, api.CodePackMissing
	case postgres.KindMoveFailed:
		status, code = http.StatusConflict, api.CodeMoveFailed
	}
	e := api.NewError(status, code, pe.Message)
	if len(pe.Fields) > 0 {
		e.Fields = map[string]string{}
		for k, v := range pe.Fields {
			e.Fields[k] = v
		}
	}
	return e
}

func ptrIf[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

func postgresOut(s postgres.Status) api.Postgres {
	out := api.Postgres{State: s.State, Version: ptrIf(s.Version), Port: ptrIf(s.Port), DataDir: ptrIf(s.DataDir),
		Defaults: api.PostgresDefaults{DataDir: s.DefaultDataDir, Port: s.DefaultPort}, StartedAt: api.T(s.StartedAt), Restarts: s.Restarts}
	if p := s.Progress; p != nil {
		pp := &api.PostgresProgress{Step: p.Step}
		if p.Received >= 0 {
			pp.ReceivedBytes = &p.Received
		}
		if p.Total > 0 {
			pp.TotalBytes = &p.Total
		}
		out.Progress = pp
	}
	if r := s.Runtime; r != nil {
		out.Runtime = &api.PostgresRuntime{DownloadURL: r.DownloadURL, Missing: append([]string{}, r.Missing...)}
	}
	if e := s.Error; e != nil {
		out.Error = &api.PostgresError{Code: e.Code, Message: e.Message}
	}
	if c := s.Crash; c != nil {
		code := c.ExitCode
		out.Crash = &api.Crash{ExitCode: &code, At: api.T(c.At), Count: c.Count, RetryAt: api.T(c.RetryAt)}
	}
	return out
}

func databaseOut(d *postgres.Database) *api.Database {
	if d == nil {
		return nil
	}
	out := &api.Database{Name: d.Name, Role: d.Role, EnvKey: d.EnvKey, Offline: d.Offline, MeasuredAt: api.T(d.MeasuredAt), CreatedAt: api.T(d.CreatedAt)}
	if d.SizeBytes >= 0 {
		v := d.SizeBytes
		out.SizeBytes = &v
	}
	if d.Connections >= 0 {
		v := d.Connections
		out.Connections = &v
	}
	if d.Server != 0 {
		v := d.Server
		out.Server = &v
	}
	out.Packs = append([]string(nil), d.Packs...)
	return out
}

// ---- api.PostgresBackend ----

func (b *backend) Postgres(context.Context) (api.Postgres, error) {
	return postgresOut(b.a.pg.Status()), nil
}

func (b *backend) EnablePostgres(ctx context.Context, dataDir string, port int) (api.Postgres, error) {
	s, err := b.a.pg.Enable(ctx, dataDir, port)
	if err != nil {
		return api.Postgres{}, pgErr(err)
	}
	return postgresOut(s), nil
}

func (b *backend) DisablePostgres(ctx context.Context) (api.Postgres, error) {
	s, err := b.a.pg.Disable(ctx)
	if err != nil {
		return api.Postgres{}, pgErr(err)
	}
	return postgresOut(s), nil
}

func (b *backend) RestartPostgres(ctx context.Context) (api.Postgres, error) {
	s, err := b.a.pg.Restart(ctx)
	if err != nil {
		return api.Postgres{}, pgErr(err)
	}
	return postgresOut(s), nil
}

func (b *backend) MovePostgres(ctx context.Context, dataDir string) (api.Postgres, error) {
	s, err := b.a.pg.Move(ctx, dataDir)
	if err != nil {
		return api.Postgres{}, pgErr(err)
	}
	return postgresOut(s), nil
}

func (b *backend) SiteDatabase(ctx context.Context, site string) (*api.Database, error) {
	d, err := b.a.pg.SiteDatabase(ctx, site)
	if err != nil {
		return nil, pgErr(err)
	}
	return databaseOut(d), nil
}

func (b *backend) CreateDatabase(ctx context.Context, site, envKey string, replace bool) (api.Database, error) {
	d, err := b.a.pg.CreateDatabaseReplacing(ctx, site, envKey, replace)
	if err != nil {
		return api.Database{}, pgErr(err)
	}
	return *databaseOut(d), nil
}

func (b *backend) DatabaseConnection(ctx context.Context, site string) (string, error) {
	u, err := b.a.pg.ConnectionString(ctx, site)
	if err != nil {
		return "", pgErr(err)
	}
	return u, nil
}

func (b *backend) DropDatabase(ctx context.Context, site, confirm string) error {
	return pgErr(b.a.pg.DropDatabase(ctx, site, confirm))
}
