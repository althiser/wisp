//go:build windows

package app

import (
	"context"
	"errors"
	"net/http"

	"nextserver/internal/api"
	"nextserver/internal/pgbrowser"
	"nextserver/internal/postgres"
)

// api.DatabaseBrowserBackend: database browser and query tool (SPEC section 23).

var _ api.DatabaseBrowserBackend = (*backend)(nil)

type pgBrowserConnProvider struct {
	pg *postgres.Manager
}

func (p pgBrowserConnProvider) BrowserConn(ctx context.Context, major int, database string, asAdmin bool) (pgbrowser.ConnInfo, error) {
	ci, err := p.pg.DatabaseConn(ctx, major, database, asAdmin)
	if err != nil {
		return pgbrowser.ConnInfo{}, err
	}
	return pgbrowser.ConnInfo{
		Host:     ci.Host,
		Port:     ci.Port,
		Database: ci.Database,
		User:     ci.User,
		Password: ci.Password,
		Major:    ci.Major,
	}, nil
}

func pgbErr(err error) error {
	if err == nil {
		return nil
	}
	var de *pgbrowser.DestructiveError
	if errors.As(err, &de) {
		return &api.Error{
			Status:  http.StatusConflict,
			Code:    api.CodeConfirmDestructive,
			Message: de.Error(),
		}
	}
	var pe *postgres.Error
	if errors.As(err, &pe) {
		return pgErr(err)
	}
	return &api.Error{Status: http.StatusBadRequest, Code: api.CodeInvalidInput, Message: err.Error()}
}

func (b *backend) CreateStandaloneDatabase(ctx context.Context, major int, name string) (api.CreatedDatabase, error) {
	db, u, err := b.a.pg.CreateStandaloneDatabase(ctx, major, name)
	if err != nil {
		return api.CreatedDatabase{}, pgErr(err)
	}
	return api.CreatedDatabase{
		Database: api.PostgresDatabaseRow{Database: *databaseOut(db), Site: nil},
		URL:      u,
	}, nil
}

func (b *backend) DeleteStandaloneDatabase(ctx context.Context, name, confirm string) error {
	if err := b.a.pg.DeleteStandaloneDatabase(ctx, name, confirm); err != nil {
		return pgErr(err)
	}
	if b.a.pgb != nil {
		b.a.pgb.DropPool(0, name)
	}
	return nil
}

func (b *backend) SetDatabaseOffline(ctx context.Context, name string, offline bool) (api.Database, error) {
	db, err := b.a.pg.SetDatabaseOffline(ctx, name, offline)
	if err != nil {
		return api.Database{}, pgErr(err)
	}
	if offline && b.a.pgb != nil {
		b.a.pgb.DropPool(0, name)
	}
	return *databaseOut(db), nil
}

func (b *backend) DumpDatabase(ctx context.Context, name, format, file string) error {
	if err := b.a.pg.DumpFormat(ctx, name, format, file); err != nil {
		return pgErr(err)
	}
	return nil
}

func (b *backend) DatabaseOverview(ctx context.Context, major int, database string, asAdmin bool) (pgbrowser.SchemaOverview, error) {
	out, err := b.a.pgb.Overview(ctx, major, database, asAdmin)
	return out, pgbErr(err)
}

func (b *backend) TableDetails(ctx context.Context, major int, database string, asAdmin bool, schema, table string) (pgbrowser.TableDetails, error) {
	out, err := b.a.pgb.TableDetails(ctx, major, database, asAdmin, schema, table)
	return out, pgbErr(err)
}

func (b *backend) TableRows(ctx context.Context, major int, database string, asAdmin bool, req pgbrowser.TableRowsRequest) (pgbrowser.TableRowsResponse, error) {
	out, err := b.a.pgb.TableRows(ctx, major, database, asAdmin, req)
	return out, pgbErr(err)
}

func (b *backend) PreviewRowEdit(ctx context.Context, major int, database string, asAdmin bool, req pgbrowser.RowEditRequest) (pgbrowser.RowEditPreview, error) {
	out, err := b.a.pgb.PreviewRowEdit(ctx, major, database, asAdmin, req)
	return out, pgbErr(err)
}

func (b *backend) ApplyRowEdit(ctx context.Context, major int, database string, asAdmin bool, req pgbrowser.RowEditRequest) (pgbrowser.RowEditResult, error) {
	out, err := b.a.pgb.ApplyRowEdit(ctx, major, database, asAdmin, req)
	return out, pgbErr(err)
}

func (b *backend) ObjectDefinition(ctx context.Context, major int, database string, asAdmin bool, kind, schema, name string) (pgbrowser.ObjectDef, error) {
	out, err := b.a.pgb.ObjectDefinition(ctx, major, database, asAdmin, kind, schema, name)
	return out, pgbErr(err)
}

func (b *backend) ExecuteQuery(ctx context.Context, major int, database string, asAdmin bool, req pgbrowser.QueryRequest) (pgbrowser.QueryResponse, error) {
	out, err := b.a.pgb.ExecuteQuery(ctx, major, database, asAdmin, req)
	return out, pgbErr(err)
}

func (b *backend) ListRoles(ctx context.Context, major int, database string, asAdmin bool) ([]pgbrowser.RoleInfo, error) {
	out, err := b.a.pgb.ListRoles(ctx, major, database, asAdmin)
	return out, pgbErr(err)
}

func (b *backend) CreateRole(ctx context.Context, major int, database string, req pgbrowser.CreateRoleRequest) (pgbrowser.RolePasswordResult, error) {
	out, err := b.a.pgb.CreateRole(ctx, major, database, req)
	return out, pgbErr(err)
}

func (b *backend) ResetRolePassword(ctx context.Context, major int, database, role, password string) (pgbrowser.RolePasswordResult, error) {
	out, err := b.a.pgb.ResetRolePassword(ctx, major, database, role, password)
	return out, pgbErr(err)
}
