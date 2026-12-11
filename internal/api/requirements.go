package api

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"nextserver/internal/requirements"
)

// What an app needs (docs/api.md 5.9): a site's requirements, checked
// against this server, and the actions that resolve them.

// RequirementsBackend is the requirements part of [Backend].
type RequirementsBackend interface {
	// SiteRequirements checks the site's requirements now.
	SiteRequirements(ctx context.Context, site string) (Requirements, error)
	// CheckRequirements checks again, recording where found programs are.
	CheckRequirements(ctx context.Context, site string) (Requirements, error)
	// SetRequirementNotNeeded acknowledges a requirement or undoes that
	// (not_found for an ID the site doesn't have).
	SetRequirementNotNeeded(ctx context.Context, site, id string, notNeeded bool) (Requirements, error)
	// UseAnotherServer stores address as the requirement's setting
	// (setting "" the requirement's own or the service's usual one).
	UseAnotherServer(ctx context.Context, site, id, address, setting string) (Requirements, error)
	// UseDockerCommand makes the Dockerfile's install or build command the
	// site's.
	UseDockerCommand(ctx context.Context, site, id string) (Requirements, error)
	// InstallRequirement starts "Install with winget" for a requirement
	// whose catalog entry has a winget ID (invalid_state otherwise).
	InstallRequirement(ctx context.Context, id string) (RequirementInstall, error)
	// RequirementInstalls lists this service's winget runs, newest first.
	RequirementInstalls(ctx context.Context) ([]RequirementInstall, error)
}

// Requirements is GET /api/sites/{name}/requirements.
type Requirements struct {
	Requirements []requirements.Line  `json:"requirements"`
	Open         int                  `json:"open"`
	Blocking     int                  `json:"blocking"`
	Installs     []RequirementInstall `json:"installs"`
}

// RequirementInstall is one winget run.
type RequirementInstall struct {
	WingetID   string  `json:"wingetId"`
	Title      string  `json:"title"`
	Command    string  `json:"command"`
	State      string  `json:"state"` // running | done | failed
	Output     string  `json:"output"`
	ExitCode   *int    `json:"exitCode"`
	Message    *string `json:"message"`
	StartedAt  Time    `json:"startedAt"`
	FinishedAt Time    `json:"finishedAt"`
}

var requirementIDRE = regexp.MustCompile(`^[a-z]+:[A-Za-z0-9@._+/\-]{1,200}$`)

// requirementIDs validates a list of requirement IDs (nil stays nil).
func requirementIDs(ids []string) ([]string, *Error) {
	if len(ids) > 200 {
		return nil, ErrInvalidInput("notNeeded", "Too many requirements.")
	}
	for _, id := range ids {
		if !requirementIDRE.MatchString(id) {
			return nil, ErrInvalidInput("notNeeded", "That isn't a requirement.")
		}
	}
	return ids, nil
}

func (s *Server) requirementsRoutes() {
	s.handle("GET /api/sites/{name}/requirements", requireSession, s.site(s.getRequirements))
	s.handle("POST /api/sites/{name}/requirements/check", requireSession, s.site(s.checkRequirements))
	s.handle("POST /api/sites/{name}/requirements/not-needed", requireSession, s.site(s.requirementNotNeeded))
	s.handle("POST /api/sites/{name}/requirements/use-server", requireSession, s.site(s.requirementUseServer))
	s.handle("POST /api/sites/{name}/requirements/use-command", requireSession, s.site(s.requirementUseCommand))
	s.handle("POST /api/requirements/install", requireSession, s.installRequirement)
	s.handle("GET /api/requirements/installs", requireSession, s.listRequirementInstalls)
}

func (s *Server) writeRequirements(w http.ResponseWriter, v Requirements, err error) error {
	if err != nil {
		return err
	}
	if v.Requirements == nil {
		v.Requirements = []requirements.Line{}
	}
	if v.Installs == nil {
		v.Installs = []RequirementInstall{}
	}
	for i := range v.Requirements {
		if v.Requirements[i].Evidence == nil {
			v.Requirements[i].Evidence = []requirements.Evidence{}
		}
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (s *Server) getRequirements(w http.ResponseWriter, r *http.Request, name string) error {
	v, err := s.backend.SiteRequirements(r.Context(), name)
	return s.writeRequirements(w, v, err)
}

func (s *Server) checkRequirements(w http.ResponseWriter, r *http.Request, name string) error {
	v, err := s.backend.CheckRequirements(r.Context(), name)
	return s.writeRequirements(w, v, err)
}

type requirementBody struct {
	ID        *string `json:"id"`
	NotNeeded *bool   `json:"notNeeded"`
	Address   *string `json:"address"`
	Setting   *string `json:"setting"`
}

func (b requirementBody) id() (string, *Error) {
	if b.ID == nil || !requirementIDRE.MatchString(*b.ID) {
		return "", ErrInvalidInput("id", "Choose a requirement.")
	}
	return *b.ID, nil
}

func (s *Server) requirementNotNeeded(w http.ResponseWriter, r *http.Request, name string) error {
	var b requirementBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	id, e := b.id()
	if e != nil {
		return e
	}
	if b.NotNeeded == nil {
		return ErrInvalidInput("notNeeded", "Say whether it is needed.")
	}
	v, err := s.backend.SetRequirementNotNeeded(r.Context(), name, id, *b.NotNeeded)
	return s.writeRequirements(w, v, err)
}

var settingNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func (s *Server) requirementUseServer(w http.ResponseWriter, r *http.Request, name string) error {
	var b requirementBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	id, e := b.id()
	if e != nil {
		return e
	}
	if b.Address == nil || strings.TrimSpace(*b.Address) == "" || len(*b.Address) > 2048 || strings.ContainsAny(*b.Address, "\r\n\x00") {
		return ErrInvalidInput("address", "Paste the server's address.")
	}
	setting := ""
	if b.Setting != nil && *b.Setting != "" {
		if !settingNameRE.MatchString(*b.Setting) {
			return ErrInvalidInput("setting", "Use letters, digits and _ for the setting's name.")
		}
		setting = *b.Setting
	}
	v, err := s.backend.UseAnotherServer(r.Context(), name, id, strings.TrimSpace(*b.Address), setting)
	return s.writeRequirements(w, v, err)
}

func (s *Server) requirementUseCommand(w http.ResponseWriter, r *http.Request, name string) error {
	var b requirementBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	id, e := b.id()
	if e != nil {
		return e
	}
	v, err := s.backend.UseDockerCommand(r.Context(), name, id)
	return s.writeRequirements(w, v, err)
}

func (s *Server) installRequirement(w http.ResponseWriter, r *http.Request) error {
	var b requirementBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	id, e := b.id()
	if e != nil {
		return e
	}
	x, err := s.backend.InstallRequirement(r.Context(), id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, x)
	return nil
}

type installsResponse struct {
	Installs []RequirementInstall `json:"installs"`
}

func (s *Server) listRequirementInstalls(w http.ResponseWriter, r *http.Request) error {
	list, err := s.backend.RequirementInstalls(r.Context())
	if err != nil {
		return err
	}
	if list == nil {
		list = []RequirementInstall{}
	}
	writeJSON(w, http.StatusOK, installsResponse{Installs: list})
	return nil
}
