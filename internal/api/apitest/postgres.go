package apitest

import (
	"context"
	"strings"
	"time"

	"nextserver/internal/api"
)

// fdb is a fake site database.
type fdb struct {
	db       api.Database
	password string
}

func (f *Fake) pgLocked() api.Postgres {
	p := f.pg
	return p
}

func (f *Fake) emitPostgresLocked() { f.emitLocked(api.EventPostgres, f.pgLocked()) }

// Postgres implements api.Backend.
func (f *Fake) Postgres(context.Context) (api.Postgres, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pgLocked(), nil
}

// EnablePostgres implements api.Backend: the fake turns on at once. A
// folder containing "bad" is refused, and port 5432 is "in use".
func (f *Fake) EnablePostgres(_ context.Context, dataDir string, port int) (api.Postgres, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch f.pg.State {
	case "off", "failed", "runtime_missing", "crashed":
	default:
		return f.pg, api.ErrInvalidState("The database server is already on.")
	}
	if dataDir == "" {
		dataDir = f.pg.Defaults.DataDir
	}
	if port == 0 {
		port = f.pg.Defaults.Port
	}
	if strings.Contains(dataDir, "bad") {
		return f.pg, api.ErrInvalidInput("dataDir", "Choose an empty folder, or one NextServer used before.")
	}
	if port == 5432 {
		return f.pg, api.ErrPortInUse("port")
	}
	v := "18.7.0"
	f.pg.State, f.pg.DataDir, f.pg.Port, f.pg.Version = "running", &dataDir, &port, &v
	f.pg.StartedAt, f.pg.Error, f.pg.Runtime, f.pg.Crash = api.T(time.Now()), nil, nil, nil
	f.emitPostgresLocked()
	return f.pg, nil
}

// DisablePostgres implements api.Backend.
func (f *Fake) DisablePostgres(context.Context) (api.Postgres, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pg.State == "off" {
		return f.pg, api.ErrInvalidState("The database server is already off.")
	}
	f.pg.State, f.pg.StartedAt = "off", api.Time{}
	f.emitPostgresLocked()
	return f.pg, nil
}

// RestartPostgres implements api.Backend.
func (f *Fake) RestartPostgres(context.Context) (api.Postgres, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pg.State != "running" && f.pg.State != "crashed" && f.pg.State != "starting" {
		return f.pg, api.ErrInvalidState("The database server can't be restarted right now.")
	}
	f.pg.State, f.pg.StartedAt, f.pg.Crash, f.pg.Restarts = "running", api.T(time.Now()), nil, 0
	f.emitPostgresLocked()
	return f.pg, nil
}

// MovePostgres implements api.Backend: the move finishes at once.
func (f *Fake) MovePostgres(_ context.Context, dataDir string) (api.Postgres, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pg.State != "running" {
		return f.pg, api.ErrInvalidState("The database server must be running to move its data folder.")
	}
	f.pg.DataDir = &dataDir
	f.emitPostgresLocked()
	return f.pg, nil
}

// SiteDatabase implements api.Backend.
func (f *Fake) SiteDatabase(_ context.Context, site string) (*api.Database, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.site(site); err != nil {
		return nil, err
	}
	if d := f.dbs[site]; d != nil {
		db := d.db
		return &db, nil
	}
	return nil, nil
}

// CreateDatabase implements api.Backend.
func (f *Fake) CreateDatabase(_ context.Context, site, envKey string, replace bool) (api.Database, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(site)
	if err != nil {
		return api.Database{}, err
	}
	if f.pg.State != "running" {
		return api.Database{}, api.ErrInvalidState("Turn on the built-in database server first.")
	}
	if f.dbs[site] != nil {
		return api.Database{}, api.ErrInvalidState("This site already has a database.")
	}
	if _, ok := s.env[envKey]; ok && !replace {
		msg := "This site already has its own " + envKey + " setting. Replace it with the new database's address, or choose another name."
		return api.Database{}, api.NewError(409, api.CodeVariableExists, msg).WithField("envKey", msg)
	}
	name := strings.ReplaceAll(site, "-", "_")
	size, conns := int64(8716288), 0
	d := &fdb{db: api.Database{Name: name, Role: name, EnvKey: envKey, SizeBytes: &size, Connections: &conns,
		MeasuredAt: api.T(time.Now()), CreatedAt: api.T(time.Now())}, password: "fake-password"}
	f.dbs[site] = d
	s.env[envKey] = envVal{value: f.connLocked(d), updated: time.Now()}
	f.emitLocked(api.EventDatabase, api.DatabaseEvent{Site: site, Database: &d.db})
	return d.db, nil
}

func (f *Fake) connLocked(d *fdb) string {
	port := 5433
	if f.pg.Port != nil {
		port = *f.pg.Port
	}
	return "postgres://" + d.db.Role + ":" + d.password + "@localhost:" + itoa(port) + "/" + d.db.Name
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// DatabaseConnection implements api.Backend.
func (f *Fake) DatabaseConnection(_ context.Context, site string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.site(site); err != nil {
		return "", err
	}
	d := f.dbs[site]
	if d == nil {
		return "", api.ErrNotFound("This site has no database.")
	}
	return f.connLocked(d), nil
}

// DropDatabase implements api.Backend.
func (f *Fake) DropDatabase(_ context.Context, site, confirm string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.site(site)
	if err != nil {
		return err
	}
	d := f.dbs[site]
	if d == nil {
		return api.ErrNotFound("This site has no database.")
	}
	if confirm != d.db.Name {
		return api.ErrInvalidInput("confirm", "Type the database's name to confirm.")
	}
	delete(f.dbs, site)
	if v, ok := s.env[d.db.EnvKey]; ok && v.value == f.connLocked(d) {
		delete(s.env, d.db.EnvKey)
	}
	f.emitLocked(api.EventDatabase, api.DatabaseEvent{Site: site})
	return nil
}
