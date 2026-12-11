package api

import (
	"context"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
)

// TransferBackend is secrets export and import (docs/api.md section 13).
// The passphrase and the file's contents are never logged or stored; the
// export is never written to disk on the server.
type TransferBackend interface {
	// ExportSummary says what an export would contain.
	ExportSummary(ctx context.Context) (ExportSummary, error)
	// ExportSecrets returns the encrypted file. A short passphrase is
	// invalid_input (fields.passphrase).
	ExportSecrets(ctx context.Context, passphrase string) (ExportFile, error)
	// PreviewImport decrypts the file and says what ImportSecrets would
	// change. A wrong passphrase is invalid_input (fields.passphrase), a
	// damaged or foreign file invalid_input (fields.file).
	PreviewImport(ctx context.Context, file []byte, passphrase string) (ImportPreview, error)
	// ImportSecrets applies the file as PreviewImport describes it.
	ImportSecrets(ctx context.Context, file []byte, passphrase string) (ImportPreview, error)
}

// ExportSummary is GET /api/secrets/export.
type ExportSummary struct {
	Sites     int      `json:"sites"`
	Variables int      `json:"variables"`
	Includes  []string `json:"includes"`
	Excludes  []string `json:"excludes"`
	// MinPassphrase is the shortest passphrase accepted.
	MinPassphrase int `json:"minPassphrase"`
}

// ExportFile is an encrypted export.
type ExportFile struct {
	Name string
	Data []byte
}

// ImportPreview is the answer of a preview or an import.
type ImportPreview struct {
	CreatedAt Time         `json:"createdAt"`
	Sites     []ImportSite `json:"sites"`
	Items     []ImportItem `json:"items"`
	Applied   bool         `json:"applied"`
}

// ImportSite is one site's variables in the file.
type ImportSite struct {
	Name      string   `json:"name"`
	Exists    bool     `json:"exists"`
	Add       []string `json:"add"`
	Overwrite []string `json:"overwrite"`
	Unchanged []string `json:"unchanged"`
	// Skip lists the variables of a site that is not on this PC.
	Skip []string `json:"skip"`
}

// ImportItem is one component secret in the file.
type ImportItem struct {
	Kind   string  `json:"kind"` // github_token | cloudflare_token | network_signin
	Name   string  `json:"name"`
	Action string  `json:"action"` // add | overwrite | unchanged | skip
	Reason *string `json:"reason"`
}

// MaxImportBytes bounds an import request (the file is base64 in JSON).
const MaxImportBytes = 48 << 20

func (s *Server) transferRoutes() {
	s.handle("GET /api/secrets/export", requireSession, s.exportSummary)
	s.handle("POST /api/secrets/export", requireSession, s.exportSecrets)
	s.handle("POST /api/secrets/import/preview", requireSession, s.importSecrets(false))
	s.handle("POST /api/secrets/import", requireSession, s.importSecrets(true))
}

func (s *Server) exportSummary(w http.ResponseWriter, r *http.Request) error {
	sum, err := s.backend.ExportSummary(r.Context())
	if err != nil {
		return err
	}
	sum.Includes, sum.Excludes = nz(sum.Includes), nz(sum.Excludes)
	writeJSON(w, http.StatusOK, sum)
	return nil
}

type passphraseBody struct {
	Passphrase *string `json:"passphrase"`
	File       *string `json:"file"`
}

func (s *Server) exportSecrets(w http.ResponseWriter, r *http.Request) error {
	var b passphraseBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Passphrase == nil || *b.Passphrase == "" {
		return ErrInvalidInput("passphrase", "Type a passphrase.")
	}
	f, err := s.backend.ExportSecrets(r.Context(), *b.Passphrase)
	if err != nil {
		return err
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.Itoa(len(f.Data)))
	// The name is built from a date only, so it needs no escaping.
	h.Set("Content-Disposition", `attachment; filename="`+f.Name+`"`)
	w.WriteHeader(http.StatusOK)
	w.Write(f.Data)
	return nil
}

func (s *Server) importSecrets(apply bool) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		var b passphraseBody
		if e := decodeBody(w, r, MaxImportBytes, &b); e != nil {
			return e
		}
		var fe fieldErrors
		var file []byte
		if b.File == nil || strings.TrimSpace(*b.File) == "" {
			fe.add("file", "Choose the export file.")
		} else {
			v := *b.File
			if i := strings.Index(v, ";base64,"); i >= 0 && strings.HasPrefix(v, "data:") {
				v = v[i+len(";base64,"):]
			}
			d, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v))
			if err != nil {
				fe.add("file", "This file is not a NextServer secrets export, or it is damaged.")
			}
			file = d
		}
		if b.Passphrase == nil || *b.Passphrase == "" {
			fe.add("passphrase", "Type the passphrase.")
		}
		if e := fe.err(); e != nil {
			return e
		}
		var p ImportPreview
		var err error
		if apply {
			p, err = s.backend.ImportSecrets(r.Context(), file, *b.Passphrase)
		} else {
			p, err = s.backend.PreviewImport(r.Context(), file, *b.Passphrase)
		}
		if err != nil {
			return err
		}
		p.Sites, p.Items = nz(p.Sites), nz(p.Items)
		for i := range p.Sites {
			ps := &p.Sites[i]
			ps.Add, ps.Overwrite, ps.Unchanged, ps.Skip = nz(ps.Add), nz(ps.Overwrite), nz(ps.Unchanged), nz(ps.Skip)
		}
		writeJSON(w, http.StatusOK, p)
		return nil
	}
}
