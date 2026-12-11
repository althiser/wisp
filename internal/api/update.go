package api

import (
	"context"
	"net/http"
)

// UpdateBackend is the self-update part of [Backend].
type UpdateBackend interface {
	UpdateStatus(ctx context.Context) (UpdateStatus, error)
	CheckUpdate(ctx context.Context) (UpdateStatus, error)
	InstallUpdate(ctx context.Context) (UpdateStatus, error)
}

// EventUpdate is emitted on GET /api/events when the self-updater state changes.
const EventUpdate = "update"

// UpdateStatus is returned by GET /api/system/update and POST /api/system/update/*.
type UpdateStatus struct {
	CurrentVersion string          `json:"currentVersion"`
	Repo           *string         `json:"repo"`
	State          string          `json:"state"`
	CheckedAt      Time            `json:"checkedAt"`
	Latest         *UpdateRelease  `json:"latest"`
	Progress       *UpdateProgress `json:"progress"`
	Error          *string         `json:"error"`
	CanInstall     bool            `json:"canInstall"`
}

// UpdateRelease describes the newest GitHub release found.
type UpdateRelease struct {
	Version     string  `json:"version"`
	Tag         string  `json:"tag"`
	ReleaseURL  string  `json:"releaseUrl"`
	PublishedAt Time    `json:"publishedAt"`
	Notes       *string `json:"notes"`
	SizeBytes   int64   `json:"sizeBytes"`
	HasBinary   bool    `json:"hasBinary"`
}

// UpdateProgress reports download/install progress.
type UpdateProgress struct {
	Step          string `json:"step"`
	ReceivedBytes *int64 `json:"receivedBytes"`
	TotalBytes    *int64 `json:"totalBytes"`
}

func (s *Server) updateRoutes() {
	s.handle("GET /api/system/update", requireSession, s.getUpdateStatus)
	s.handle("POST /api/system/update/check", requireSession, s.checkUpdate)
	s.handle("POST /api/system/update/install", requireSession, s.installUpdate)
}

func (s *Server) getUpdateStatus(w http.ResponseWriter, r *http.Request) error {
	st, err := s.backend.UpdateStatus(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, st)
	return nil
}

func (s *Server) checkUpdate(w http.ResponseWriter, r *http.Request) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	st, err := s.backend.CheckUpdate(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, st)
	return nil
}

func (s *Server) installUpdate(w http.ResponseWriter, r *http.Request) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	st, err := s.backend.InstallUpdate(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, st)
	return nil
}
