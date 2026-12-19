//go:build windows

package postgres

import (
	"context"
	"errors"
	"testing"

	"wisp/internal/store"
)

func TestDatabaseCreationPreservesConflictingResources(t *testing.T) {
	ctx := context.Background()
	for _, move := range []bool{false, true} {
		op := "create"
		if move {
			op = "move"
		}
		t.Run(op, func(t *testing.T) {
			fh := newFleet(t)
			fh.twoServers()
			for _, tc := range []struct {
				name           string
				role, database bool
			}{
				{name: "role-conflict", role: true},
				{name: "database-conflict", database: true},
				{name: "both-conflict", role: true, database: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					fh.site(tc.name)
					name, err := DatabaseName(tc.name)
					if err != nil {
						t.Fatal(err)
					}
					if move {
						if _, err := fh.m.CreateDatabase(ctx, tc.name, ""); err != nil {
							t.Fatal(err)
						}
					}
					before, _, _ := fh.env.GetVar(ctx, tc.name, DefaultEnvKey)
					fh.c17.mu.Lock()
					if tc.role {
						fh.c17.roles[name] = true
					}
					if tc.database {
						fh.c17.dbs[name] = true
					}
					fh.c17.mu.Unlock()

					if move {
						_, err = fh.m.MoveDatabase(ctx, name, 17, false)
					} else {
						_, err = fh.m.CreateDatabaseOn(ctx, tc.name, "", false, 17)
					}
					var pe *Error
					if !errors.As(err, &pe) || pe.Kind != KindInvalidState {
						t.Fatalf("expected name conflict, got %v", err)
					}
					fh.c17.mu.Lock()
					role, database := fh.c17.roles[name], fh.c17.dbs[name]
					fh.c17.mu.Unlock()
					if role != tc.role || database != tc.database {
						t.Fatalf("target resources changed: role=%v database=%v", role, database)
					}
					if after, _, _ := fh.env.GetVar(ctx, tc.name, DefaultEnvKey); after != before {
						t.Fatal("site variable changed after name conflict")
					}
					rec, err := fh.st.GetDatabase(ctx, name)
					if move {
						if err != nil || rec.Server != 18 || len(fh.r.callsOf("pg_restore")) != 0 {
							t.Fatalf("move advanced past target creation: server=%d, err=%v", rec.Server, err)
						}
					} else if !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("failed create left a database record: %v", err)
					}
				})
			}
		})
	}
}
