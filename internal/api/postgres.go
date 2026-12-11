package api

import (
	"context"
	"net/http"
	"strings"

	"nextserver/internal/dotenv"
)

// PostgresBackend is the managed PostgreSQL part of [Backend]
// (docs/api.md section 10).
type PostgresBackend interface {
	Postgres(ctx context.Context) (Postgres, error)
	// EnablePostgres validates and starts enabling; "" and 0 mean the last
	// values, else the defaults. Field errors use "dataDir" and "port".
	EnablePostgres(ctx context.Context, dataDir string, port int) (Postgres, error)
	DisablePostgres(ctx context.Context) (Postgres, error)
	RestartPostgres(ctx context.Context) (Postgres, error)
	MovePostgres(ctx context.Context, dataDir string) (Postgres, error)

	// SiteDatabase returns the site's database or nil.
	SiteDatabase(ctx context.Context, site string) (*Database, error)
	// CreateDatabase makes the site's database; with replace, a value the
	// site already has for envKey is overwritten (else 409
	// variable_exists).
	CreateDatabase(ctx context.Context, site, envKey string, replace bool) (Database, error)
	// DatabaseConnection returns the connection string. Never log it.
	DatabaseConnection(ctx context.Context, site string) (string, error)
	DropDatabase(ctx context.Context, site, confirm string) error
}

// Event names added by section 10.
const (
	EventPostgres = "postgres" // Postgres
	EventDatabase = "database" // DatabaseEvent
)

// Postgres is the server object (section 10.1).
type Postgres struct {
	State     string            `json:"state"`
	Version   *string           `json:"version"`
	Port      *int              `json:"port"`
	DataDir   *string           `json:"dataDir"`
	Defaults  PostgresDefaults  `json:"defaults"`
	Progress  *PostgresProgress `json:"progress"`
	Runtime   *PostgresRuntime  `json:"runtime"`
	Error     *PostgresError    `json:"error"`
	StartedAt Time              `json:"startedAt"`
	Restarts  int               `json:"restarts"`
	Crash     *Crash            `json:"crash"`
}

// PostgresDefaults are the values the enable form proposes.
type PostgresDefaults struct {
	DataDir string `json:"dataDir"`
	Port    int    `json:"port"`
}

// PostgresProgress is a long step's progress.
type PostgresProgress struct {
	Step          string `json:"step"`
	ReceivedBytes *int64 `json:"receivedBytes"`
	TotalBytes    *int64 `json:"totalBytes"`
}

// PostgresRuntime describes a missing Visual C++ runtime.
type PostgresRuntime struct {
	DownloadURL string   `json:"downloadUrl"`
	Missing     []string `json:"missing"`
}

// PostgresError is a code and one plain sentence.
type PostgresError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Database is a site's database (section 10.2).
type Database struct {
	Name        string `json:"name"`
	Role        string `json:"role"`
	EnvKey      string `json:"envKey"`
	SizeBytes   *int64 `json:"sizeBytes"`
	Connections *int   `json:"connections"`
	MeasuredAt  Time   `json:"measuredAt"`
	CreatedAt   Time   `json:"createdAt"`
	// Server is the PostgreSQL major version it lives on; Packs the
	// extension packs installed in it (section 10.5).
	Server  *int     `json:"server,omitempty"`
	Packs   []string `json:"packs,omitempty"`
	Offline bool     `json:"offline,omitempty"`
}

// DatabaseEvent is the data of a "database" event.
type DatabaseEvent struct {
	Site     string    `json:"site"`
	Database *Database `json:"database"`
}

func (p Postgres) normalized() Postgres {
	if p.Runtime != nil && p.Runtime.Missing == nil {
		r := *p.Runtime
		r.Missing = []string{}
		p.Runtime = &r
	}
	return p
}

func (s *Server) postgresRoutes() {
	s.handle("GET /api/postgres", requireSession, s.getPostgres)
	s.handle("POST /api/postgres/enable", requireSession, s.enablePostgres)
	s.handle("POST /api/postgres/disable", requireSession, s.postgresAction(PostgresBackend.DisablePostgres))
	s.handle("POST /api/postgres/restart", requireSession, s.postgresAction(PostgresBackend.RestartPostgres))
	s.handle("POST /api/postgres/move", requireSession, s.movePostgres)

	s.handle("GET /api/sites/{name}/database", requireSession, s.site(s.getDatabase))
	s.handle("POST /api/sites/{name}/database", requireSession, s.site(s.createDatabase))
	s.handle("GET /api/sites/{name}/database/connection", requireSession, s.site(s.databaseConnection))
	s.handle("DELETE /api/sites/{name}/database", requireSession, s.site(s.dropDatabase))
	s.postgresVersionRoutes()
	s.databaseBrowserRoutes()
	s.databaseElsewhereRoutes()
}

func (s *Server) getPostgres(w http.ResponseWriter, r *http.Request) error {
	p, err := s.backend.Postgres(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, p.normalized())
	return nil
}

type enableBody struct {
	DataDir *string `json:"dataDir"`
	Port    *int    `json:"port"`
}

// cleanDir checks the shape of a folder path; the backend checks the disk.
func cleanDir(field string, v *string, fe *fieldErrors) string {
	if v == nil {
		return ""
	}
	d := strings.TrimSpace(*v)
	switch {
	case len(d) > 1000:
		fe.add(field, "Use a shorter folder path.")
	case strings.ContainsAny(d, "\x00*?\"<>|"):
		fe.add(field, "A folder path can't contain * ? \" < > or |.")
	}
	return d
}

func (s *Server) enablePostgres(w http.ResponseWriter, r *http.Request) error {
	var b enableBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	dir := cleanDir("dataDir", b.DataDir, &fe)
	port := 0
	if b.Port != nil {
		port = *b.Port
		if port < 1024 || port > 65535 {
			fe.add("port", "Use a port from 1024 to 65535.")
		}
	}
	if e := fe.err(); e != nil {
		return e
	}
	p, err := s.backend.EnablePostgres(r.Context(), dir, port)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, p.normalized())
	return nil
}

func (s *Server) postgresAction(fn func(PostgresBackend, context.Context) (Postgres, error)) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		var b struct{}
		if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
			return e
		}
		p, err := fn(s.backend, r.Context())
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, p.normalized())
		return nil
	}
}

type moveBody struct {
	DataDir *string `json:"dataDir"`
}

func (s *Server) movePostgres(w http.ResponseWriter, r *http.Request) error {
	var b moveBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	dir := cleanDir("dataDir", b.DataDir, &fe)
	if dir == "" {
		fe.add("dataDir", "Enter the new folder.")
	}
	if e := fe.err(); e != nil {
		return e
	}
	p, err := s.backend.MovePostgres(r.Context(), dir)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, p.normalized())
	return nil
}

type databaseResponse struct {
	Database *Database `json:"database"`
}

func (s *Server) getDatabase(w http.ResponseWriter, r *http.Request, name string) error {
	d, err := s.backend.SiteDatabase(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, databaseResponse{d})
	return nil
}

type createDatabaseBody struct {
	EnvKey *string `json:"envKey"`
	// Replace: the user agreed that the site's own value for envKey is
	// replaced by the new database's address.
	Replace *bool `json:"replace"`
}

func (s *Server) createDatabase(w http.ResponseWriter, r *http.Request, name string) error {
	var b createDatabaseBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	key := "DATABASE_URL"
	if b.EnvKey != nil && strings.TrimSpace(*b.EnvKey) != "" {
		key = strings.TrimSpace(*b.EnvKey)
		if !dotenv.ValidKey(key) {
			return ErrInvalidInput("envKey", "Names use letters, digits and _, and don't start with a digit.")
		}
	}
	d, err := s.backend.CreateDatabase(r.Context(), name, key, b.Replace != nil && *b.Replace)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, databaseResponse{&d})
	return nil
}

type connectionResponse struct {
	URL string `json:"url"`
}

func (s *Server) databaseConnection(w http.ResponseWriter, r *http.Request, name string) error {
	u, err := s.backend.DatabaseConnection(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, connectionResponse{u})
	return nil
}

func (s *Server) dropDatabase(w http.ResponseWriter, r *http.Request, name string) error {
	var b deleteBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Confirm == "" {
		return ErrInvalidInput("confirm", "Type the database's name to confirm.")
	}
	if err := s.backend.DropDatabase(r.Context(), name, b.Confirm); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
