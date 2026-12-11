package api

import (
	"context"
	"io"
	"net/http"

	"nextserver/internal/postgres"
)

// DatabaseElsewhereBackend serves copying from an existing live Postgres
// server and restoring from a dump file (SPEC section 24).
type DatabaseElsewhereBackend interface {
	InspectRemoteDatabase(ctx context.Context, remoteURL, siteName string, targetMajor int) (postgres.RemoteInspect, error)
	CopyFromRemote(ctx context.Context, req postgres.CopyRemoteRequest) (postgres.ElsewhereResult, error)
	SaveUploadedDump(ctx context.Context, filename string, r io.Reader) (UploadedDump, error)
	InspectDumpFile(ctx context.Context, path string, targetMajor int) (postgres.FileInspect, error)
	RestoreFromFile(ctx context.Context, req postgres.RestoreFileRequest) (postgres.ElsewhereResult, error)

	SitePreviousDatabase(ctx context.Context, site string) (postgres.PreviousAddress, error)
	SwitchBackPreviousDatabase(ctx context.Context, site string) error
	ForgetPreviousDatabase(ctx context.Context, site string) error
}

// UploadedDump is POST /api/postgres/import/upload.
type UploadedDump struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	SizeBytes int64  `json:"sizeBytes"`
}

func (s *Server) databaseElsewhereRoutes() {
	s.handle("POST /api/postgres/import/inspect-remote", requireSession, s.pge(s.inspectRemoteDB))
	s.handle("POST /api/postgres/import/copy-remote", requireSession, s.pge(s.copyRemoteDB))
	s.handle("POST /api/postgres/import/upload", requireSession, s.pge(s.uploadDumpFile))
	s.handle("POST /api/postgres/import/inspect-file", requireSession, s.pge(s.inspectDumpFile))
	s.handle("POST /api/postgres/import/restore-file", requireSession, s.pge(s.restoreDumpFile))

	s.handle("GET /api/sites/{name}/database/previous", requireSession, s.pge(s.getSitePreviousDB))
	s.handle("POST /api/sites/{name}/database/previous/switch-back", requireSession, s.pge(s.switchBackSitePreviousDB))
	s.handle("DELETE /api/sites/{name}/database/previous", requireSession, s.pge(s.forgetSitePreviousDB))
}

type pgeHandler func(b DatabaseElsewhereBackend, w http.ResponseWriter, r *http.Request) error

func (s *Server) pge(h pgeHandler) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		b, ok := s.backend.(DatabaseElsewhereBackend)
		if !ok {
			return ErrNotFound("Database import isn't available on this server.")
		}
		return h(b, w, r)
	}
}

func (s *Server) inspectRemoteDB(b DatabaseElsewhereBackend, w http.ResponseWriter, r *http.Request) error {
	var body struct {
		RemoteURL   string `json:"remoteUrl"`
		SiteName    string `json:"siteName"`
		TargetMajor int    `json:"targetMajor"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	out, err := b.InspectRemoteDatabase(r.Context(), body.RemoteURL, body.SiteName, body.TargetMajor)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) copyRemoteDB(b DatabaseElsewhereBackend, w http.ResponseWriter, r *http.Request) error {
	var body postgres.CopyRemoteRequest
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	out, err := b.CopyFromRemote(r.Context(), body)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) uploadDumpFile(b DatabaseElsewhereBackend, w http.ResponseWriter, r *http.Request) error {
	// Stream multipart upload (up to 4 GB).
	mr, err := r.MultipartReader()
	if err != nil {
		return ErrInvalidInput("file", "Send the dump file as a multipart upload.")
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return ErrInvalidInput("file", "Couldn't read the uploaded file.")
		}
		if part.FormName() != "file" {
			part.Close()
			continue
		}
		out, saveErr := b.SaveUploadedDump(r.Context(), part.FileName(), part)
		part.Close()
		if saveErr != nil {
			return saveErr
		}
		writeJSON(w, http.StatusOK, out)
		return nil
	}
	return ErrInvalidInput("file", "Choose a file to upload.")
}

func (s *Server) inspectDumpFile(b DatabaseElsewhereBackend, w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Path        string `json:"path"`
		TargetMajor int    `json:"targetMajor"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	out, err := b.InspectDumpFile(r.Context(), body.Path, body.TargetMajor)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) restoreDumpFile(b DatabaseElsewhereBackend, w http.ResponseWriter, r *http.Request) error {
	var body postgres.RestoreFileRequest
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &body); e != nil {
		return e
	}
	out, err := b.RestoreFromFile(r.Context(), body)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) getSitePreviousDB(b DatabaseElsewhereBackend, w http.ResponseWriter, r *http.Request) error {
	out, err := b.SitePreviousDatabase(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) switchBackSitePreviousDB(b DatabaseElsewhereBackend, w http.ResponseWriter, r *http.Request) error {
	if err := b.SwitchBackPreviousDatabase(r.Context(), r.PathValue("name")); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]bool{"switchedBack": true})
	return nil
}

func (s *Server) forgetSitePreviousDB(b DatabaseElsewhereBackend, w http.ResponseWriter, r *http.Request) error {
	if err := b.ForgetPreviousDatabase(r.Context(), r.PathValue("name")); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
	return nil
}
