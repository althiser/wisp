package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Import is one import of a Docker compose project (SPEC section 14) or an
// IIS site (section 18). The engine owns State, Step and the JSON columns
// (Plan, Choices, Progress, Switch); none of them holds a setting value or
// a password.
type Import struct {
	ID int64
	// Kind is "docker" or "iis" ("" is stored as "docker").
	Kind      string
	Project   string
	Site      string
	State     string
	Step      string
	Plan      string // JSON: the reviewed plan
	Choices   string // JSON: the user's choices
	Progress  string // JSON: step results
	Switch    string // JSON: what Switch over changed (containers, DNS)
	ErrorCode string
	Error     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

const importCols = `id, kind, project, site, state, step, plan, choices, progress, switch, error_code, error, created_at, updated_at`

func scanImport(row interface{ Scan(...any) error }) (Import, error) {
	var r Import
	var created, updated sql.NullInt64
	if err := row.Scan(&r.ID, &r.Kind, &r.Project, &r.Site, &r.State, &r.Step, &r.Plan, &r.Choices, &r.Progress, &r.Switch,
		&r.ErrorCode, &r.Error, &created, &updated); err != nil {
		return Import{}, err
	}
	r.CreatedAt, r.UpdatedAt = fromMillis(created), fromMillis(updated)
	return r, nil
}

// AddImport inserts r and returns it with its ID and times.
func (s *Store) AddImport(ctx context.Context, r Import) (Import, error) {
	now := time.Now()
	r.CreatedAt, r.UpdatedAt = now, now
	if r.Kind == "" {
		r.Kind = "docker"
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO imports(kind, project, site, state, step, plan, choices, progress, switch, error_code, error, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Kind, r.Project, r.Site, r.State, r.Step, r.Plan, r.Choices, r.Progress, r.Switch, r.ErrorCode, r.Error, toMillis(now), toMillis(now))
	if err != nil {
		return Import{}, fmt.Errorf("add import: %w", classify(err))
	}
	r.ID, _ = res.LastInsertId()
	return r, nil
}

// UpdateImport saves every column of r but ID, Project, Plan and CreatedAt,
// and sets UpdatedAt. ErrNotFound if the row is gone.
func (s *Store) UpdateImport(ctx context.Context, r Import) (Import, error) {
	r.UpdatedAt = time.Now()
	res, err := s.db.ExecContext(ctx,
		`UPDATE imports SET site = ?, state = ?, step = ?, choices = ?, progress = ?, switch = ?, error_code = ?, error = ?, updated_at = ?
		 WHERE id = ?`,
		r.Site, r.State, r.Step, r.Choices, r.Progress, r.Switch, r.ErrorCode, r.Error, toMillis(r.UpdatedAt), r.ID)
	if err := rowsAffected(res, err, fmt.Sprintf("update import %d", r.ID)); err != nil {
		return Import{}, err
	}
	return r, nil
}

// SetImportPlan replaces an import's plan (the plan is otherwise kept as
// reviewed; copying the database from Docker again adds the database it
// found).
func (s *Store) SetImportPlan(ctx context.Context, id int64, plan string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE imports SET plan = ?, updated_at = ? WHERE id = ?`, plan, toMillis(time.Now()), id)
	return rowsAffected(res, err, fmt.Sprintf("update import %d plan", id))
}

// GetImport returns one import, or ErrNotFound.
func (s *Store) GetImport(ctx context.Context, id int64) (Import, error) {
	r, err := scanImport(s.db.QueryRowContext(ctx, `SELECT `+importCols+` FROM imports WHERE id = ?`, id))
	if err != nil {
		return Import{}, fmt.Errorf("get import %d: %w", id, classify(err))
	}
	return r, nil
}

// ListImports returns every import, oldest first.
func (s *Store) ListImports(ctx context.Context) ([]Import, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+importCols+` FROM imports ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list imports: %w", err)
	}
	defer rows.Close()
	var out []Import
	for rows.Next() {
		r, err := scanImport(rows)
		if err != nil {
			return nil, fmt.Errorf("list imports: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list imports: %w", err)
	}
	return out, nil
}

// DeleteImport removes one import (ErrNotFound if missing).
func (s *Store) DeleteImport(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM imports WHERE id = ?`, id)
	return rowsAffected(res, err, fmt.Sprintf("delete import %d", id))
}
