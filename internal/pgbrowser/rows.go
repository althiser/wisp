package pgbrowser

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ColumnFilter is one simple per-column filter on the table grid.
type ColumnFilter struct {
	Column string `json:"column"`
	Op     string `json:"op"` // "eq", "neq", "contains", "gt", "lt", "is_null", "not_null"
	Value  string `json:"value"`
}

// TableRowsRequest asks for a page of rows from schema.table.
type TableRowsRequest struct {
	Schema   string         `json:"schema"`
	Table    string         `json:"table"`
	Page     int            `json:"page"`     // 1-based, default 1
	PageSize int            `json:"pageSize"` // default 100, max 500
	SortCol  string         `json:"sortCol"`
	SortDir  string         `json:"sortDir"` // "asc" | "desc"
	Filters  []ColumnFilter `json:"filters"`
}

// TableRowsResponse is one page of a table's rows.
type TableRowsResponse struct {
	Columns       []ResultColumn `json:"columns"`
	Rows          [][]any        `json:"rows"`
	Page          int            `json:"page"`
	PageSize      int            `json:"pageSize"`
	HasMore       bool           `json:"hasMore"`
	TotalRows     *int64         `json:"totalRows"`     // nil if too expensive to count
	TotalExact    bool           `json:"totalExact"`    // true = exact COUNT(*), false = reltuples estimate
	PrimaryKey    []string       `json:"primaryKey"`
}

// RowEditOp describes one grid mutation (update, insert, delete).
type RowEditRequest struct {
	Schema       string           `json:"schema"`
	Table        string           `json:"table"`
	Op           string           `json:"op"` // "update" | "insert" | "delete"
	AllowChanges bool             `json:"allowChanges"`
	// Primary key values identifying the row (for update) or rows (for delete).
	Key    map[string]any   `json:"key,omitempty"`
	Keys   []map[string]any `json:"keys,omitempty"`
	// Column -> value pairs to set (for update/insert).
	Values map[string]any   `json:"values,omitempty"`
}

// RowEditPreview returns the SQL statement(s) a row edit will execute.
type RowEditPreview struct {
	SQL string `json:"sql"`
}

// RowEditResult reports the outcome of applying a row edit.
type RowEditResult struct {
	SQL          string `json:"sql"`
	RowsAffected int64  `json:"rowsAffected"`
}

// TableRows fetches one page of rows from schema.table in a READ ONLY
// transaction, validating all column names against the table's schema.
func (m *Manager) TableRows(ctx context.Context, major int, database string, asAdmin bool, req TableRowsRequest) (TableRowsResponse, error) {
	p, err := m.pool(ctx, major, database, asAdmin)
	if err != nil {
		return TableRowsResponse{}, err
	}
	tx, err := p.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return TableRowsResponse{}, err
	}
	defer tx.Rollback(ctx)

	details, err := tableDetailsTx(ctx, tx, req.Schema, req.Table)
	if err != nil {
		return TableRowsResponse{}, err
	}
	colSet := map[string]bool{}
	for _, c := range details.Columns {
		colSet[c.Name] = true
	}

	page := req.Page
	if page < 1 {
		page = 1
	}
	pageSize := req.PageSize
	if pageSize <= 0 {
		pageSize = 100
	}
	if pageSize > 500 {
		pageSize = 500
	}

	var whereParts []string
	var args []any
	for _, f := range req.Filters {
		if !colSet[f.Column] {
			return TableRowsResponse{}, fmt.Errorf("unknown column %q", f.Column)
		}
		qcol := QuoteIdent(f.Column)
		switch f.Op {
		case "is_null":
			whereParts = append(whereParts, qcol+" IS NULL")
		case "not_null":
			whereParts = append(whereParts, qcol+" IS NOT NULL")
		case "eq":
			args = append(args, f.Value)
			whereParts = append(whereParts, fmt.Sprintf("%s::text = $%d", qcol, len(args)))
		case "neq":
			args = append(args, f.Value)
			whereParts = append(whereParts, fmt.Sprintf("%s::text <> $%d", qcol, len(args)))
		case "contains":
			args = append(args, "%"+f.Value+"%")
			whereParts = append(whereParts, fmt.Sprintf("%s::text ILIKE $%d", qcol, len(args)))
		case "gt":
			args = append(args, f.Value)
			whereParts = append(whereParts, fmt.Sprintf("%s::text > $%d", qcol, len(args)))
		case "lt":
			args = append(args, f.Value)
			whereParts = append(whereParts, fmt.Sprintf("%s::text < $%d", qcol, len(args)))
		default:
			return TableRowsResponse{}, fmt.Errorf("unsupported filter operator %q", f.Op)
		}
	}

	whereSQL := ""
	if len(whereParts) > 0 {
		whereSQL = " WHERE " + strings.Join(whereParts, " AND ")
	}

	orderSQL := ""
	if req.SortCol != "" {
		if !colSet[req.SortCol] {
			return TableRowsResponse{}, fmt.Errorf("unknown sort column %q", req.SortCol)
		}
		dir := "ASC"
		if strings.EqualFold(req.SortDir, "desc") {
			dir = "DESC"
		}
		orderSQL = " ORDER BY " + QuoteIdent(req.SortCol) + " " + dir
	} else if len(details.PrimaryKey) > 0 {
		pkCols := make([]string, len(details.PrimaryKey))
		for i, c := range details.PrimaryKey {
			pkCols[i] = QuoteIdent(c)
		}
		orderSQL = " ORDER BY " + strings.Join(pkCols, ", ") + " ASC"
	}

	tbl := QuoteIdent(req.Schema) + "." + QuoteIdent(req.Table)
	offset := (page - 1) * pageSize
	selectSQL := fmt.Sprintf("SELECT * FROM %s%s%s LIMIT %d OFFSET %d", tbl, whereSQL, orderSQL, pageSize+1, offset)

	rows, err := tx.Query(ctx, selectSQL, args...)
	if err != nil {
		return TableRowsResponse{}, err
	}
	defer rows.Close()

	out := TableRowsResponse{
		Columns:    []ResultColumn{},
		Rows:       [][]any{},
		Page:       page,
		PageSize:   pageSize,
		PrimaryKey: details.PrimaryKey,
	}
	for _, fd := range rows.FieldDescriptions() {
		out.Columns = append(out.Columns, ResultColumn{
			Name: string(fd.Name),
			Type: oidTypeName(fd.DataTypeOID),
		})
	}
	for rows.Next() {
		if len(out.Rows) >= pageSize {
			out.HasMore = true
			rows.Close()
			break
		}
		vals, err := rows.Values()
		if err != nil {
			return TableRowsResponse{}, err
		}
		row := make([]any, len(vals))
		for i, v := range vals {
			row[i] = formatCellValue(v)
		}
		out.Rows = append(out.Rows, row)
	}
	if err := rows.Err(); err != nil && !out.HasMore {
		return TableRowsResponse{}, err
	}

	// Cheap total row count: exact count when small (<= 50,000 estimated rows),
	// otherwise the planner's reltuples estimate when unfiltered.
	if details.EstimatedRows <= 50000 {
		var exact int64
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+tbl+whereSQL, args...).Scan(&exact); err == nil {
			out.TotalRows = &exact
			out.TotalExact = true
		}
	} else if len(whereParts) == 0 {
		est := details.EstimatedRows
		out.TotalRows = &est
		out.TotalExact = false
	}

	return out, nil
}

// buildRowEditSQL builds both the human-readable preview SQL and the
// parameterized execution SQL + args for a row edit, after validating
// columns and primary key against details.
func buildRowEditSQL(details TableDetails, req RowEditRequest) (preview string, execSQL string, args []any, err error) {
	if len(details.PrimaryKey) == 0 {
		return "", "", nil, errors.New("this table has no primary key; row editing requires a primary key")
	}
	colSet := map[string]bool{}
	for _, c := range details.Columns {
		colSet[c.Name] = true
	}
	tbl := QuoteIdent(details.Schema) + "." + QuoteIdent(details.Name)

	switch req.Op {
	case "update":
		if len(req.Values) == 0 {
			return "", "", nil, errors.New("no column values to update")
		}
		valCols := make([]string, 0, len(req.Values))
		for k := range req.Values {
			if !colSet[k] {
				return "", "", nil, fmt.Errorf("unknown column %q", k)
			}
			valCols = append(valCols, k)
		}
		sort.Strings(valCols)

		var setPreview, setExec []string
		for _, col := range valCols {
			v := req.Values[col]
			setPreview = append(setPreview, fmt.Sprintf("%s = %s", QuoteIdent(col), formatSQLValue(v)))
			if v == nil {
				setExec = append(setExec, QuoteIdent(col)+" = NULL")
			} else {
				args = append(args, v)
				setExec = append(setExec, fmt.Sprintf("%s = $%d", QuoteIdent(col), len(args)))
			}
		}

		var wherePreview, whereExec []string
		for _, pk := range details.PrimaryKey {
			kv, ok := req.Key[pk]
			if !ok {
				return "", "", nil, fmt.Errorf("missing primary key column %q", pk)
			}
			wherePreview = append(wherePreview, fmt.Sprintf("%s = %s", QuoteIdent(pk), formatSQLValue(kv)))
			args = append(args, kv)
			whereExec = append(whereExec, fmt.Sprintf("%s = $%d", QuoteIdent(pk), len(args)))
		}
		preview = fmt.Sprintf("UPDATE %s SET %s WHERE %s;", tbl, strings.Join(setPreview, ", "), strings.Join(wherePreview, " AND "))
		execSQL = fmt.Sprintf("UPDATE %s SET %s WHERE %s", tbl, strings.Join(setExec, ", "), strings.Join(whereExec, " AND "))
		return preview, execSQL, args, nil

	case "insert":
		valCols := make([]string, 0, len(req.Values))
		for k := range req.Values {
			if !colSet[k] {
				return "", "", nil, fmt.Errorf("unknown column %q", k)
			}
			valCols = append(valCols, k)
		}
		sort.Strings(valCols)
		if len(valCols) == 0 {
			preview = fmt.Sprintf("INSERT INTO %s DEFAULT VALUES;", tbl)
			execSQL = fmt.Sprintf("INSERT INTO %s DEFAULT VALUES", tbl)
			return preview, execSQL, nil, nil
		}
		var qCols, pVals, eVals []string
		for _, col := range valCols {
			v := req.Values[col]
			qCols = append(qCols, QuoteIdent(col))
			pVals = append(pVals, formatSQLValue(v))
			if v == nil {
				eVals = append(eVals, "NULL")
			} else {
				args = append(args, v)
				eVals = append(eVals, fmt.Sprintf("$%d", len(args)))
			}
		}
		preview = fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s);", tbl, strings.Join(qCols, ", "), strings.Join(pVals, ", "))
		execSQL = fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", tbl, strings.Join(qCols, ", "), strings.Join(eVals, ", "))
		return preview, execSQL, args, nil

	case "delete":
		keys := req.Keys
		if len(keys) == 0 && len(req.Key) > 0 {
			keys = []map[string]any{req.Key}
		}
		if len(keys) == 0 {
			return "", "", nil, errors.New("no rows selected to delete")
		}
		var orPreview, orExec []string
		for _, kmap := range keys {
			var andPreview, andExec []string
			for _, pk := range details.PrimaryKey {
				kv, ok := kmap[pk]
				if !ok {
					return "", "", nil, fmt.Errorf("missing primary key column %q", pk)
				}
				andPreview = append(andPreview, fmt.Sprintf("%s = %s", QuoteIdent(pk), formatSQLValue(kv)))
				args = append(args, kv)
				andExec = append(andExec, fmt.Sprintf("%s = $%d", QuoteIdent(pk), len(args)))
			}
			orPreview = append(orPreview, "("+strings.Join(andPreview, " AND ")+")")
			orExec = append(orExec, "("+strings.Join(andExec, " AND ")+")")
		}
		preview = fmt.Sprintf("DELETE FROM %s WHERE %s;", tbl, strings.Join(orPreview, " OR "))
		execSQL = fmt.Sprintf("DELETE FROM %s WHERE %s", tbl, strings.Join(orExec, " OR "))
		return preview, execSQL, args, nil

	default:
		return "", "", nil, fmt.Errorf("unsupported row edit op %q", req.Op)
	}
}

// PreviewRowEdit returns the exact SQL that ApplyRowEdit will run without
// modifying any data.
func (m *Manager) PreviewRowEdit(ctx context.Context, major int, database string, asAdmin bool, req RowEditRequest) (RowEditPreview, error) {
	details, err := m.TableDetails(ctx, major, database, asAdmin, req.Schema, req.Table)
	if err != nil {
		return RowEditPreview{}, err
	}
	preview, _, _, err := buildRowEditSQL(details, req)
	if err != nil {
		return RowEditPreview{}, err
	}
	return RowEditPreview{SQL: preview}, nil
}

// ApplyRowEdit executes a validated row update, insert, or delete.
// Requires req.AllowChanges == true.
func (m *Manager) ApplyRowEdit(ctx context.Context, major int, database string, asAdmin bool, req RowEditRequest) (RowEditResult, error) {
	if !req.AllowChanges {
		return RowEditResult{}, errors.New("turn on \"Allow changes\" to edit rows")
	}
	details, err := m.TableDetails(ctx, major, database, asAdmin, req.Schema, req.Table)
	if err != nil {
		return RowEditResult{}, err
	}
	preview, execSQL, args, err := buildRowEditSQL(details, req)
	if err != nil {
		return RowEditResult{}, err
	}
	p, err := m.pool(ctx, major, database, asAdmin)
	if err != nil {
		return RowEditResult{}, err
	}
	tx, err := p.Begin(ctx)
	if err != nil {
		return RowEditResult{}, err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, execSQL, args...)
	if err != nil {
		return RowEditResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return RowEditResult{}, err
	}
	return RowEditResult{SQL: preview, RowsAffected: tag.RowsAffected()}, nil
}
