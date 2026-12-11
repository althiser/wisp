//go:build windows

package postgres

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"nextserver/internal/tools"
)

// ManagedMajor is the managed PostgreSQL's major version (18).
func ManagedMajor() int {
	return tools.PostgresMajor
}

// availableExtensions lists the extensions the server's installed build
// ships: the names of its extension\*.control files (share\extension in
// the Windows layout, share\postgresql\extension in the Unix one). nil
// when the build is not installed, so a caller cannot check (Import from
// Docker then skips the comparison).
func (m *server) availableExtensions() []string {
	pg, ok := m.installed()
	if !ok {
		return nil
	}
	return extensionsIn(pg)
}

func extensionsIn(pg tools.Postgres) []string {
	seen := map[string]bool{}
	var out []string
	for _, dir := range []string{filepath.Join(pg.Dir, "share", "extension"), filepath.Join(pg.Dir, "share", "postgresql", "extension")} {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			n := e.Name()
			if e.IsDir() || !strings.EqualFold(filepath.Ext(n), ".control") {
				continue
			}
			n = strings.ToLower(strings.TrimSuffix(n, filepath.Ext(n)))
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	if out == nil {
		return nil
	}
	sort.Strings(out)
	return out
}
