package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"
)

// PostgresVersionsBackend is the part of a backend that runs several
// PostgreSQL versions and extension packs (docs/api.md section 10.5). It is
// optional: a backend without it answers these routes with not_found.
type PostgresVersionsBackend interface {
	PostgresServers(ctx context.Context) (PostgresServers, error)
	// InstallPostgresServer installs and starts another major version
	// (port 0: the first free one). Field errors use "major" and "port".
	InstallPostgresServer(ctx context.Context, major, port int) (PostgresServer, error)
	// PostgresServerAction is "start", "stop" or "restart".
	PostgresServerAction(ctx context.Context, major int, action string) (PostgresServer, error)
	RemovePostgresServer(ctx context.Context, major int) error

	PostgresDatabases(ctx context.Context) (PostgresDatabases, error)
	// MoveDatabase moves a database to another version's server. A pack
	// that must load at start answers 409 restart_required until
	// confirmRestart; a missing pack 409 pack_missing; a restore the
	// target cannot take 409 move_failed. Nothing changes on any refusal.
	MoveDatabase(ctx context.Context, name string, major int, confirmRestart bool) (MoveResult, error)
	DropOldDatabase(ctx context.Context, major int, name, confirm string) error

	// ExtensionPacks lists the packs (major 0: all).
	ExtensionPacks(ctx context.Context, major int) ([]ExtensionPack, error)
	// PlanPack says what installing pack (an ID or an extension name) into
	// a database does: the licence, and whether the server restarts.
	PlanPack(ctx context.Context, database, pack string) (PackPlan, error)
	InstallPack(ctx context.Context, database, pack string, confirmRestart bool) (Database, error)
}

// Event names added by section 10.5.
const (
	EventPostgresServer = "postgres_server" // PostgresServer
)

// Codes added by section 10.5.
const (
	CodeRestartRequired = "restart_required"
	CodePackMissing     = "pack_missing"
	CodeMoveFailed      = "move_failed"
)

// PostgresServer is one installed major version (section 10.5): the
// server object of section 10.1 plus its version and measurements.
type PostgresServer struct {
	Postgres
	Major       int      `json:"major"`
	Default     bool     `json:"default"`
	Service     string   `json:"service"`
	DiskBytes   *int64   `json:"diskBytes"`
	MemoryBytes *int64   `json:"memoryBytes"`
	Connections *int     `json:"connections"`
	Databases   int      `json:"databases"`
	Packs       []string `json:"packs"`
}

// PostgresVersion is a version that can be installed.
type PostgresVersion struct {
	Major   int    `json:"major"`
	Version string `json:"version"`
}

// PostgresServers is GET /api/postgres/servers.
type PostgresServers struct {
	Servers   []PostgresServer  `json:"servers"`
	Available []PostgresVersion `json:"available"`
}

// PostgresDatabaseRow is one database on the Databases page.
type PostgresDatabaseRow struct {
	Database
	Site *string `json:"site"`
}

// OldDatabase is a database a move left on its old server.
type OldDatabase struct {
	Name    string  `json:"name"`
	Server  int     `json:"server"`
	MovedTo int     `json:"movedTo"`
	Site    *string `json:"site"`
	MovedAt Time    `json:"movedAt"`
}

// PostgresDatabases is GET /api/postgres/databases.
type PostgresDatabases struct {
	Databases []PostgresDatabaseRow `json:"databases"`
	OldCopies []OldDatabase         `json:"oldCopies"`
}

// MoveResult is POST /api/postgres/databases/{name}/move.
type MoveResult struct {
	Database Database `json:"database"`
	From     int      `json:"from"`
	To       int      `json:"to"`
	Site     *string  `json:"site"`
}

// PackLicense is shown before install.
type PackLicense struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Summary string `json:"summary"`
}

// ExtensionPack is one pack.
type ExtensionPack struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Extension  string      `json:"extension"`
	Extensions []string    `json:"extensions"`
	Version    string      `json:"version"`
	Major      int         `json:"major"`
	SizeBytes  int64       `json:"sizeBytes"`
	Preload    bool        `json:"preload"`
	License    PackLicense `json:"license"`
	Source     string      `json:"source"`
}

// PackPlan is GET /api/postgres/databases/{name}/packs/{pack}/plan.
type PackPlan struct {
	Pack          ExtensionPack `json:"pack"`
	Database      string        `json:"database"`
	Server        int           `json:"server"`
	RestartNeeded bool          `json:"restartNeeded"`
	Sites         []string      `json:"sites"`
	Installed     bool          `json:"installed"`
}

func (s *Server) postgresVersionRoutes() {
	s.handle("GET /api/postgres/servers", requireSession, s.pgv(s.getPostgresServers))
	s.handle("POST /api/postgres/servers", requireSession, s.pgv(s.installPostgresServer))
	s.handle("POST /api/postgres/servers/{major}/{action}", requireSession, s.pgv(s.postgresServerAction))
	s.handle("DELETE /api/postgres/servers/{major}", requireSession, s.pgv(s.removePostgresServer))
	s.handle("GET /api/postgres/databases", requireSession, s.pgv(s.getPostgresDatabases))
	s.handle("POST /api/postgres/databases/{name}/move", requireSession, s.pgv(s.moveDatabase))
	s.handle("DELETE /api/postgres/old-databases/{major}/{name}", requireSession, s.pgv(s.dropOldDatabase))
	s.handle("GET /api/postgres/packs", requireSession, s.pgv(s.getPacks))
	s.handle("GET /api/postgres/databases/{name}/packs/{pack}/plan", requireSession, s.pgv(s.planPack))
	s.handle("POST /api/postgres/databases/{name}/packs", requireSession, s.pgv(s.installPack))
}

type pgvHandler func(b PostgresVersionsBackend, w http.ResponseWriter, r *http.Request) error

// pgv runs h with the optional backend, or answers not_found.
func (s *Server) pgv(h pgvHandler) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		b, ok := s.backend.(PostgresVersionsBackend)
		if !ok {
			return ErrNotFound("This server doesn't run several PostgreSQL versions.")
		}
		return h(b, w, r)
	}
}

func majorParam(r *http.Request) (int, error) {
	n, err := strconv.Atoi(r.PathValue("major"))
	if err != nil || n < 9 || n > 99 {
		return 0, ErrNotFound("There's no such PostgreSQL version.")
	}
	return n, nil
}

func (s *Server) getPostgresServers(b PostgresVersionsBackend, w http.ResponseWriter, r *http.Request) error {
	out, err := b.PostgresServers(r.Context())
	if err != nil {
		return err
	}
	if out.Servers == nil {
		out.Servers = []PostgresServer{}
	}
	if out.Available == nil {
		out.Available = []PostgresVersion{}
	}
	for i := range out.Servers {
		out.Servers[i] = out.Servers[i].normalized()
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (p PostgresServer) normalized() PostgresServer {
	p.Postgres = p.Postgres.normalized()
	if p.Packs == nil {
		p.Packs = []string{}
	}
	return p
}

type installServerBody struct {
	Major *int `json:"major"`
	Port  *int `json:"port"`
}

func (s *Server) installPostgresServer(b PostgresVersionsBackend, w http.ResponseWriter, r *http.Request) error {
	var body installServerBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	var fe fieldErrors
	if body.Major == nil {
		fe.add("major", "Choose a version.")
	}
	port := 0
	if body.Port != nil {
		port = *body.Port
		if port < 1024 || port > 65535 {
			fe.add("port", "Use a port from 1024 to 65535.")
		}
	}
	if e := fe.err(); e != nil {
		return e
	}
	out, err := b.InstallPostgresServer(r.Context(), *body.Major, port)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, out.normalized())
	return nil
}

func (s *Server) postgresServerAction(b PostgresVersionsBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	action := r.PathValue("action")
	switch action {
	case "start", "stop", "restart":
	default:
		return ErrNotFound("There's no such action.")
	}
	var body struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	out, err := b.PostgresServerAction(r.Context(), major, action)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if action == "start" {
		status = http.StatusAccepted
	}
	writeJSON(w, status, out.normalized())
	return nil
}

func (s *Server) removePostgresServer(b PostgresVersionsBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	if err := b.RemovePostgresServer(r.Context(), major); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) getPostgresDatabases(b PostgresVersionsBackend, w http.ResponseWriter, r *http.Request) error {
	out, err := b.PostgresDatabases(r.Context())
	if err != nil {
		return err
	}
	if out.Databases == nil {
		out.Databases = []PostgresDatabaseRow{}
	}
	if out.OldCopies == nil {
		out.OldCopies = []OldDatabase{}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

type moveDatabaseBody struct {
	Major          *int  `json:"major"`
	ConfirmRestart *bool `json:"confirmRestart"`
}

func (s *Server) moveDatabase(b PostgresVersionsBackend, w http.ResponseWriter, r *http.Request) error {
	var body moveDatabaseBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	if body.Major == nil {
		return ErrInvalidInput("major", "Choose a version.")
	}
	out, err := b.MoveDatabase(r.Context(), r.PathValue("name"), *body.Major, body.ConfirmRestart != nil && *body.ConfirmRestart)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) dropOldDatabase(b PostgresVersionsBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	var body deleteBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	if body.Confirm == "" {
		return ErrInvalidInput("confirm", "Type the database's name to confirm.")
	}
	if err := b.DropOldDatabase(r.Context(), major, r.PathValue("name"), body.Confirm); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) getPacks(b PostgresVersionsBackend, w http.ResponseWriter, r *http.Request) error {
	major := 0
	if v := strings.TrimSpace(r.URL.Query().Get("major")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return ErrInvalidInput("major", "Use a version number such as 18.")
		}
		major = n
	}
	packs, err := b.ExtensionPacks(r.Context(), major)
	if err != nil {
		return err
	}
	if packs == nil {
		packs = []ExtensionPack{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"packs": packs})
	return nil
}

func (s *Server) planPack(b PostgresVersionsBackend, w http.ResponseWriter, r *http.Request) error {
	plan, err := b.PlanPack(r.Context(), r.PathValue("name"), r.PathValue("pack"))
	if err != nil {
		return err
	}
	if plan.Sites == nil {
		plan.Sites = []string{}
	}
	writeJSON(w, http.StatusOK, plan)
	return nil
}

type installPackBody struct {
	Pack           *string `json:"pack"`
	ConfirmRestart *bool   `json:"confirmRestart"`
}

func (s *Server) installPack(b PostgresVersionsBackend, w http.ResponseWriter, r *http.Request) error {
	var body installPackBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	if body.Pack == nil || strings.TrimSpace(*body.Pack) == "" {
		return ErrInvalidInput("pack", "Choose a pack.")
	}
	d, err := b.InstallPack(r.Context(), r.PathValue("name"), strings.TrimSpace(*body.Pack), body.ConfirmRestart != nil && *body.ConfirmRestart)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, d)
	return nil
}
