package pgbrowser

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// QueryRequest executes one or more SQL statements (SPEC section 23).
type QueryRequest struct {
	SQL                string `json:"sql"`
	AllowChanges       bool   `json:"allowChanges"`
	ConfirmDestructive bool   `json:"confirmDestructive"`
	Limit              int    `json:"limit"`      // default 1000, max 10000
	TimeoutSec         int    `json:"timeoutSec"` // default 60, max 600
}

// QueryResponse returns one result per executed statement.
type QueryResponse struct {
	Results    []StatementResult `json:"results"`
	DurationMs int64             `json:"durationMs"`
}

// StatementResult holds the result of one SQL statement.
type StatementResult struct {
	SQL          string          `json:"sql"`
	Columns      []ResultColumn  `json:"columns"`
	Rows         [][]any         `json:"rows"`
	RowsAffected int64           `json:"rowsAffected"`
	CommandTag   string          `json:"commandTag"`
	Truncated    bool            `json:"truncated"`
	DurationMs   int64           `json:"durationMs"`
	Error        *QueryErrorInfo `json:"error,omitempty"`
}

// ResultColumn describes one column in a result grid.
type ResultColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// QueryErrorInfo carries structured PostgreSQL error details.
type QueryErrorInfo struct {
	Message  string `json:"message"`
	Detail   string `json:"detail,omitempty"`
	Hint     string `json:"hint,omitempty"`
	Position int32  `json:"position,omitempty"`
	Code     string `json:"code,omitempty"`
}

// ExecuteQuery runs SQL statements against the database through pgx.
// By default it runs inside a READ ONLY transaction. When AllowChanges is
// true, destructive statements (DROP DATABASE/SCHEMA/TABLE, TRUNCATE)
// return *DestructiveError unless ConfirmDestructive is true.
func (m *Manager) ExecuteQuery(ctx context.Context, major int, database string, asAdmin bool, req QueryRequest) (QueryResponse, error) {
	stmts := SplitStatements(req.SQL)
	if len(stmts) == 0 {
		return QueryResponse{Results: []StatementResult{}}, nil
	}
	if req.AllowChanges && !req.ConfirmDestructive {
		if ops := DestructiveCheck(req.SQL); len(ops) > 0 {
			return QueryResponse{}, &DestructiveError{Ops: ops}
		}
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 1000
	}
	if limit > 10000 {
		limit = 10000
	}
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	if timeoutSec > 600 {
		timeoutSec = 600
	}

	qctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	p, err := m.pool(qctx, major, database, asAdmin)
	if err != nil {
		return QueryResponse{}, err
	}

	totalStart := time.Now()
	out := QueryResponse{Results: make([]StatementResult, 0, len(stmts))}

	if !req.AllowChanges {
		tx, err := p.BeginTx(qctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return QueryResponse{}, err
		}
		defer tx.Rollback(ctx)
		for _, stmt := range stmts {
			res := runStatement(qctx, tx, stmt, limit)
			out.Results = append(out.Results, res)
			if res.Error != nil {
				break
			}
		}
	} else {
		conn, err := p.Acquire(qctx)
		if err != nil {
			return QueryResponse{}, err
		}
		defer conn.Release()
		for _, stmt := range stmts {
			res := runStatement(qctx, conn, stmt, limit)
			out.Results = append(out.Results, res)
			if res.Error != nil {
				break
			}
		}
	}

	out.DurationMs = time.Since(totalStart).Milliseconds()
	return out, nil
}

type queryRunner interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func runStatement(ctx context.Context, q queryRunner, stmt string, limit int) StatementResult {
	start := time.Now()
	res := StatementResult{
		SQL:     stmt,
		Columns: []ResultColumn{},
		Rows:    [][]any{},
	}
	rows, err := q.Query(ctx, stmt)
	if err != nil {
		res.DurationMs = time.Since(start).Milliseconds()
		res.Error = toQueryError(err)
		return res
	}
	defer rows.Close()

	fds := rows.FieldDescriptions()
	for _, fd := range fds {
		res.Columns = append(res.Columns, ResultColumn{
			Name: string(fd.Name),
			Type: oidTypeName(fd.DataTypeOID),
		})
	}
	for rows.Next() {
		if len(res.Rows) >= limit {
			res.Truncated = true
			rows.Close()
			break
		}
		vals, err := rows.Values()
		if err != nil {
			res.Error = toQueryError(err)
			break
		}
		row := make([]any, len(vals))
		for i, v := range vals {
			row[i] = formatCellValue(v)
		}
		res.Rows = append(res.Rows, row)
	}
	if err := rows.Err(); err != nil && !res.Truncated {
		res.Error = toQueryError(err)
	}
	tag := rows.CommandTag()
	res.CommandTag = tag.String()
	res.RowsAffected = tag.RowsAffected()
	res.DurationMs = time.Since(start).Milliseconds()
	return res
}

func toQueryError(err error) *QueryErrorInfo {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return &QueryErrorInfo{
			Message:  pgErr.Message,
			Detail:   pgErr.Detail,
			Hint:     pgErr.Hint,
			Position: pgErr.Position,
			Code:     pgErr.Code,
		}
	}
	return &QueryErrorInfo{Message: err.Error()}
}

// formatCellValue turns any pgx-decoded value into a clean JSON-safe scalar.
func formatCellValue(v any) any {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case bool:
		return x
	case int16, int32, float32, float64, string:
		return x
	case int64:
		// Keep within JS safe integer range; larger values as string.
		if x > 9007199254740991 || x < -9007199254740991 {
			return fmt.Sprintf("%d", x)
		}
		return x
	case []byte:
		if utf8.Valid(x) && !containsControl(x) {
			return string(x)
		}
		return `\x` + hex.EncodeToString(x)
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case [16]byte:
		return fmt.Sprintf("%x-%x-%x-%x-%x", x[0:4], x[4:6], x[6:8], x[8:10], x[10:16])
	case pgtype.Numeric:
		if !x.Valid {
			return nil
		}
		if b, err := x.MarshalJSON(); err == nil {
			return strings.Trim(string(b), `"`)
		}
		return fmt.Sprint(x)
	case pgtype.Interval:
		if !x.Valid {
			return nil
		}
		return fmt.Sprintf("%d mons %d days %d us", x.Months, x.Days, x.Microseconds)
	case pgtype.Time:
		if !x.Valid {
			return nil
		}
		d := time.Duration(x.Microseconds) * time.Microsecond
		h := d / time.Hour
		d -= h * time.Hour
		m := d / time.Minute
		d -= m * time.Minute
		s := d / time.Second
		return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
	case netip.Prefix:
		return x.String()
	case netip.Addr:
		return x.String()
	case map[string]any, []any:
		if b, err := json.Marshal(x); err == nil {
			return string(b)
		}
		return fmt.Sprint(x)
	default:
		if b, err := json.Marshal(x); err == nil {
			s := string(b)
			if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
				return s[1 : len(s)-1]
			}
			return s
		}
		return fmt.Sprint(x)
	}
}

func containsControl(b []byte) bool {
	for _, c := range b {
		if c < 0x20 && c != '\n' && c != '\r' && c != '\t' {
			return true
		}
	}
	return false
}

func oidTypeName(oid uint32) string {
	switch oid {
	case pgtype.BoolOID:
		return "bool"
	case pgtype.Int2OID:
		return "int2"
	case pgtype.Int4OID:
		return "int4"
	case pgtype.Int8OID:
		return "int8"
	case pgtype.Float4OID:
		return "float4"
	case pgtype.Float8OID:
		return "float8"
	case pgtype.NumericOID:
		return "numeric"
	case pgtype.TextOID:
		return "text"
	case pgtype.VarcharOID:
		return "varchar"
	case pgtype.BPCharOID:
		return "char"
	case pgtype.ByteaOID:
		return "bytea"
	case pgtype.DateOID:
		return "date"
	case pgtype.TimeOID:
		return "time"
	case pgtype.TimestampOID:
		return "timestamp"
	case pgtype.TimestamptzOID:
		return "timestamptz"
	case pgtype.IntervalOID:
		return "interval"
	case pgtype.UUIDOID:
		return "uuid"
	case pgtype.JSONOID:
		return "json"
	case pgtype.JSONBOID:
		return "jsonb"
	case pgtype.InetOID:
		return "inet"
	default:
		return fmt.Sprintf("oid:%d", oid)
	}
}
