package pgbrowser

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// SchemaOverview lists every non-system schema and its objects, plus
// installed extensions.
type SchemaOverview struct {
	Schemas    []SchemaObjects `json:"schemas"`
	Extensions []ExtensionInfo `json:"extensions"`
}

// SchemaObjects groups objects in one schema.
type SchemaObjects struct {
	Name              string        `json:"name"`
	Tables            []TableSummary `json:"tables"`
	Views             []string      `json:"views"`
	MaterializedViews []string      `json:"materializedViews"`
	Functions         []FunctionRef `json:"functions"`
	Sequences         []string      `json:"sequences"`
	Triggers          []TriggerRef  `json:"triggers"`
}

// TableSummary is a table in the sidebar.
type TableSummary struct {
	Name          string `json:"name"`
	EstimatedRows int64  `json:"estimatedRows"`
	SizeBytes     int64  `json:"sizeBytes"`
}

// FunctionRef identifies a function or procedure (including its argument
// signature so overloaded functions are distinct).
type FunctionRef struct {
	OID       uint32 `json:"oid"`
	Name      string `json:"name"`
	Kind      string `json:"kind"` // "function" | "procedure"
	Arguments string `json:"arguments"`
	Returns   string `json:"returns"`
}

// TriggerRef identifies a trigger on a table.
type TriggerRef struct {
	Name  string `json:"name"`
	Table string `json:"table"`
}

// ExtensionInfo describes one extension installed in the database.
type ExtensionInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Schema  string `json:"schema"`
	Comment string `json:"comment"`
}

// TableDetails holds Columns, Indexes, Constraints, and SQL definition for a table.
type TableDetails struct {
	Schema        string           `json:"schema"`
	Name          string           `json:"name"`
	Columns       []ColumnInfo     `json:"columns"`
	Indexes       []IndexInfo      `json:"indexes"`
	Constraints   []ConstraintInfo `json:"constraints"`
	PrimaryKey    []string         `json:"primaryKey"`
	EstimatedRows int64            `json:"estimatedRows"`
	SizeBytes     int64            `json:"sizeBytes"`
	SQL           string           `json:"sql"`
}

// ColumnInfo describes one table column.
type ColumnInfo struct {
	Name         string  `json:"name"`
	Type         string  `json:"type"`
	Nullable     bool    `json:"nullable"`
	Default      *string `json:"default"`
	IsPrimaryKey bool    `json:"isPrimaryKey"`
	Comment      string  `json:"comment"`
}

// IndexInfo describes one table index.
type IndexInfo struct {
	Name       string `json:"name"`
	Definition string `json:"definition"`
	Unique     bool   `json:"unique"`
	Primary    bool   `json:"primary"`
}

// ConstraintInfo describes one table constraint.
type ConstraintInfo struct {
	Name       string `json:"name"`
	Type       string `json:"type"` // "primary", "foreign", "unique", "check", "exclusion"
	Definition string `json:"definition"`
}

// ObjectDef holds the SQL definition of a view, materialized view,
// function, sequence, or trigger.
type ObjectDef struct {
	Kind       string `json:"kind"`
	Schema     string `json:"schema"`
	Name       string `json:"name"`
	Definition string `json:"definition"`
}

// Overview returns all user schemas, their objects, and installed extensions.
func (m *Manager) Overview(ctx context.Context, major int, database string, asAdmin bool) (SchemaOverview, error) {
	p, err := m.pool(ctx, major, database, asAdmin)
	if err != nil {
		return SchemaOverview{}, err
	}
	tx, err := p.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return SchemaOverview{}, err
	}
	defer tx.Rollback(ctx)

	var out SchemaOverview
	schemaIdx := map[string]int{}

	// 1. Schemas
	rows, err := tx.Query(ctx, `
		SELECT nspname
		FROM pg_namespace
		WHERE nspname NOT IN ('pg_catalog', 'information_schema')
		  AND nspname NOT LIKE 'pg_toast%'
		  AND nspname NOT LIKE 'pg_temp_%'
		ORDER BY CASE WHEN nspname = 'public' THEN 0 ELSE 1 END, nspname`)
	if err != nil {
		return SchemaOverview{}, fmt.Errorf("list schemas: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return SchemaOverview{}, err
		}
		schemaIdx[name] = len(out.Schemas)
		out.Schemas = append(out.Schemas, SchemaObjects{
			Name:              name,
			Tables:            []TableSummary{},
			Views:             []string{},
			MaterializedViews: []string{},
			Functions:         []FunctionRef{},
			Sequences:         []string{},
			Triggers:          []TriggerRef{},
		})
	}
	rows.Close()

	// 2. Tables, views, materialized views, sequences
	rows, err = tx.Query(ctx, `
		SELECT n.nspname, c.relname, c.relkind::text,
		       GREATEST(c.reltuples::bigint, 0),
		       COALESCE(pg_total_relation_size(c.oid), 0)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S')
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		  AND n.nspname NOT LIKE 'pg_toast%'
		  AND n.nspname NOT LIKE 'pg_temp_%'
		ORDER BY n.nspname, c.relname`)
	if err != nil {
		return SchemaOverview{}, fmt.Errorf("list relations: %w", err)
	}
	for rows.Next() {
		var sch, rel, kind string
		var est, sz int64
		if err := rows.Scan(&sch, &rel, &kind, &est, &sz); err != nil {
			rows.Close()
			return SchemaOverview{}, err
		}
		idx, ok := schemaIdx[sch]
		if !ok {
			continue
		}
		switch kind {
		case "r", "p":
			out.Schemas[idx].Tables = append(out.Schemas[idx].Tables, TableSummary{Name: rel, EstimatedRows: est, SizeBytes: sz})
		case "v":
			out.Schemas[idx].Views = append(out.Schemas[idx].Views, rel)
		case "m":
			out.Schemas[idx].MaterializedViews = append(out.Schemas[idx].MaterializedViews, rel)
		case "S":
			out.Schemas[idx].Sequences = append(out.Schemas[idx].Sequences, rel)
		}
	}
	rows.Close()

	// 3. Functions and procedures
	rows, err = tx.Query(ctx, `
		SELECT n.nspname, p.oid, p.proname, p.prokind::text,
		       pg_get_function_identity_arguments(p.oid),
		       CASE WHEN p.prokind = 'p' THEN '' ELSE pg_get_function_result(p.oid) END
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE p.prokind IN ('f', 'p')
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		  AND n.nspname NOT LIKE 'pg_toast%'
		  AND n.nspname NOT LIKE 'pg_temp_%'
		ORDER BY n.nspname, p.proname, p.oid`)
	if err != nil {
		return SchemaOverview{}, fmt.Errorf("list functions: %w", err)
	}
	for rows.Next() {
		var sch, name, prokind, args, ret string
		var oid uint32
		if err := rows.Scan(&sch, &oid, &name, &prokind, &args, &ret); err != nil {
			rows.Close()
			return SchemaOverview{}, err
		}
		idx, ok := schemaIdx[sch]
		if !ok {
			continue
		}
		kind := "function"
		if prokind == "p" {
			kind = "procedure"
		}
		out.Schemas[idx].Functions = append(out.Schemas[idx].Functions, FunctionRef{
			OID: oid, Name: name, Kind: kind, Arguments: args, Returns: ret,
		})
	}
	rows.Close()

	// 4. Triggers (non-internal)
	rows, err = tx.Query(ctx, `
		SELECT n.nspname, t.tgname, c.relname
		FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT t.tgisinternal
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		  AND n.nspname NOT LIKE 'pg_toast%'
		  AND n.nspname NOT LIKE 'pg_temp_%'
		ORDER BY n.nspname, c.relname, t.tgname`)
	if err != nil {
		return SchemaOverview{}, fmt.Errorf("list triggers: %w", err)
	}
	for rows.Next() {
		var sch, tg, tbl string
		if err := rows.Scan(&sch, &tg, &tbl); err != nil {
			rows.Close()
			return SchemaOverview{}, err
		}
		if idx, ok := schemaIdx[sch]; ok {
			out.Schemas[idx].Triggers = append(out.Schemas[idx].Triggers, TriggerRef{Name: tg, Table: tbl})
		}
	}
	rows.Close()

	// 5. Installed extensions
	rows, err = tx.Query(ctx, `
		SELECT e.extname, e.extversion, n.nspname, COALESCE(d.description, '')
		FROM pg_extension e
		JOIN pg_namespace n ON n.oid = e.extnamespace
		LEFT JOIN pg_description d ON d.objoid = e.oid AND d.classoid = 'pg_extension'::regclass
		ORDER BY e.extname`)
	if err != nil {
		return SchemaOverview{}, fmt.Errorf("list extensions: %w", err)
	}
	out.Extensions = []ExtensionInfo{}
	for rows.Next() {
		var ex ExtensionInfo
		if err := rows.Scan(&ex.Name, &ex.Version, &ex.Schema, &ex.Comment); err != nil {
			rows.Close()
			return SchemaOverview{}, err
		}
		out.Extensions = append(out.Extensions, ex)
	}
	rows.Close()

	if out.Schemas == nil {
		out.Schemas = []SchemaObjects{}
	}
	return out, nil
}

// TableDetails returns columns, indexes, constraints, primary key, and SQL DDL for schema.table.
func (m *Manager) TableDetails(ctx context.Context, major int, database string, asAdmin bool, schema, table string) (TableDetails, error) {
	p, err := m.pool(ctx, major, database, asAdmin)
	if err != nil {
		return TableDetails{}, err
	}
	tx, err := p.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return TableDetails{}, err
	}
	defer tx.Rollback(ctx)
	return tableDetailsTx(ctx, tx, schema, table)
}

func tableDetailsTx(ctx context.Context, tx pgx.Tx, schema, table string) (TableDetails, error) {
	var oid uint32
	var est, sz int64
	err := tx.QueryRow(ctx, `
		SELECT c.oid, GREATEST(c.reltuples::bigint, 0), COALESCE(pg_total_relation_size(c.oid), 0)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r', 'p', 'v', 'm')`,
		schema, table).Scan(&oid, &est, &sz)
	if err != nil {
		return TableDetails{}, fmt.Errorf("table %s.%s not found: %w", schema, table, err)
	}

	out := TableDetails{
		Schema:        schema,
		Name:          table,
		Columns:       []ColumnInfo{},
		Indexes:       []IndexInfo{},
		Constraints:   []ConstraintInfo{},
		PrimaryKey:    []string{},
		EstimatedRows: est,
		SizeBytes:     sz,
	}

	// Primary key column numbers
	pkSet := map[int16]bool{}
	pkOrder := []int16{}
	rows, err := tx.Query(ctx, `
		SELECT a.attnum, a.attname
		FROM pg_index i
		JOIN unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON true
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum
		WHERE i.indrelid = $1 AND i.indisprimary
		ORDER BY k.ord`, oid)
	if err != nil {
		return TableDetails{}, err
	}
	for rows.Next() {
		var num int16
		var name string
		if err := rows.Scan(&num, &name); err != nil {
			rows.Close()
			return TableDetails{}, err
		}
		pkSet[num] = true
		pkOrder = append(pkOrder, num)
		out.PrimaryKey = append(out.PrimaryKey, name)
	}
	rows.Close()
	_ = pkOrder

	// Columns
	rows, err = tx.Query(ctx, `
		SELECT a.attnum, a.attname, format_type(a.atttypid, a.atttypmod),
		       NOT a.attnotnull, pg_get_expr(ad.adbin, ad.adrelid),
		       COALESCE(d.description, '')
		FROM pg_attribute a
		LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
		LEFT JOIN pg_description d ON d.objoid = a.attrelid AND d.objsubid = a.attnum AND d.classoid = 'pg_class'::regclass
		WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum`, oid)
	if err != nil {
		return TableDetails{}, err
	}
	for rows.Next() {
		var num int16
		var c ColumnInfo
		if err := rows.Scan(&num, &c.Name, &c.Type, &c.Nullable, &c.Default, &c.Comment); err != nil {
			rows.Close()
			return TableDetails{}, err
		}
		c.IsPrimaryKey = pkSet[num]
		out.Columns = append(out.Columns, c)
	}
	rows.Close()

	// Indexes
	rows, err = tx.Query(ctx, `
		SELECT ic.relname, pg_get_indexdef(i.indexrelid), i.indisunique, i.indisprimary
		FROM pg_index i
		JOIN pg_class ic ON ic.oid = i.indexrelid
		WHERE i.indrelid = $1
		ORDER BY i.indisprimary DESC, ic.relname`, oid)
	if err != nil {
		return TableDetails{}, err
	}
	for rows.Next() {
		var idx IndexInfo
		if err := rows.Scan(&idx.Name, &idx.Definition, &idx.Unique, &idx.Primary); err != nil {
			rows.Close()
			return TableDetails{}, err
		}
		out.Indexes = append(out.Indexes, idx)
	}
	rows.Close()

	// Constraints
	rows, err = tx.Query(ctx, `
		SELECT conname, contype::text, pg_get_constraintdef(oid, true)
		FROM pg_constraint
		WHERE conrelid = $1
		ORDER BY CASE contype WHEN 'p' THEN 0 WHEN 'u' THEN 1 WHEN 'f' THEN 2 WHEN 'c' THEN 3 ELSE 4 END, conname`, oid)
	if err != nil {
		return TableDetails{}, err
	}
	for rows.Next() {
		var con ConstraintInfo
		var ct string
		if err := rows.Scan(&con.Name, &ct, &con.Definition); err != nil {
			rows.Close()
			return TableDetails{}, err
		}
		switch ct {
		case "p":
			con.Type = "primary"
		case "f":
			con.Type = "foreign"
		case "u":
			con.Type = "unique"
		case "c":
			con.Type = "check"
		case "x":
			con.Type = "exclusion"
		default:
			con.Type = ct
		}
		out.Constraints = append(out.Constraints, con)
	}
	rows.Close()

	out.SQL = buildTableDDL(out)
	return out, nil
}

func buildTableDDL(t TableDetails) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s.%s (\n", QuoteIdent(t.Schema), QuoteIdent(t.Name))
	lines := make([]string, 0, len(t.Columns)+len(t.Constraints))
	for _, c := range t.Columns {
		var col strings.Builder
		fmt.Fprintf(&col, "    %s %s", QuoteIdent(c.Name), c.Type)
		if !c.Nullable {
			col.WriteString(" NOT NULL")
		}
		if c.Default != nil && *c.Default != "" {
			col.WriteString(" DEFAULT " + *c.Default)
		}
		lines = append(lines, col.String())
	}
	for _, con := range t.Constraints {
		lines = append(lines, fmt.Sprintf("    CONSTRAINT %s %s", QuoteIdent(con.Name), con.Definition))
	}
	b.WriteString(strings.Join(lines, ",\n"))
	b.WriteString("\n);\n")
	for _, idx := range t.Indexes {
		if idx.Primary {
			continue
		}
		b.WriteString("\n" + idx.Definition + ";\n")
	}
	return b.String()
}

// ObjectDefinition returns the SQL definition for a view, materialized view,
// function/procedure (name is OID string), sequence, or trigger (name is "table.trigger").
func (m *Manager) ObjectDefinition(ctx context.Context, major int, database string, asAdmin bool, kind, schema, name string) (ObjectDef, error) {
	p, err := m.pool(ctx, major, database, asAdmin)
	if err != nil {
		return ObjectDef{}, err
	}
	tx, err := p.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return ObjectDef{}, err
	}
	defer tx.Rollback(ctx)

	out := ObjectDef{Kind: kind, Schema: schema, Name: name}
	switch kind {
	case "view", "materialized_view":
		var def string
		err = tx.QueryRow(ctx, `
			SELECT pg_get_viewdef(c.oid, true)
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2`, schema, name).Scan(&def)
		if err != nil {
			return ObjectDef{}, err
		}
		prefix := "CREATE OR REPLACE VIEW"
		if kind == "materialized_view" {
			prefix = "CREATE MATERIALIZED VIEW"
		}
		out.Definition = fmt.Sprintf("%s %s.%s AS\n%s", prefix, QuoteIdent(schema), QuoteIdent(name), def)
	case "function", "procedure":
		var def, proname string
		err = tx.QueryRow(ctx, `SELECT proname, pg_get_functiondef(oid) FROM pg_proc WHERE oid = $1::oid`, name).Scan(&proname, &def)
		if err != nil {
			return ObjectDef{}, err
		}
		out.Name = proname
		out.Definition = def
	case "sequence":
		var dt string
		var start, minV, maxV, inc, cache int64
		var cycle bool
		var last *int64
		err = tx.QueryRow(ctx, `
			SELECT data_type::text, start_value, min_value, max_value, increment_by, cycle, cache_size, last_value
			FROM pg_sequences
			WHERE schemaname = $1 AND sequencename = $2`, schema, name).
			Scan(&dt, &start, &minV, &maxV, &inc, &cycle, &cache, &last)
		if err != nil {
			return ObjectDef{}, err
		}
		cyc := "NO CYCLE"
		if cycle {
			cyc = "CYCLE"
		}
		lastStr := "not yet used"
		if last != nil {
			lastStr = fmt.Sprintf("%d", *last)
		}
		out.Definition = fmt.Sprintf("CREATE SEQUENCE %s.%s\n    AS %s\n    INCREMENT BY %d\n    MINVALUE %d\n    MAXVALUE %d\n    START WITH %d\n    CACHE %d\n    %s;\n-- Current last_value: %s\n",
			QuoteIdent(schema), QuoteIdent(name), dt, inc, minV, maxV, start, cache, cyc, lastStr)
	case "trigger":
		tbl, tg, ok := strings.Cut(name, ".")
		if !ok {
			return ObjectDef{}, fmt.Errorf("trigger name must be table.trigger")
		}
		var def string
		err = tx.QueryRow(ctx, `
			SELECT pg_get_triggerdef(t.oid, true)
			FROM pg_trigger t
			JOIN pg_class c ON c.oid = t.tgrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2 AND t.tgname = $3`, schema, tbl, tg).Scan(&def)
		if err != nil {
			return ObjectDef{}, err
		}
		out.Definition = def + ";"
	default:
		return ObjectDef{}, fmt.Errorf("unsupported object kind %q", kind)
	}
	return out, nil
}
