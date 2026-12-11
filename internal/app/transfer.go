//go:build windows

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/engine"
	"nextserver/internal/github"
	"nextserver/internal/https"
	"nextserver/internal/secrets"
	"nextserver/internal/tunnel"
)

// Secrets export and import (SPEC section 8, docs/api.md section 13).
//
// Included, because each is valid on another PC:
//   - every site's environment variables, by site name;
//   - a GitHub fine-grained personal access token;
//   - a Cloudflare API token;
//   - network sign-ins for backup shares (server, username, password);
//   - uploaded HTTPS certificates with their keys (SPEC section 17), by
//     site and domain. Certificates in the Windows certificate store and
//     automatic ones are not included: the store belongs to the PC, and
//     the new PC gets its own automatic certificates.
//
// Left out, because each is tied to this PC or would break it:
//   - a GitHub app sign-in: its tokens change at every renewal, so a copy
//     stops working on one PC or the other (signing in again takes a
//     minute);
//   - Cloudflare browser sign-in certificates and the tunnel's run
//     credentials: they belong to this PC's tunnel and its DNS records; the
//     new PC creates its own tunnel;
//   - the managed database's connection variable while it still holds the
//     value NextServer set, the database passwords and the PostgreSQL
//     superuser password: they belong to this PC's database server (the
//     variable is set again when the database is created on the new PC);
//   - the admin password (set on first run), the secrets key itself (it
//     never leaves this PC) and the per-site Server Actions keys (made anew;
//     open browser tabs reload once).

const exportFormat = "nextserver-secrets"

type exportPayload struct {
	Format          string         `json:"format"`
	Version         int            `json:"version"`
	CreatedAt       time.Time      `json:"createdAt"`
	Sites           []exportSite   `json:"sites"`
	GitHubToken     string         `json:"githubToken,omitempty"`
	CloudflareToken string         `json:"cloudflareToken,omitempty"`
	NetworkSignins  []exportSignin `json:"networkSignins,omitempty"`
	Certificates    []exportCert   `json:"certificates,omitempty"`
	Excluded        []string       `json:"excluded,omitempty"`
}

type exportSite struct {
	Name string            `json:"name"`
	Env  map[string]string `json:"env"`
}

// exportCert is an uploaded HTTPS certificate: a PEM bundle holding the
// certificates and the private key.
type exportCert struct {
	Site     string `json:"site"`
	Hostname string `json:"hostname"`
	Bundle   string `json:"bundle"`
}

type exportSignin struct {
	Server   string `json:"server"`
	Username string `json:"username"`
	Password string `json:"password"`
}

var excludedAlways = []string{
	"GitHub app sign-in (sign in again on the new PC)",
	"Cloudflare sign-in and tunnel (connect again on the new PC)",
	"Database passwords (the new PC's databases get their own)",
	"Admin password",
}

// collectExport gathers what an export holds. The result holds secrets:
// never log it.
func (b *backend) collectExport(ctx context.Context) (exportPayload, error) {
	p := exportPayload{Format: exportFormat, Version: 1, CreatedAt: time.Now().UTC(), Sites: []exportSite{}}
	sites, err := b.e.ListSites(ctx)
	if err != nil {
		return p, err
	}
	dbVar := false
	for _, s := range sites {
		vars, err := b.e.Variables(ctx, s.Name)
		if err != nil {
			return p, err
		}
		if db, err := b.a.pg.SiteDatabase(ctx, s.Name); err == nil && db != nil {
			if url, err := b.a.pg.ConnectionString(ctx, s.Name); err == nil {
				if v, ok := vars[db.EnvKey]; ok && v == url {
					delete(vars, db.EnvKey)
					dbVar = true
				}
			}
		}
		if len(vars) > 0 {
			p.Sites = append(p.Sites, exportSite{Name: s.Name, Env: vars})
		}
	}
	if t, ok := b.a.gh.ExportToken(); ok {
		p.GitHubToken = t
	}
	if t, ok, err := b.a.tun.ExportToken(ctx); err != nil {
		return p, err
	} else if ok {
		p.CloudflareToken = t
	}
	sis, err := b.a.bk.ExportSignins(ctx)
	if err != nil {
		return p, err
	}
	for _, si := range sis {
		p.NetworkSignins = append(p.NetworkSignins, exportSignin{Server: si.Server, Username: si.Username, Password: si.Password})
	}
	files, err := b.a.hm.ExportFiles(ctx)
	if err != nil {
		return p, err
	}
	for _, f := range files {
		p.Certificates = append(p.Certificates, exportCert{Site: f.Site, Hostname: f.Hostname, Bundle: string(f.Bundle)})
		clear(f.Bundle)
	}
	p.Excluded = append([]string{}, excludedAlways...)
	if dbVar {
		p.Excluded = append(p.Excluded, "Database connection variables NextServer set (set again when the database is created)")
	}
	return p, nil
}

func (b *backend) ExportSummary(ctx context.Context) (api.ExportSummary, error) {
	p, err := b.collectExport(ctx)
	if err != nil {
		return api.ExportSummary{}, errOut(err)
	}
	out := api.ExportSummary{Sites: len(p.Sites), MinPassphrase: secrets.MinPassphraseLength, Includes: []string{}, Excludes: p.Excluded}
	for _, s := range p.Sites {
		out.Variables += len(s.Env)
	}
	if p.GitHubToken != "" {
		out.Includes = append(out.Includes, "GitHub token")
	}
	if p.CloudflareToken != "" {
		out.Includes = append(out.Includes, "Cloudflare API token")
	}
	for _, s := range p.NetworkSignins {
		out.Includes = append(out.Includes, `Network sign-in for \\`+s.Server)
	}
	for _, c := range p.Certificates {
		out.Includes = append(out.Includes, "HTTPS certificate for "+c.Hostname)
	}
	return out, nil
}

func (b *backend) ExportSecrets(ctx context.Context, pass string) (api.ExportFile, error) {
	if err := secrets.CheckPassphrase(pass); err != nil {
		return api.ExportFile{}, api.ErrInvalidInput("passphrase", fmt.Sprintf("Use at least %d characters.", secrets.MinPassphraseLength))
	}
	p, err := b.collectExport(ctx)
	if err != nil {
		return api.ExportFile{}, errOut(err)
	}
	plain, err := json.Marshal(p)
	if err != nil {
		return api.ExportFile{}, errOut(err)
	}
	data, err := secrets.SealExport(plain, pass, secrets.ExportParams{})
	clear(plain)
	if err != nil {
		return api.ExportFile{}, errOut(err)
	}
	b.a.log.Info("secrets exported", "sites", len(p.Sites))
	return api.ExportFile{Name: "nextserver-secrets-" + time.Now().Format("20060102") + ".nxsecrets", Data: data}, nil
}

// openImport decrypts and checks a file.
func openImport(file []byte, pass string) (exportPayload, error) {
	var p exportPayload
	plain, err := secrets.OpenExport(file, pass)
	switch {
	case errors.Is(err, secrets.ErrWrongPassphrase):
		return p, api.ErrInvalidInput("passphrase", "The passphrase is wrong.")
	case errors.Is(err, secrets.ErrExportVersion):
		return p, api.ErrInvalidInput("file", "This file was made by a newer NextServer; update NextServer first.")
	case err != nil:
		return p, api.ErrInvalidInput("file", "This file is not a NextServer secrets export, or it is damaged.")
	}
	defer clear(plain)
	if err := json.Unmarshal(plain, &p); err != nil || p.Format != exportFormat {
		return p, api.ErrInvalidInput("file", "This file is not a NextServer secrets export, or it is damaged.")
	}
	if p.Version != 1 {
		return p, api.ErrInvalidInput("file", "This file was made by a newer NextServer; update NextServer first.")
	}
	return p, nil
}

func reason(s string) *string { return &s }

// diffVars sorts the file's variable names by what importing them does to
// the current ones.
func diffVars(cur, file map[string]string) (add, overwrite, unchanged []string) {
	add, overwrite, unchanged = []string{}, []string{}, []string{}
	keys := make([]string, 0, len(file))
	for k := range file {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v, ok := cur[k]
		switch {
		case !ok:
			add = append(add, k)
		case v == file[k]:
			unchanged = append(unchanged, k)
		default:
			overwrite = append(overwrite, k)
		}
	}
	return add, overwrite, unchanged
}

// planImport compares the file with this PC.
func (b *backend) planImport(ctx context.Context, p exportPayload) (api.ImportPreview, error) {
	out := api.ImportPreview{CreatedAt: api.T(p.CreatedAt), Sites: []api.ImportSite{}, Items: []api.ImportItem{}}
	sort.Slice(p.Sites, func(i, j int) bool { return p.Sites[i].Name < p.Sites[j].Name })
	for _, s := range p.Sites {
		is := api.ImportSite{Name: s.Name, Add: []string{}, Overwrite: []string{}, Unchanged: []string{}, Skip: []string{}}
		keys := make([]string, 0, len(s.Env))
		for k := range s.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		cur, err := b.e.Variables(ctx, s.Name)
		var ee *engine.Error
		switch {
		case errors.As(err, &ee) && ee.Code == engine.CodeNotFound:
			is.Skip = keys
		case err != nil:
			return out, err
		default:
			is.Exists = true
			is.Add, is.Overwrite, is.Unchanged = diffVars(cur, s.Env)
		}
		out.Sites = append(out.Sites, is)
	}
	if p.GitHubToken != "" {
		it := api.ImportItem{Kind: "github_token", Name: "GitHub token", Action: "add"}
		if st := b.a.gh.Status().State; st == github.StateConnected || st == github.StateSigningIn {
			it.Action, it.Reason = "skip", reason("GitHub is already connected on this PC.")
		}
		out.Items = append(out.Items, it)
	}
	if p.CloudflareToken != "" {
		it := api.ImportItem{Kind: "cloudflare_token", Name: "Cloudflare API token", Action: "add"}
		if st := b.a.tun.Status().State; st != tunnel.StateOff && st != tunnel.StateFailed {
			it.Action, it.Reason = "skip", reason("Cloudflare is already connected on this PC.")
		}
		out.Items = append(out.Items, it)
	}
	if len(p.NetworkSignins) > 0 {
		cur, err := b.a.bk.ExportSignins(ctx)
		if err != nil {
			return out, err
		}
		have := map[string][2]string{}
		for _, c := range cur {
			have[c.Server] = [2]string{c.Username, c.Password}
		}
		for _, s := range p.NetworkSignins {
			it := api.ImportItem{Kind: "network_signin", Name: `\\` + s.Server, Action: "add"}
			if h, ok := have[s.Server]; ok {
				it.Action = "overwrite"
				if h[0] == s.Username && h[1] == s.Password {
					it.Action = "unchanged"
				}
			}
			out.Items = append(out.Items, it)
		}
	}
	for _, c := range p.Certificates {
		it := api.ImportItem{Kind: "https_certificate", Name: c.Hostname, Action: "add"}
		action, why := b.a.hm.FileState(ctx, https.FileCert{Site: c.Site, Hostname: c.Hostname, Bundle: []byte(c.Bundle)})
		it.Action = action
		if why != "" {
			it.Reason = reason(why)
		}
		out.Items = append(out.Items, it)
	}
	return out, nil
}

func (b *backend) PreviewImport(ctx context.Context, file []byte, pass string) (api.ImportPreview, error) {
	p, err := openImport(file, pass)
	if err != nil {
		return api.ImportPreview{}, err
	}
	out, err := b.planImport(ctx, p)
	if err != nil {
		return api.ImportPreview{}, errOut(err)
	}
	return out, nil
}

// ImportSecrets applies the plan. A component that can't be applied (for
// example a token GitHub no longer accepts) is reported with action
// "failed" and a reason; the rest still applies.
func (b *backend) ImportSecrets(ctx context.Context, file []byte, pass string) (api.ImportPreview, error) {
	p, err := openImport(file, pass)
	if err != nil {
		return api.ImportPreview{}, err
	}
	plan, err := b.planImport(ctx, p)
	if err != nil {
		return api.ImportPreview{}, errOut(err)
	}
	env := map[string]map[string]string{}
	for _, s := range p.Sites {
		env[s.Name] = s.Env
	}
	for _, is := range plan.Sites {
		if !is.Exists || len(is.Add)+len(is.Overwrite) == 0 {
			continue
		}
		set := map[string]string{}
		for _, k := range append(append([]string{}, is.Add...), is.Overwrite...) {
			set[k] = env[is.Name][k]
		}
		if _, _, err := b.e.PatchEnv(ctx, is.Name, engine.EnvPatch{Set: set}); err != nil {
			return api.ImportPreview{}, errOut(err)
		}
	}
	certs := map[string]exportCert{}
	for _, c := range p.Certificates {
		certs[c.Hostname] = c
	}
	signins := map[string]exportSignin{}
	for _, s := range p.NetworkSignins {
		signins[`\\`+s.Server] = s
	}
	for i := range plan.Items {
		it := &plan.Items[i]
		if it.Action == "skip" || it.Action == "unchanged" {
			continue
		}
		var err error
		switch it.Kind {
		case "github_token":
			_, err = b.a.gh.ConnectToken(ctx, p.GitHubToken)
		case "cloudflare_token":
			_, err = b.a.tun.ConnectToken(ctx, p.CloudflareToken)
		case "network_signin":
			s := signins[it.Name]
			_, err = b.a.bk.SaveSignin(ctx, s.Server, s.Username, s.Password)
		case "https_certificate":
			c := certs[it.Name]
			err = b.a.hm.ImportFile(ctx, https.FileCert{Site: c.Site, Hostname: c.Hostname, Bundle: []byte(c.Bundle)})
		}
		if err != nil {
			msg := "It could not be applied."
			var ge *github.Error
			var te *tunnel.Error
			var he *https.Error
			switch {
			case errors.As(err, &he):
				msg = he.Message
			case errors.As(err, &ge):
				msg = ge.Message
			case errors.As(err, &te):
				msg = te.Message
			}
			it.Action, it.Reason = "failed", reason(msg)
			b.a.log.Warn("import a secret", "kind", it.Kind)
		}
	}
	plan.Applied = true
	b.a.log.Info("secrets imported", "sites", len(plan.Sites))
	return plan, nil
}
