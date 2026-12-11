package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"nextserver/internal/pgbrowser"
)

// DatabaseBrowserBackend serves the database browser, query tool, and
// standalone database management (SPEC section 23). Optional interface:
// backends without it return not_found.
type DatabaseBrowserBackend interface {
	CreateStandaloneDatabase(ctx context.Context, major int, name string) (CreatedDatabase, error)
	DeleteStandaloneDatabase(ctx context.Context, name, confirm string) error
	SetDatabaseOffline(ctx context.Context, name string, offline bool) (Database, error)
	DumpDatabase(ctx context.Context, name, format, file string) error

	DatabaseOverview(ctx context.Context, major int, database string, asAdmin bool) (pgbrowser.SchemaOverview, error)
	TableDetails(ctx context.Context, major int, database string, asAdmin bool, schema, table string) (pgbrowser.TableDetails, error)
	TableRows(ctx context.Context, major int, database string, asAdmin bool, req pgbrowser.TableRowsRequest) (pgbrowser.TableRowsResponse, error)
	PreviewRowEdit(ctx context.Context, major int, database string, asAdmin bool, req pgbrowser.RowEditRequest) (pgbrowser.RowEditPreview, error)
	ApplyRowEdit(ctx context.Context, major int, database string, asAdmin bool, req pgbrowser.RowEditRequest) (pgbrowser.RowEditResult, error)
	ObjectDefinition(ctx context.Context, major int, database string, asAdmin bool, kind, schema, name string) (pgbrowser.ObjectDef, error)
	ExecuteQuery(ctx context.Context, major int, database string, asAdmin bool, req pgbrowser.QueryRequest) (pgbrowser.QueryResponse, error)
	ListRoles(ctx context.Context, major int, database string, asAdmin bool) ([]pgbrowser.RoleInfo, error)
	CreateRole(ctx context.Context, major int, database string, req pgbrowser.CreateRoleRequest) (pgbrowser.RolePasswordResult, error)
	ResetRolePassword(ctx context.Context, major int, database, role, password string) (pgbrowser.RolePasswordResult, error)
}

// CodeConfirmDestructive is returned (409) when a SQL query contains
// DROP DATABASE/SCHEMA/TABLE or TRUNCATE and confirmDestructive was not set.
const CodeConfirmDestructive = "confirm_destructive"

// CreatedDatabase is POST /api/postgres/databases.
type CreatedDatabase struct {
	Database PostgresDatabaseRow `json:"database"`
	URL      string              `json:"url"`
}

func (s *Server) databaseBrowserRoutes() {
	s.handle("POST /api/postgres/databases", requireSession, s.pgb(s.createStandaloneDatabase))
	s.handle("DELETE /api/postgres/databases/{name}", requireSession, s.pgb(s.deleteStandaloneDatabase))
	s.handle("POST /api/postgres/databases/{name}/offline", requireSession, s.pgb(s.setDatabaseOffline))
	s.handle("POST /api/postgres/databases/{name}/backup", requireSession, s.pgb(s.backupSingleDatabase))

	s.handle("GET /api/postgres/servers/{major}/databases/{db}/overview", requireSession, s.pgb(s.dbOverview))
	s.handle("GET /api/postgres/servers/{major}/databases/{db}/tables/{schema}/{table}", requireSession, s.pgb(s.dbTableDetails))
	s.handle("POST /api/postgres/servers/{major}/databases/{db}/tables/{schema}/{table}/rows", requireSession, s.pgb(s.dbTableRows))
	s.handle("POST /api/postgres/servers/{major}/databases/{db}/tables/{schema}/{table}/edit/preview", requireSession, s.pgb(s.dbPreviewRowEdit))
	s.handle("POST /api/postgres/servers/{major}/databases/{db}/tables/{schema}/{table}/edit", requireSession, s.pgb(s.dbApplyRowEdit))
	s.handle("GET /api/postgres/servers/{major}/databases/{db}/objects/{kind}/{schema}/{name}", requireSession, s.pgb(s.dbObjectDef))
	s.handle("POST /api/postgres/servers/{major}/databases/{db}/query", requireSession, s.pgb(s.dbExecuteQuery))
	s.handle("GET /api/postgres/servers/{major}/databases/{db}/roles", requireSession, s.pgb(s.dbListRoles))
	s.handle("POST /api/postgres/servers/{major}/databases/{db}/roles", requireSession, s.pgb(s.dbCreateRole))
	s.handle("POST /api/postgres/servers/{major}/databases/{db}/roles/{role}/password", requireSession, s.pgb(s.dbResetRolePassword))
}

type pgbHandler func(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error

func (s *Server) pgb(h pgbHandler) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		b, ok := s.backend.(DatabaseBrowserBackend)
		if !ok {
			return ErrNotFound("The database browser isn't available on this server.")
		}
		return h(b, w, r)
	}
}

func asAdminParam(r *http.Request) bool {
	v := r.URL.Query().Get("asAdmin")
	return v == "1" || v == "true"
}

func (s *Server) createStandaloneDatabase(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Name   string `json:"name"`
		Server int    `json:"server"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	out, err := b.CreateStandaloneDatabase(r.Context(), body.Server, body.Name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, out)
	return nil
}

func (s *Server) deleteStandaloneDatabase(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Confirm string `json:"confirm"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	if err := b.DeleteStandaloneDatabase(r.Context(), r.PathValue("name"), body.Confirm); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
	return nil
}

func (s *Server) setDatabaseOffline(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Offline bool `json:"offline"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	out, err := b.SetDatabaseOffline(r.Context(), r.PathValue("name"), body.Offline)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) backupSingleDatabase(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Format string `json:"format"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	format := body.Format
	if format == "" {
		format = "custom"
	}
	if format != "custom" && format != "sql" {
		return ErrInvalidInput("format", "Choose custom or sql.")
	}
	name := r.PathValue("name")
	ext := ".dump"
	ctype := "application/octet-stream"
	if format == "sql" {
		ext = ".sql"
		ctype = "application/sql; charset=utf-8"
	}
	tmp, err := os.CreateTemp("", "nextserver-db-backup-*"+ext)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)

	if err := b.DumpDatabase(r.Context(), name, format, tmpPath); err != nil {
		return err
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		return err
	}
	defer f.Close()
	filename := fmt.Sprintf("%s-%s%s", name, time.Now().Format("20060102-150405"), ext)
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
	return nil
}

func (s *Server) dbOverview(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	out, err := b.DatabaseOverview(r.Context(), major, r.PathValue("db"), asAdminParam(r))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) dbTableDetails(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	out, err := b.TableDetails(r.Context(), major, r.PathValue("db"), asAdminParam(r), r.PathValue("schema"), r.PathValue("table"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) dbTableRows(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	var req pgbrowser.TableRowsRequest
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &req); e != nil {
		return e
	}
	req.Schema = r.PathValue("schema")
	req.Table = r.PathValue("table")
	out, err := b.TableRows(r.Context(), major, r.PathValue("db"), asAdminParam(r), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) dbPreviewRowEdit(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	var req pgbrowser.RowEditRequest
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &req); e != nil {
		return e
	}
	req.Schema = r.PathValue("schema")
	req.Table = r.PathValue("table")
	out, err := b.PreviewRowEdit(r.Context(), major, r.PathValue("db"), asAdminParam(r), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) dbApplyRowEdit(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	var req pgbrowser.RowEditRequest
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &req); e != nil {
		return e
	}
	req.Schema = r.PathValue("schema")
	req.Table = r.PathValue("table")
	out, err := b.ApplyRowEdit(r.Context(), major, r.PathValue("db"), asAdminParam(r), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) dbObjectDef(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	out, err := b.ObjectDefinition(r.Context(), major, r.PathValue("db"), asAdminParam(r), r.PathValue("kind"), r.PathValue("schema"), r.PathValue("name"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) dbExecuteQuery(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	var req pgbrowser.QueryRequest
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &req); e != nil {
		return e
	}
	out, err := b.ExecuteQuery(r.Context(), major, r.PathValue("db"), asAdminParam(r), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) dbListRoles(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	out, err := b.ListRoles(r.Context(), major, r.PathValue("db"), asAdminParam(r))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"roles": out})
	return nil
}

func (s *Server) dbCreateRole(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	var req pgbrowser.CreateRoleRequest
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &req); e != nil {
		return e
	}
	out, err := b.CreateRole(r.Context(), major, r.PathValue("db"), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, out)
	return nil
}

func (s *Server) dbResetRolePassword(b DatabaseBrowserBackend, w http.ResponseWriter, r *http.Request) error {
	major, err := majorParam(r)
	if err != nil {
		return err
	}
	var body struct {
		Password string `json:"password"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	out, err := b.ResetRolePassword(r.Context(), major, r.PathValue("db"), r.PathValue("role"), body.Password)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
