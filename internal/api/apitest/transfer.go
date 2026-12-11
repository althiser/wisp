package apitest

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/secrets"
)

// The fake export is a real encrypted file (cheap key derivation) holding
// every site's variables.

type fakeExport struct {
	CreatedAt time.Time                    `json:"createdAt"`
	Sites     map[string]map[string]string `json:"sites"`
}

var fakeExportParams = secrets.ExportParams{Time: 1, Memory: 8 * 1024, Threads: 1}

// ExportSummary implements api.Backend.
func (f *Fake) ExportSummary(context.Context) (api.ExportSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := api.ExportSummary{MinPassphrase: secrets.MinPassphraseLength, Includes: []string{}, Excludes: []string{
		"GitHub app sign-in (sign in again on the new PC)",
		"Cloudflare sign-in and tunnel (connect again on the new PC)",
		"Database passwords",
	}}
	for _, s := range f.sites {
		if len(s.env) > 0 {
			out.Sites++
			out.Variables += len(s.env)
		}
	}
	if f.gh != nil && f.gh.g.Method != nil && *f.gh.g.Method == "token" {
		out.Includes = append(out.Includes, "GitHub token")
	}
	return out, nil
}

// ExportSecrets implements api.Backend.
func (f *Fake) ExportSecrets(_ context.Context, pass string) (api.ExportFile, error) {
	if err := secrets.CheckPassphrase(pass); err != nil {
		return api.ExportFile{}, api.ErrInvalidInput("passphrase", "Use at least 12 characters.")
	}
	f.mu.Lock()
	ex := fakeExport{CreatedAt: time.Now().UTC(), Sites: map[string]map[string]string{}}
	for name, s := range f.sites {
		vars := map[string]string{}
		for k, v := range s.env {
			vars[k] = v.value
		}
		ex.Sites[name] = vars
	}
	f.mu.Unlock()
	b, _ := json.Marshal(ex)
	data, err := secrets.SealExport(b, pass, fakeExportParams)
	if err != nil {
		return api.ExportFile{}, err
	}
	return api.ExportFile{Name: "nextserver-secrets-" + time.Now().Format("20060102") + ".nxsecrets", Data: data}, nil
}

func fakeOpen(file []byte, pass string) (fakeExport, error) {
	var ex fakeExport
	b, err := secrets.OpenExport(file, pass)
	switch {
	case errors.Is(err, secrets.ErrWrongPassphrase):
		return ex, api.ErrInvalidInput("passphrase", "The passphrase is wrong.")
	case errors.Is(err, secrets.ErrExportVersion):
		return ex, api.ErrInvalidInput("file", "This file was made by a newer NextServer; update NextServer first.")
	case err != nil:
		return ex, api.ErrInvalidInput("file", "This file is not a NextServer secrets export, or it is damaged.")
	}
	if err := json.Unmarshal(b, &ex); err != nil {
		return ex, api.ErrInvalidInput("file", "This file is not a NextServer secrets export, or it is damaged.")
	}
	return ex, nil
}

func (f *Fake) previewLocked(ex fakeExport) api.ImportPreview {
	p := api.ImportPreview{CreatedAt: api.T(ex.CreatedAt), Sites: []api.ImportSite{}, Items: []api.ImportItem{}}
	names := make([]string, 0, len(ex.Sites))
	for n := range ex.Sites {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		is := api.ImportSite{Name: n, Add: []string{}, Overwrite: []string{}, Unchanged: []string{}, Skip: []string{}}
		s, ok := f.sites[n]
		is.Exists = ok
		keys := make([]string, 0, len(ex.Sites[n]))
		for k := range ex.Sites[n] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := ex.Sites[n][k]
			switch {
			case !ok:
				is.Skip = append(is.Skip, k)
			case s.env[k].value == v && s.env[k].updated != (time.Time{}):
				is.Unchanged = append(is.Unchanged, k)
			case s.env[k].updated != (time.Time{}):
				is.Overwrite = append(is.Overwrite, k)
			default:
				is.Add = append(is.Add, k)
			}
		}
		p.Sites = append(p.Sites, is)
	}
	return p
}

// PreviewImport implements api.Backend.
func (f *Fake) PreviewImport(_ context.Context, file []byte, pass string) (api.ImportPreview, error) {
	ex, err := fakeOpen(file, pass)
	if err != nil {
		return api.ImportPreview{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.previewLocked(ex), nil
}

// ImportSecrets implements api.Backend.
func (f *Fake) ImportSecrets(_ context.Context, file []byte, pass string) (api.ImportPreview, error) {
	ex, err := fakeOpen(file, pass)
	if err != nil {
		return api.ImportPreview{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.previewLocked(ex)
	now := time.Now()
	for _, is := range p.Sites {
		s := f.sites[is.Name]
		if s == nil || len(is.Add)+len(is.Overwrite) == 0 {
			continue
		}
		for _, k := range append(append([]string{}, is.Add...), is.Overwrite...) {
			s.env[k] = envVal{ex.Sites[is.Name][k], now}
		}
		f.setPendingLocked(s, "restart", "env")
		f.emitSiteLocked(s)
	}
	p.Applied = true
	return p, nil
}
