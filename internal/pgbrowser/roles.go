package pgbrowser

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// RoleInfo describes one PostgreSQL login role (SPEC section 23: Users).
type RoleInfo struct {
	Name      string   `json:"name"`
	Superuser bool     `json:"superuser"`
	CreateDB  bool     `json:"createDb"`
	CreateRol bool     `json:"createRole"`
	Owns      []string `json:"owns"`     // databases and tables owned by this role
	MemberOf  []string `json:"memberOf"` // roles this role is a member of
}

// CreateRoleRequest creates a new login role with access to this database.
type CreateRoleRequest struct {
	Name     string `json:"name"`
	Password string `json:"password"` // optional; generated if empty
	ReadOnly bool   `json:"readOnly"` // true = SELECT only, false = read/write
}

// RolePasswordResult returns a newly set password (shown once).
type RolePasswordResult struct {
	Role     string `json:"role"`
	Password string `json:"password"`
}

var roleNameRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// ListRoles returns all login roles on the server, what they own, and what
// roles they belong to.
func (m *Manager) ListRoles(ctx context.Context, major int, database string, asAdmin bool) ([]RoleInfo, error) {
	p, err := m.pool(ctx, major, database, asAdmin)
	if err != nil {
		return nil, err
	}
	tx, err := p.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT r.rolname, r.rolsuper, r.rolcreatedb, r.rolcreaterole,
		       COALESCE(array_agg(DISTINCT g.rolname) FILTER (WHERE g.rolname IS NOT NULL), '{}')
		FROM pg_roles r
		LEFT JOIN pg_auth_members m ON m.member = r.oid
		LEFT JOIN pg_roles g ON g.oid = m.roleid
		WHERE r.rolcanlogin
		GROUP BY r.oid, r.rolname, r.rolsuper, r.rolcreatedb, r.rolcreaterole
		ORDER BY r.rolname`)
	if err != nil {
		return nil, err
	}
	var out []RoleInfo
	idx := map[string]int{}
	for rows.Next() {
		var r RoleInfo
		if err := rows.Scan(&r.Name, &r.Superuser, &r.CreateDB, &r.CreateRol, &r.MemberOf); err != nil {
			rows.Close()
			return nil, err
		}
		r.Owns = []string{}
		if r.MemberOf == nil {
			r.MemberOf = []string{}
		}
		idx[r.Name] = len(out)
		out = append(out, r)
	}
	rows.Close()

	// Databases owned
	rows, err = tx.Query(ctx, `
		SELECT pg_get_userbyid(datdba), datname
		FROM pg_database
		WHERE NOT datistemplate
		ORDER BY datname`)
	if err == nil {
		for rows.Next() {
			var owner, db string
			if rows.Scan(&owner, &db) == nil {
				if i, ok := idx[owner]; ok {
					out[i].Owns = append(out[i].Owns, "database "+db)
				}
			}
		}
		rows.Close()
	}

	// Tables owned in this database
	rows, err = tx.Query(ctx, `
		SELECT tableowner, schemaname || '.' || tablename
		FROM pg_tables
		WHERE schemaname NOT IN ('pg_catalog', 'information_schema')
		ORDER BY schemaname, tablename`)
	if err == nil {
		for rows.Next() {
			var owner, tbl string
			if rows.Scan(&owner, &tbl) == nil {
				if i, ok := idx[owner]; ok {
					out[i].Owns = append(out[i].Owns, tbl)
				}
			}
		}
		rows.Close()
	}

	if out == nil {
		out = []RoleInfo{}
	}
	return out, nil
}

// CreateRole creates a login role and grants it access to database.
// Runs as administrator (creating roles requires CREATEROLE/superuser).
func (m *Manager) CreateRole(ctx context.Context, major int, database string, req CreateRoleRequest) (RolePasswordResult, error) {
	name := strings.TrimSpace(strings.ToLower(req.Name))
	if !roleNameRE.MatchString(name) {
		return RolePasswordResult{}, errors.New("use lowercase letters, digits and underscores, starting with a letter")
	}
	pw := req.Password
	if pw == "" {
		pw = generatePassword(24)
	}
	p, err := m.pool(ctx, major, database, true)
	if err != nil {
		return RolePasswordResult{}, err
	}
	tx, err := p.Begin(ctx)
	if err != nil {
		return RolePasswordResult{}, err
	}
	defer tx.Rollback(ctx)

	qRole := QuoteIdent(name)
	qDB := QuoteIdent(database)
	if _, err := tx.Exec(ctx, fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD %s", qRole, QuoteLiteral(pw))); err != nil {
		return RolePasswordResult{}, err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s", qDB, qRole)); err != nil {
		return RolePasswordResult{}, err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("GRANT USAGE ON SCHEMA public TO %s", qRole)); err != nil {
		return RolePasswordResult{}, err
	}
	if req.ReadOnly {
		if _, err := tx.Exec(ctx, fmt.Sprintf("GRANT SELECT ON ALL TABLES IN SCHEMA public TO %s", qRole)); err != nil {
			return RolePasswordResult{}, err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf("ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO %s", qRole)); err != nil {
			return RolePasswordResult{}, err
		}
	} else {
		if _, err := tx.Exec(ctx, fmt.Sprintf("GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO %s", qRole)); err != nil {
			return RolePasswordResult{}, err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf("GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO %s", qRole)); err != nil {
			return RolePasswordResult{}, err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf("ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %s", qRole)); err != nil {
			return RolePasswordResult{}, err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf("ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO %s", qRole)); err != nil {
			return RolePasswordResult{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return RolePasswordResult{}, err
	}
	return RolePasswordResult{Role: name, Password: pw}, nil
}

// ResetRolePassword sets a new password for role (generated if empty) and
// returns it once. Runs as administrator.
func (m *Manager) ResetRolePassword(ctx context.Context, major int, database, role, password string) (RolePasswordResult, error) {
	role = strings.TrimSpace(role)
	if role == "" {
		return RolePasswordResult{}, errors.New("choose a role")
	}
	if role == "postgres" {
		return RolePasswordResult{}, errors.New("NextServer manages the postgres superuser password itself")
	}
	pw := password
	if pw == "" {
		pw = generatePassword(24)
	}
	p, err := m.pool(ctx, major, database, true)
	if err != nil {
		return RolePasswordResult{}, err
	}
	if _, err := p.Exec(ctx, fmt.Sprintf("ALTER ROLE %s WITH PASSWORD %s", QuoteIdent(role), QuoteLiteral(pw))); err != nil {
		return RolePasswordResult{}, err
	}
	return RolePasswordResult{Role: role, Password: pw}, nil
}

const pwAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func generatePassword(n int) string {
	b := make([]byte, n)
	max := big.NewInt(int64(len(pwAlphabet)))
	for i := range b {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			b[i] = pwAlphabet[i%len(pwAlphabet)]
			continue
		}
		b[i] = pwAlphabet[v.Int64()]
	}
	return string(b)
}
