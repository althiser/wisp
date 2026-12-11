package detect

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"nextserver/internal/dotenv"
)

// Real env files (SPEC section 8, "Env files in the project"): developers
// keep their values in .env, .env.local, .env.production, .env.dev and
// similar files, at the workspace top or in the app folder. Where the app
// will not read them (a Next.js app in apps/web never reads the top's
// .env), NextServer can copy their values into the site's stored settings,
// which it passes to every process itself.

// EnvFile is a real env file of a project: its file name, the folder it is
// in (relative to the source top, slash form, "" for the top) and the
// names it sets. Values are never kept here.
type EnvFile struct {
	Name   string   `json:"file"`
	Folder string   `json:"folder"`
	Keys   []string `json:"names"`
}

// IsEnvValueFile reports whether name is a real env file: ".env" or
// ".env.<something>", not an example, sample or template, and not a test,
// key or vault file.
func IsEnvValueFile(name string) bool {
	n := strings.ToLower(name)
	if n == ".env" {
		return true
	}
	if !strings.HasPrefix(n, ".env.") {
		return false
	}
	for _, part := range strings.Split(n[len(".env."):], ".") {
		switch part {
		case "example", "examples", "sample", "samples", "template", "tmpl", "tpl", "dist", "defaults", "default", "schema",
			"test", "testing", "vault", "keys", "me", "bak", "old", "orig", "swp", "":
			return false
		}
	}
	return true
}

// envFileRank orders env files for importing: production-named first, then
// local, then plain .env, then other names, then development-named; within
// one kind the .local variant first.
func envFileRank(name string) int {
	parts := strings.Split(strings.TrimPrefix(strings.ToLower(name), ".env"), ".")
	has := func(ws ...string) bool {
		for _, p := range parts {
			for _, w := range ws {
				if p == w {
					return true
				}
			}
		}
		return false
	}
	local := 1
	if has("local") {
		local = 0
	}
	switch {
	case has("production", "prod"):
		return 0 + local
	case has("development", "dev", "develop"):
		return 8 + local
	case has("local"):
		return 2
	case strings.ToLower(name) == ".env":
		return 4
	}
	return 6
}

// envFileDirs are the folders searched: the app folder, then the top.
func envFileDirs(srcDir, appRel string) []string {
	dirs := []string{}
	if appRel != "" {
		dirs = append(dirs, appRel)
	}
	return append(dirs, "")
}

// FindEnvFiles lists the real env files in the app folder (appRel, relative
// to srcDir) and in srcDir, best first for importing (see envFileRank; the
// app folder before the top at the same rank). Files over 1 MB and files
// without variables are left out.
func FindEnvFiles(srcDir, appRel string) []EnvFile {
	return findEnvFiles(OS, srcDir, appRel)
}

func findEnvFiles(fsys FS, srcDir, appRel string) []EnvFile {
	var out []EnvFile
	for _, rel := range envFileDirs(srcDir, appRel) {
		dir := filepath.Join(srcDir, filepath.FromSlash(rel))
		entries, err := fsys.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !e.Type().IsRegular() || !IsEnvValueFile(e.Name()) {
				continue
			}
			b, err := fsys.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil || len(b) > 1<<20 {
				continue
			}
			var keys []string
			for _, v := range dotenv.Parse(string(trimBOM(b))).Vars {
				keys = append(keys, v.Key)
			}
			if len(keys) == 0 {
				continue
			}
			sort.Strings(keys)
			out = append(out, EnvFile{Name: e.Name(), Folder: rel, Keys: keys})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := envFileRank(out[i].Name), envFileRank(out[j].Name)
		if ri != rj {
			return ri < rj
		}
		if (out[i].Folder == "") != (out[j].Folder == "") {
			return out[i].Folder != "" // the app folder first
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// EnvFileValue is a value read from an env file for importing.
type EnvFileValue struct {
	Value  string
	File   string // file name
	Folder string // folder relative to the source top ("" = the top)
}

// ReadEnvFiles reads the values of the real env files FindEnvFiles lists;
// a name set in several files takes the value of the best file (production
// over local over plain over development). Names NextServer sets itself
// (ProvidedEnv) and invalid names are skipped. Never log the values.
func ReadEnvFiles(srcDir, appRel string) map[string]EnvFileValue {
	out := map[string]EnvFileValue{}
	for _, f := range FindEnvFiles(srcDir, appRel) {
		b, err := os.ReadFile(filepath.Join(srcDir, filepath.FromSlash(f.Folder), f.Name))
		if err != nil {
			continue
		}
		for _, v := range dotenv.Parse(string(trimBOM(b))).Vars {
			if _, ok := out[v.Key]; ok || ProvidedEnv(v.Key) || !dotenv.ValidKey(v.Key) {
				continue
			}
			out[v.Key] = EnvFileValue{Value: v.Value, File: f.Name, Folder: f.Folder}
		}
	}
	return out
}
