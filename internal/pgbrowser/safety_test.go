package pgbrowser

import (
	"strings"
	"testing"
	"time"
)

func TestSplitStatements(t *testing.T) {
	sql := `
-- Leading comment with ; semicolon
SELECT 1;
SELECT 'hello; world', 'it''s fine';
CREATE FUNCTION foo() RETURNS void AS $$
BEGIN
  PERFORM 1;
  PERFORM 2;
END;
$$ LANGUAGE plpgsql;
/* nested /* comment; */ still comment */
SELECT $tag$semi;colon$tag$;
-- trailing comment only
`
	stmts := SplitStatements(sql)
	if len(stmts) != 4 {
		t.Fatalf("got %d statements, want 4: %#v", len(stmts), stmts)
	}
	if !strings.Contains(stmts[0], "SELECT 1") {
		t.Errorf("stmt 0: %q", stmts[0])
	}
	if !strings.Contains(stmts[1], "'hello; world'") {
		t.Errorf("stmt 1: %q", stmts[1])
	}
	if !strings.Contains(stmts[2], "PERFORM 2;") {
		t.Errorf("stmt 2: %q", stmts[2])
	}
	if !strings.Contains(stmts[3], "$tag$semi;colon$tag$") {
		t.Errorf("stmt 3: %q", stmts[3])
	}
}

func TestDestructiveCheck(t *testing.T) {
	cases := []struct {
		sql  string
		want []DestructiveOp
	}{
		{
			sql:  "SELECT * FROM users WHERE name = 'DROP TABLE users';",
			want: nil,
		},
		{
			sql:  "-- DROP TABLE users\nSELECT 1;",
			want: nil,
		},
		{
			sql:  "DROP TABLE IF EXISTS public.users, orders CASCADE;",
			want: []DestructiveOp{{Kind: "DROP TABLE", Target: "public.users, orders"}},
		},
		{
			sql:  "DROP SCHEMA analytics RESTRICT; DROP DATABASE old_db;",
			want: []DestructiveOp{
				{Kind: "DROP SCHEMA", Target: "analytics"},
				{Kind: "DROP DATABASE", Target: "old_db"},
			},
		},
		{
			sql:  "TRUNCATE TABLE ONLY logs RESTART IDENTITY CASCADE;",
			want: []DestructiveOp{{Kind: "TRUNCATE", Target: "logs"}},
		},
		{
			sql:  `TRUNCATE "MySchema"."Events";`,
			want: []DestructiveOp{{Kind: "TRUNCATE", Target: `"MySchema"."Events"`}},
		},
	}
	for _, tc := range cases {
		got := DestructiveCheck(tc.sql)
		if len(got) != len(tc.want) {
			t.Errorf("sql %q: got %+v, want %+v", tc.sql, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("sql %q [%d]: got %+v, want %+v", tc.sql, i, got[i], tc.want[i])
			}
		}
	}
}

func TestBuildRowEditSQL(t *testing.T) {
	details := TableDetails{
		Schema:     "public",
		Name:       "users",
		PrimaryKey: []string{"id"},
		Columns: []ColumnInfo{
			{Name: "id", Type: "integer", IsPrimaryKey: true},
			{Name: "name", Type: "text"},
			{Name: "active", Type: "boolean"},
		},
	}
	// Update
	prev, execSQL, args, err := buildRowEditSQL(details, RowEditRequest{
		Op:     "update",
		Key:    map[string]any{"id": 42},
		Values: map[string]any{"name": "O'Reilly", "active": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantPrev := `UPDATE "public"."users" SET "active" = TRUE, "name" = 'O''Reilly' WHERE "id" = '42';`
	if prev != wantPrev {
		t.Errorf("update preview:\n got: %s\nwant: %s", prev, wantPrev)
	}
	if !strings.Contains(execSQL, "$1") || len(args) != 3 {
		t.Errorf("update exec: %s args=%v", execSQL, args)
	}

	// Insert
	prev, _, _, err = buildRowEditSQL(details, RowEditRequest{
		Op:     "insert",
		Values: map[string]any{"name": "Alice", "active": nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantIns := `INSERT INTO "public"."users" ("active", "name") VALUES (NULL, 'Alice');`
	if prev != wantIns {
		t.Errorf("insert preview:\n got: %s\nwant: %s", prev, wantIns)
	}

	// Delete multiple
	prev, _, args, err = buildRowEditSQL(details, RowEditRequest{
		Op:   "delete",
		Keys: []map[string]any{{"id": 1}, {"id": 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prev, `DELETE FROM "public"."users" WHERE ("id" = '1') OR ("id" = '2');`) || len(args) != 2 {
		t.Errorf("delete preview: %s args=%v", prev, args)
	}

	// No primary key rejected
	noPK := details
	noPK.PrimaryKey = nil
	if _, _, _, err := buildRowEditSQL(noPK, RowEditRequest{Op: "update", Values: map[string]any{"name": "x"}}); err == nil {
		t.Fatal("expected error when table has no primary key")
	}

	// Unknown column rejected
	if _, _, _, err := buildRowEditSQL(details, RowEditRequest{Op: "update", Key: map[string]any{"id": 1}, Values: map[string]any{"evil; DROP TABLE x": "y"}}); err == nil {
		t.Fatal("expected error on unknown column")
	}
}

func TestManagerCloseIdle(t *testing.T) {
	m := New(nil, 20*time.Millisecond)
	m.Close()
	// Idempotent close
	m.Close()
}
