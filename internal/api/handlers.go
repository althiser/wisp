package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"wisp/internal/auth"
	"wisp/internal/dotenv"
)

// cookieMaxAge keeps the cookies across browser restarts; the server
// enforces the real idle and absolute expiry.
const cookieMaxAge = 30 * 24 * 60 * 60

// inspectTimeout is the contract's answer-within bound for /api/inspect.
const inspectTimeout = 15 * time.Second

func (s *Server) routes() {
	s.handle("GET /api/session", public, s.getSession)
	s.handle("POST /api/setup", public, s.setup)
	s.handle("POST /api/login", public, s.login)
	s.handle("POST /api/logout", requireSession, s.logout)
	s.handle("POST /api/password", requireSession, s.changePassword)
	if s.opts.Health != nil {
		s.mux.Handle("GET /api/health", s.opts.Health)
	}

	s.handle("GET /api/system", requireSession, s.getSystem)
	s.handle("GET /api/settings", requireSession, s.getSettings)
	s.handle("PATCH /api/settings", requireSession, s.patchSettings)

	s.handle("POST /api/inspect", requireSession, s.inspect)
	s.handle("POST /api/env/parse", requireSession, s.parseEnv)

	s.handle("GET /api/sites", requireSession, s.listSites)
	s.handle("POST /api/sites", requireSession, s.createSite)
	s.handle("GET /api/sites/{name}", requireSession, s.site(s.getSite))
	s.handle("PATCH /api/sites/{name}", requireSession, s.site(s.updateSite))
	s.handle("DELETE /api/sites/{name}", requireSession, s.site(s.deleteSite))
	s.handle("PUT /api/sites/{name}/label", requireSession, s.site(s.setSiteLabel))
	s.handle("PUT /api/sites/{name}/redirects", requireSession, s.site(s.setSiteRedirects))
	s.handle("POST /api/site-groups/rename", requireSession, s.renameGroup)

	s.handle("POST /api/sites/{name}/start", requireSession, s.site(s.action(ActionStart)))
	s.handle("POST /api/sites/{name}/stop", requireSession, s.site(s.action(ActionStop)))
	s.handle("POST /api/sites/{name}/restart", requireSession, s.site(s.action(ActionRestart)))
	s.handle("POST /api/sites/{name}/clear-build-cache", requireSession, s.site(s.action(ActionClearBuildCache)))
	s.handle("GET /api/sites/{name}/storage", requireSession, s.site(s.getStorage))
	s.handle("POST /api/sites/{name}/processes/{process}/restart", requireSession, s.site(s.restartProcess))
	s.handle("POST /api/sites/{name}/deploy", requireSession, s.site(s.deploy(TriggerManual)))
	s.handle("POST /api/sites/{name}/redeploy", requireSession, s.site(s.deploy(TriggerRedeploy)))
	s.handle("POST /api/sites/{name}/rollback", requireSession, s.site(s.deploy(TriggerRollback)))

	s.handle("GET /api/sites/{name}/releases", requireSession, s.site(s.listReleases))
	s.handle("GET /api/sites/{name}/deploys", requireSession, s.site(s.listDeploys))
	s.handle("GET /api/sites/{name}/deploys/{id}", requireSession, s.deployRoute(s.getDeploy))
	s.handle("POST /api/sites/{name}/deploys/{id}/cancel", requireSession, s.deployRoute(s.cancelDeploy))
	s.handle("POST /api/sites/{name}/deploys/{id}/retry", requireSession, s.deployRoute(s.retryDeploy))
	s.handle("POST /api/sites/{name}/check-commands", requireSession, s.site(s.checkCommands))
	s.handle("GET /api/sites/{name}/deploys/{id}/log", requireSession, s.deployRoute(s.deployLog))
	s.handle("GET /api/sites/{name}/deploys/{id}/stream", requireSession, s.deployRoute(s.deployStream))

	s.handle("GET /api/sites/{name}/logs", requireSession, s.site(s.logs))
	s.handle("GET /api/sites/{name}/logs/download", requireSession, s.site(s.downloadLogs))
	s.handle("GET /api/sites/{name}/logs/stream", requireSession, s.site(s.logStream))

	s.handle("GET /api/sites/{name}/env", requireSession, s.site(s.listEnv))
	s.handle("PATCH /api/sites/{name}/env", requireSession, s.site(s.patchEnv))
	s.handle("POST /api/sites/{name}/env/import-files", requireSession, s.site(s.importEnvFiles))
	s.handle("PUT /api/sites/{name}/env/hidden", requireSession, s.site(s.setHiddenEnv))
	s.handle("GET /api/sites/{name}/env/{key}", requireSession, s.site(s.revealEnv))

	s.handle("GET /api/events", requireSession, s.events)
	s.postgresRoutes()
	s.redisRoutes()
	s.backupRoutes()
	s.cloudflareRoutes()
	s.githubRoutes()
	s.transferRoutes()
	s.importRoutes()
	s.httpsRoutes()
	s.requirementsRoutes()
	s.updateRoutes()
}

// ---- session ---------------------------------------------------------------

type sessionResponse struct {
	SetupRequired bool   `json:"setupRequired"`
	Authenticated bool   `json:"authenticated"`
	CSRFToken     string `json:"csrfToken"`
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) error {
	csrf := cookieValue(r, CSRFCookie)
	if !validCSRFToken(csrf) {
		csrf = newToken()
		setCookie(w, r, CSRFCookie, csrf, cookieMaxAge)
	}
	required, err := s.auth.SetupRequired(r.Context())
	if err != nil {
		return err
	}
	authed := false
	if !required {
		authed = s.authenticated(r)
	}
	if !authed && cookieValue(r, SessionCookie) != "" {
		setCookie(w, r, SessionCookie, "", -1)
	}
	writeJSON(w, http.StatusOK, sessionResponse{SetupRequired: required, Authenticated: authed, CSRFToken: csrf})
	return nil
}

type passwordBody struct {
	Password string `json:"password"`
}

func (s *Server) setup(w http.ResponseWriter, r *http.Request) error {
	var b passwordBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	tok, err := s.auth.Setup(r.Context(), b.Password)
	var pe *auth.PasswordError
	switch {
	case errors.As(err, &pe):
		return ErrInvalidInput("password", pe.Message)
	case errors.Is(err, auth.ErrSetupDone):
		return errSetupDone
	case err != nil:
		return err
	}
	return s.signedIn(w, r, tok)
}

func (s *Server) signedIn(w http.ResponseWriter, r *http.Request, tok string) error {
	setCookie(w, r, SessionCookie, tok, cookieMaxAge)
	writeJSON(w, http.StatusOK, sessionResponse{Authenticated: true, CSRFToken: cookieValue(r, CSRFCookie)})
	return nil
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) error {
	var b passwordBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Password == "" {
		return ErrInvalidInput("password", "Enter your password.")
	}
	tok, err := s.auth.LoginReplacing(r.Context(), clientKey(r), b.Password, cookieValue(r, SessionCookie))
	if err != nil {
		return passwordError(w, err, "password")
	}
	return s.signedIn(w, r, tok)
}

// passwordError maps auth failures of a password check.
func passwordError(w http.ResponseWriter, err error, field string) error {
	var te *auth.ThrottledError
	switch {
	case errors.As(err, &te):
		secs := int(math.Ceil(te.RetryAfter.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		mins := (secs + 59) / 60
		unit := "minutes"
		if mins == 1 {
			unit = "minute"
		}
		return NewError(http.StatusTooManyRequests, CodeTooManyAttempts,
			fmt.Sprintf("Too many wrong passwords. Try again in %d %s.", mins, unit))
	case errors.Is(err, auth.ErrWrongPassword):
		return errWrongPassword.WithField(field, errWrongPassword.Message)
	case errors.Is(err, auth.ErrSetupRequired):
		return NewError(http.StatusUnauthorized, CodeUnauthenticated, "Set an admin password first.")
	case errors.Is(err, auth.ErrSessionEnded):
		return errUnauthenticated
	}
	return err
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) error {
	if err := s.auth.Logout(r.Context(), cookieValue(r, SessionCookie)); err != nil {
		return err
	}
	setCookie(w, r, SessionCookie, "", -1)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

type changePasswordBody struct {
	Current string `json:"current"`
	New     string `json:"new"`
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) error {
	var b changePasswordBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Current == "" {
		return ErrInvalidInput("current", "Enter your current password.")
	}
	err := s.auth.ChangePassword(r.Context(), clientKey(r), cookieValue(r, SessionCookie), b.Current, b.New)
	var pe *auth.PasswordError
	if errors.As(err, &pe) {
		return ErrInvalidInput("new", pe.Message)
	}
	if err != nil {
		return passwordError(w, err, "current")
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ---- system and settings ---------------------------------------------------

func (s *Server) getSystem(w http.ResponseWriter, r *http.Request) error {
	sys, err := s.backend.System(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, sys.normalized())
	return nil
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) error {
	st, err := s.backend.Settings(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, st)
	return nil
}

type settingsBody struct {
	ProxyPort *int `json:"proxyPort"`
	AdminPort *int `json:"adminPort"`
	Logs      *struct {
		MaxFileMB *int `json:"maxFileMB"`
		KeepFiles *int `json:"keepFiles"`
	} `json:"logs"`
}

func (s *Server) patchSettings(w http.ResponseWriter, r *http.Request) error {
	var b settingsBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	p := SettingsPatch{ProxyPort: b.ProxyPort, AdminPort: b.AdminPort}
	checkRange := func(path string, v *int, lo, hi int, msg string) {
		if v != nil && (*v < lo || *v > hi) {
			fe.add(path, msg)
		}
	}
	checkRange("proxyPort", b.ProxyPort, 1, 65535, "Use a port from 1 to 65535.")
	checkRange("adminPort", b.AdminPort, 1, 65535, "Use a port from 1 to 65535.")
	if b.Logs != nil {
		p.MaxFileMB, p.KeepFiles = b.Logs.MaxFileMB, b.Logs.KeepFiles
		checkRange("logs.maxFileMB", b.Logs.MaxFileMB, 1, 1000, "Use a size from 1 to 1000 MB.")
		checkRange("logs.keepFiles", b.Logs.KeepFiles, 1, 50, "Keep from 1 to 50 files.")
	}
	if e := fe.err(); e != nil {
		return e
	}
	if p.ProxyPort != nil || p.AdminPort != nil {
		cur, err := s.backend.Settings(r.Context())
		if err != nil {
			return err
		}
		proxy, admin := cur.ProxyPort, cur.AdminPort
		if p.ProxyPort != nil {
			proxy = *p.ProxyPort
		}
		if p.AdminPort != nil {
			admin = *p.AdminPort
		}
		if proxy == admin {
			const m = "The website port and the admin port must be different."
			field := "adminPort"
			if p.ProxyPort != nil {
				field = "proxyPort"
			}
			return ErrInvalidInput(field, m)
		}
	}
	st, err := s.backend.UpdateSettings(r.Context(), p)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, st)
	return nil
}

// ---- inspection and env parsing --------------------------------------------

type inspectBody struct {
	Source  *sourceBody      `json:"source"`
	RootDir Optional[string] `json:"rootDir"`
}

func (s *Server) inspect(w http.ResponseWriter, r *http.Request) error {
	var b inspectBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	if b.Source == nil {
		fe.add("source", "Choose where the code comes from.")
		return fe.err()
	}
	src := validateSource("source", *b.Source, &fe)
	var root *string
	if b.RootDir.Set && !b.RootDir.Null {
		v, msg := cleanRelDir(b.RootDir.Value)
		if msg != "" {
			fe.add("rootDir", msg)
		} else if v != "" {
			root = &v
		}
	}
	if e := fe.err(); e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(r.Context(), inspectTimeout)
	defer cancel()
	ins, err := s.backend.Inspect(ctx, src, root)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded && r.Context().Err() == nil {
			return NewError(http.StatusInternalServerError, CodeInternal, "Checking the source took too long. Try again.")
		}
		return err
	}
	writeJSON(w, http.StatusOK, ins.normalized())
	return nil
}

type parseEnvBody struct {
	Text *string `json:"text"`
}

func (s *Server) parseEnv(w http.ResponseWriter, r *http.Request) error {
	var b parseEnvBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Text == nil {
		return ErrInvalidInput("text", "Paste the contents of a .env file.")
	}
	writeJSON(w, http.StatusOK, dotenv.Parse(*b.Text))
	return nil
}

// ---- sites -----------------------------------------------------------------

// site wraps a per-site handler: unknown-looking names are 404 before the
// backend sees them.
func (s *Server) site(fn func(w http.ResponseWriter, r *http.Request, name string) error) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		name := r.PathValue("name")
		if !validSiteName(name) {
			return ErrSiteNotFound()
		}
		return fn(w, r, name)
	}
}

var deployIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (s *Server) deployRoute(fn func(w http.ResponseWriter, r *http.Request, name, id string) error) handlerFunc {
	return s.site(func(w http.ResponseWriter, r *http.Request, name string) error {
		id := r.PathValue("id")
		if !deployIDRE.MatchString(id) {
			return ErrNotFound("There's no deploy with that ID.")
		}
		return fn(w, r, name, id)
	})
}

type sitesResponse struct {
	Sites []Site `json:"sites"`
}

func (s *Server) listSites(w http.ResponseWriter, r *http.Request) error {
	sites, err := s.backend.ListSites(r.Context())
	if err != nil {
		return err
	}
	out := make([]Site, len(sites))
	for i := range sites {
		out[i] = sites[i].normalized()
	}
	slices.SortFunc(out, func(a, b Site) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, http.StatusOK, sitesResponse{out})
	return nil
}

type createSiteBody struct {
	Name    *string           `json:"name"`
	Source  *sourceBody       `json:"source"`
	Domains []string          `json:"domains"`
	Env     map[string]string `json:"env"`
	Config  *configBody       `json:"config"`
	// ImportEnvFiles: use the values of the folder's env files.
	ImportEnvFiles bool `json:"importEnvFiles"`
	// Redis: turn on a Redis server for the site (docs/api.md 10.4).
	Redis bool `json:"redis"`
	// NotNeeded: requirement IDs marked Not needed (docs/api.md 5.9).
	NotNeeded []string `json:"notNeeded"`
}

type siteDeployResponse struct {
	Site   Site   `json:"site"`
	Deploy Deploy `json:"deploy"`
}

func (s *Server) createSite(w http.ResponseWriter, r *http.Request) error {
	var b createSiteBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	req := CreateSiteRequest{Env: map[string]string{}, ImportEnvFiles: b.ImportEnvFiles, Redis: b.Redis}
	if ids, e := requirementIDs(b.NotNeeded); e != nil {
		return e
	} else {
		req.NotNeeded = ids
	}
	if b.Name == nil {
		fe.add("name", "Enter a name.")
	} else if name := strings.TrimSpace(*b.Name); !validSiteName(name) {
		fe.add("name", siteNameMessage(name))
	} else {
		req.Name = name
	}
	if b.Source == nil {
		fe.add("source", "Choose where the code comes from.")
	} else {
		req.Source = validateSource("source", *b.Source, &fe)
	}
	req.Domains = validateDomains(b.Domains, &fe)
	validateEnvVars("env", b.Env, &fe)
	for k, v := range b.Env {
		req.Env[k] = v
	}
	if b.Config != nil {
		req.Config = validateConfig(*b.Config, &fe)
	}
	if e := fe.err(); e != nil {
		return e
	}
	site, dep, err := s.backend.CreateSite(r.Context(), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, siteDeployResponse{site.normalized(), dep.normalized()})
	return nil
}

func (s *Server) getSite(w http.ResponseWriter, r *http.Request, name string) error {
	site, err := s.backend.GetSite(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, site.normalized())
	return nil
}

// setSiteLabel: PUT /api/sites/{name}/label {displayName?, group?}.
func (s *Server) setSiteLabel(w http.ResponseWriter, r *http.Request, name string) error {
	var b struct {
		DisplayName *string `json:"displayName"`
		Group       *string `json:"group"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.DisplayName == nil && b.Group == nil {
		return ErrInvalidInput("displayName", "Send a display name or a group.")
	}
	site, err := s.backend.SetSiteLabel(r.Context(), name, b.DisplayName, b.Group)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, site.normalized())
	return nil
}

// setSiteRedirects: PUT /api/sites/{name}/redirects {redirects: [...]}.
func (s *Server) setSiteRedirects(w http.ResponseWriter, r *http.Request, name string) error {
	var b struct {
		Redirects []SiteRedirect `json:"redirects"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	site, err := s.backend.SetSiteRedirects(r.Context(), name, b.Redirects)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, site.normalized())
	return nil
}

// renameGroup: POST /api/site-groups/rename {from, to}; to "" ungroups.
func (s *Server) renameGroup(w http.ResponseWriter, r *http.Request) error {
	var b struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if strings.TrimSpace(b.From) == "" {
		return ErrInvalidInput("from", "Say which group to rename.")
	}
	if err := s.backend.RenameGroup(r.Context(), b.From, b.To); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) getStorage(w http.ResponseWriter, r *http.Request, name string) error {
	v, err := s.backend.SiteStorage(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

type updateSiteBody struct {
	Domains Optional[[]string]   `json:"domains"`
	Source  Optional[sourceBody] `json:"source"`
	Config  *configBody          `json:"config"`
}

func (s *Server) updateSite(w http.ResponseWriter, r *http.Request, name string) error {
	var b updateSiteBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	var req UpdateSiteRequest
	if b.Domains.Set {
		if b.Domains.Null {
			fe.add("domains", "Send a list of domains (it may be empty).")
		} else {
			d := validateDomains(b.Domains.Value, &fe)
			req.Domains = &d
		}
	}
	if b.Source.Set {
		if b.Source.Null {
			fe.add("source", "Choose where the code comes from.")
		} else {
			src := validateSource("source", b.Source.Value, &fe)
			req.Source = &src
		}
	}
	if b.Config != nil {
		req.Config = validateConfig(*b.Config, &fe)
	}
	if e := fe.err(); e != nil {
		return e
	}
	site, err := s.backend.UpdateSite(r.Context(), name, req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, site.normalized())
	return nil
}

type deleteBody struct {
	Confirm      string `json:"confirm"`
	DropDatabase bool   `json:"dropDatabase"`
}

func (s *Server) deleteSite(w http.ResponseWriter, r *http.Request, name string) error {
	var b deleteBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Confirm != name {
		return ErrInvalidInput("confirm", "Type the site's name to confirm.")
	}
	if err := s.backend.DeleteSite(r.Context(), name, b.DropDatabase); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) action(action string) func(w http.ResponseWriter, r *http.Request, name string) error {
	return func(w http.ResponseWriter, r *http.Request, name string) error {
		var b struct{}
		if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
			return e
		}
		site, err := s.backend.SiteAction(r.Context(), name, action)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, site.normalized())
		return nil
	}
}

type rollbackBody struct {
	ReleaseID string `json:"releaseId"`
	Tag       string `json:"tag"`
}

func (s *Server) deploy(trigger string) func(w http.ResponseWriter, r *http.Request, name string) error {
	return func(w http.ResponseWriter, r *http.Request, name string) error {
		var b rollbackBody
		if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
			return e
		}
		req := DeployRequest{Trigger: trigger}
		if trigger == TriggerRollback {
			id := strings.TrimSpace(b.ReleaseID)
			if id == "" {
				return ErrInvalidInput("releaseId", "Choose a version to roll back to.")
			}
			if !deployIDRE.MatchString(id) {
				return ErrNotFound("That version is no longer kept.")
			}
			req.ReleaseID = id
		}
		if trigger == TriggerManual && strings.TrimSpace(b.Tag) != "" {
			t := strings.TrimSpace(b.Tag)
			if len(t) > 200 || !tagPatternRE.MatchString(t) || strings.ContainsAny(t, "*?[]") {
				return ErrInvalidInput("tag", "Choose a tag.")
			}
			req.Tag = t
		}
		site, dep, err := s.backend.Deploy(r.Context(), name, req)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, siteDeployResponse{site.normalized(), dep.normalized()})
		return nil
	}
}

func (s *Server) retryDeploy(w http.ResponseWriter, r *http.Request, name, id string) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	site, dep, err := s.backend.RetryDeploy(r.Context(), name, id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, siteDeployResponse{site.normalized(), dep.normalized()})
	return nil
}

type checkCommandsBody struct {
	ReleaseCommand      configFieldBody            `json:"releaseCommand"`
	ReleaseFolder       configFieldBody            `json:"releaseFolder"`
	BackgroundProcesses Optional[[]backgroundBody] `json:"backgroundProcesses"`
}

type checkCommandsResponse struct {
	Checks []CommandCheck `json:"checks"`
}

func (s *Server) checkCommands(w http.ResponseWriter, r *http.Request, name string) error {
	var b checkCommandsBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	cfg := validateConfig(configBody{ReleaseCommand: b.ReleaseCommand, ReleaseFolder: b.ReleaseFolder, BackgroundProcesses: b.BackgroundProcesses}, &fe)
	if e := fe.err(); e != nil {
		return e
	}
	var req CommandCheckRequest
	if cfg.ReleaseCommand.Set {
		v := ""
		if cfg.ReleaseCommand.Value != nil {
			v = *cfg.ReleaseCommand.Value
		}
		req.ReleaseCommand = &v
	}
	if cfg.ReleaseFolder.Set {
		v := ""
		if cfg.ReleaseFolder.Value != nil {
			v = *cfg.ReleaseFolder.Value
		}
		req.ReleaseFolder = &v
	}
	req.BackgroundProcesses = cfg.BackgroundProcesses
	checks, err := s.backend.CheckCommands(r.Context(), name, req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, checkCommandsResponse{nz(checks)})
	return nil
}

func (s *Server) cancelDeploy(w http.ResponseWriter, r *http.Request, name, id string) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	dep, err := s.backend.CancelDeploy(r.Context(), name, id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, dep.normalized())
	return nil
}

// ---- releases and deploys --------------------------------------------------

type releasesResponse struct {
	Releases []ReleaseItem `json:"releases"`
}

func (s *Server) listReleases(w http.ResponseWriter, r *http.Request, name string) error {
	rel, err := s.backend.ListReleases(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, releasesResponse{nz(rel)})
	return nil
}

// intParam parses an optional integer query parameter within [lo, hi].
func intParam(r *http.Request, name string, def, lo, hi int, fe *fieldErrors) int {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < lo || v > hi {
		fe.add(name, fmt.Sprintf("Use a whole number from %d to %d.", lo, hi))
		return def
	}
	return v
}

type deploysResponse struct {
	Deploys []Deploy `json:"deploys"`
	HasMore bool     `json:"hasMore"`
}

func (s *Server) listDeploys(w http.ResponseWriter, r *http.Request, name string) error {
	var fe fieldErrors
	limit := intParam(r, "limit", 20, 1, 100, &fe)
	before := intParam(r, "before", 0, 1, math.MaxInt32, &fe)
	if e := fe.err(); e != nil {
		return e
	}
	deps, more, err := s.backend.ListDeploys(r.Context(), name, limit, before)
	if err != nil {
		return err
	}
	out := make([]Deploy, len(deps))
	for i := range deps {
		out[i] = deps[i].normalized()
	}
	writeJSON(w, http.StatusOK, deploysResponse{out, more})
	return nil
}

func (s *Server) getDeploy(w http.ResponseWriter, r *http.Request, name, id string) error {
	dep, err := s.backend.GetDeploy(r.Context(), name, id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, dep.normalized())
	return nil
}

func (s *Server) deployLog(w http.ResponseWriter, r *http.Request, name, id string) error {
	dep, err := s.backend.GetDeploy(r.Context(), name, id)
	if err != nil {
		return err
	}
	var filename string
	if r.URL.Query().Get("download") == "1" {
		filename = fmt.Sprintf("%s-deploy-%d.log", name, dep.Number)
	}
	tw := newTextWriter(w, filename)
	err = s.backend.DeployLog(r.Context(), name, id, tw.line)
	return tw.finish(err)
}

// ---- logs ------------------------------------------------------------------

type linesResponse struct {
	Lines []LogLine `json:"lines"`
}

type searchResponse struct {
	Lines     []LogLine `json:"lines"`
	Truncated bool      `json:"truncated"`
}

const maxQuery = 1000

// processParam reads the optional process filter of the app log endpoints:
// "" (all), "web" or a background process name.
func processParam(r *http.Request, fe *fieldErrors) string {
	p := r.URL.Query().Get("process")
	if p != "" && !processNameRE.MatchString(p) {
		fe.add("process", "Choose web or a background process.")
		return ""
	}
	return p
}

var processNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

func (s *Server) restartProcess(w http.ResponseWriter, r *http.Request, name string) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	process := r.PathValue("process")
	if !processNameRE.MatchString(process) || process == "web" {
		return ErrNotFound("This site has no background process with that name.")
	}
	site, err := s.backend.RestartProcess(r.Context(), name, process)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, site.normalized())
	return nil
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request, name string) error {
	var fe fieldErrors
	q := r.URL.Query()
	process := processParam(r, &fe)
	if q.Has("q") {
		text := strings.TrimSpace(q.Get("q"))
		limit := intParam(r, "limit", 500, 1, 5000, &fe)
		if text == "" {
			fe.add("q", "Enter something to search for.")
		} else if len(text) > maxQuery {
			fe.add("q", "Search for at most 1000 characters.")
		}
		if e := fe.err(); e != nil {
			return e
		}
		lines, truncated, err := s.backend.SearchLogs(r.Context(), name, text, limit, process)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, searchResponse{cleanLines(lines), truncated})
		return nil
	}
	tail := intParam(r, "tail", 500, 1, 5000, &fe)
	if e := fe.err(); e != nil {
		return e
	}
	lines, err := s.backend.TailLogs(r.Context(), name, tail, process)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, linesResponse{cleanLines(lines)})
	return nil
}

func (s *Server) downloadLogs(w http.ResponseWriter, r *http.Request, name string) error {
	// Fail with a proper 404 before any header is sent.
	if _, err := s.backend.GetSite(r.Context(), name); err != nil {
		return err
	}
	filename := fmt.Sprintf("%s-%s.log", name, s.opts.Now().Format("20060102-1504"))
	tw := newTextWriter(w, filename)
	err := s.backend.ExportLogs(r.Context(), name, tw.line)
	return tw.finish(err)
}

// ---- environment -----------------------------------------------------------

func sortEnv(l EnvList) EnvList {
	l = l.normalized()
	l.Vars = slices.Clone(l.Vars)
	slices.SortFunc(l.Vars, func(a, b EnvVar) int { return strings.Compare(a.Key, b.Key) })
	return l
}

func (s *Server) listEnv(w http.ResponseWriter, r *http.Request, name string) error {
	l, err := s.backend.ListEnv(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, sortEnv(l))
	return nil
}

type revealResponse struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func (s *Server) revealEnv(w http.ResponseWriter, r *http.Request, name string) error {
	key := r.PathValue("key")
	if !dotenv.ValidKey(key) {
		return ErrNotFound("There's no variable with that name.")
	}
	v, err := s.backend.RevealEnv(r.Context(), name, key)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, revealResponse{key, v})
	return nil
}

type patchEnvBody struct {
	Set    map[string]string `json:"set"`
	Delete []string          `json:"delete"`
}

func (s *Server) patchEnv(w http.ResponseWriter, r *http.Request, name string) error {
	var b patchEnvBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	validateEnvVars("set", b.Set, &fe)
	del := make([]string, 0, len(b.Delete))
	seen := map[string]bool{}
	for i, k := range b.Delete {
		switch {
		case !dotenv.ValidKey(k):
			fe.add("delete."+strconv.Itoa(i), "Names use letters, digits and _, and don't start with a digit.")
		case b.Set != nil && hasKey(b.Set, k):
			fe.add("set."+k, "A variable can't be set and deleted at the same time.")
		case !seen[k]:
			seen[k] = true
			del = append(del, k)
		}
	}
	if e := fe.err(); e != nil {
		return e
	}
	set := b.Set
	if set == nil {
		set = map[string]string{}
	}
	res, err := s.backend.PatchEnv(r.Context(), name, set, del)
	if err != nil {
		return err
	}
	res.EnvList = sortEnv(res.EnvList)
	res.RebuildKeys = nz(res.RebuildKeys)
	slices.Sort(res.RebuildKeys)
	writeJSON(w, http.StatusOK, res)
	return nil
}

type importEnvFilesBody struct {
	Overwrite bool `json:"overwrite"`
}

// importEnvFiles copies the values of a folder site's env files into its
// variables (docs/api.md section 8).
func (s *Server) importEnvFiles(w http.ResponseWriter, r *http.Request, name string) error {
	var b importEnvFilesBody
	if r.ContentLength != 0 {
		if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
			return e
		}
	}
	res, err := s.backend.ImportEnvFiles(r.Context(), name, b.Overwrite)
	if err != nil {
		return err
	}
	res.EnvList = sortEnv(res.EnvList)
	res.RebuildKeys = nz(res.RebuildKeys)
	slices.Sort(res.RebuildKeys)
	res.Imported, res.Kept = nz(res.Imported), nz(res.Kept)
	writeJSON(w, http.StatusOK, res)
	return nil
}

type hiddenEnvBody struct {
	Names []string `json:"names"`
}

// setHiddenEnv replaces the names the environment page hides
// (docs/api.md section 8).
func (s *Server) setHiddenEnv(w http.ResponseWriter, r *http.Request, name string) error {
	var b hiddenEnvBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	if b.Names == nil {
		fe.add("names", "Send a list of names (it may be empty).")
	}
	if len(b.Names) > 1000 {
		fe.add("names", "That is too many names.")
	}
	names := make([]string, 0, len(b.Names))
	seen := map[string]bool{}
	for i, k := range b.Names {
		switch {
		case !dotenv.ValidKey(k):
			fe.add("names."+strconv.Itoa(i), "Names use letters, digits and _, and don't start with a digit.")
		case !seen[k]:
			seen[k] = true
			names = append(names, k)
		}
	}
	if e := fe.err(); e != nil {
		return e
	}
	site, err := s.backend.SetHiddenEnv(r.Context(), name, names)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, site.normalized())
	return nil
}

func hasKey(m map[string]string, k string) bool {
	_, ok := m[k]
	return ok
}
