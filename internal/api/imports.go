package api

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"nextserver/internal/dockerimport"
	"nextserver/internal/iisimport"
)

// ImportsBackend is Import from Docker (docs/api.md section 15). No method
// ever returns a setting value or a password: plans and imports hold
// setting names only.
type ImportsBackend interface {
	// Docker reports whether Docker is reachable and, when it is, its
	// compose projects. Docker not running is a normal answer, not an
	// error.
	Docker(ctx context.Context) (DockerStatus, error)
	// DockerPlan scans one compose project.
	DockerPlan(ctx context.Context, project string) (DockerPlan, error)
	// DockerGitHub checks a GitHub repo's access again for the review
	// (after connecting GitHub or choosing repos). branch and commit may
	// be "".
	DockerGitHub(ctx context.Context, repo, branch, commit string) (GitHubAccess, error)
	// StartImport checks the choices against a fresh scan (409
	// docker_changed when the fingerprint differs), records the import and
	// starts it.
	StartImport(ctx context.Context, req ImportRequest) (Import, error)
	ListImports(ctx context.Context) ([]Import, error)
	GetImport(ctx context.Context, id string) (Import, error)
	// SwitchOver starts Switch over; confirm is the site's name (the API
	// has checked it).
	SwitchOver(ctx context.Context, id, confirm string) (Import, error)
	SwitchBack(ctx context.Context, id string) (Import, error)
	// RetryImport resumes the job that stopped (Try again).
	RetryImport(ctx context.Context, id string) (Import, error)
	// CheckImport checks a switched import's domains again, once each
	// (Check again), and returns the import.
	CheckImport(ctx context.Context, id string) (Import, error)
	// DoneWithDocker forgets a switched import's record.
	DoneWithDocker(ctx context.Context, id string) error
	// RemoveImport deletes a failed or unswitched import: the site it made,
	// that site's database, and the record. confirm is the site's name.
	RemoveImport(ctx context.Context, id, confirm string) error
	// DockerDatabase finds the Postgres container the site's Docker app
	// uses, by a fresh scan of its import's project (404 when the site has
	// no import record).
	DockerDatabase(ctx context.Context, site string) (DockerDatabase, error)
	// CopyDockerDatabase copies that database into the site's database
	// again ("Copy the database from Docker") and returns what it copied.
	CopyDockerDatabase(ctx context.Context, site string) (DockerDatabase, error)
	// IIS scans IIS and PM2 on this server (docs/api.md 15a): every IIS
	// site's plan. No IIS is a normal answer (state not_installed).
	IIS(ctx context.Context) (IISStatus, error)
	// IISPlan plans one IIS site.
	IISPlan(ctx context.Context, site string) (IISSite, error)
	// StartIISImport checks the choices against a fresh plan (409
	// iis_changed when the fingerprint differs), records the import and
	// starts it.
	StartIISImport(ctx context.Context, req IISImportRequest) (Import, error)
}

// IISStatus is GET /api/iis (docs/api.md 15a.1).
type IISStatus struct {
	State    string                  `json:"state"` // ok | not_installed | error | unavailable
	Message  *string                 `json:"message"`
	Sites    []IISSite               `json:"sites"`
	PM2      []iisimport.PM2HomeInfo `json:"pm2"`
	Problems []string                `json:"problems"`
}

// IISSite is one IIS site's plan (POST /api/iis/plan).
type IISSite struct {
	Plan      iisimport.Plan `json:"plan"`
	NameTaken bool           `json:"nameTaken"`
	Import    *ImportSummary `json:"import"`
}

// IISImportRequest is a validated POST /api/imports body with kind "iis".
type IISImportRequest struct {
	Site           string
	Fingerprint    string
	Name           string
	ImportEnvFiles bool
	// Domains, if not nil, replaces the plan's domains.
	Domains *[]string
	// NotNeeded are requirement IDs marked Not needed on the review.
	NotNeeded []string
}

// IISSwitch is what Switch over changed in PM2, IIS and HTTPS on this
// server (docs/api.md 15a.2).
type IISSwitch struct {
	PM2          *IISSwitchPM2   `json:"pm2"`
	Site         *IISSwitchSite  `json:"site"`
	HTTPS        *IISSwitchHTTPS `json:"https"`
	Certificates []string        `json:"certificates"`
}

// IISSwitchPM2 is the PM2 app Switch over stopped.
type IISSwitchPM2 struct {
	Name      string `json:"name"`
	Home      string `json:"home"`
	WasOnline bool   `json:"wasOnline"`
	Stopped   bool   `json:"stopped"`
}

// IISSwitchSite is the IIS site Switch over stopped.
type IISSwitchSite struct {
	Name             string `json:"name"`
	ServerAutoStart  bool   `json:"serverAutoStart"`
	State            string `json:"state"`
	AutoStartChanged bool   `json:"autoStartChanged"`
	Stopped          bool   `json:"stopped"`
}

// IISSwitchHTTPS is HTTPS on this server before Switch over changed it.
type IISSwitchHTTPS struct {
	WasEnabled bool    `json:"wasEnabled"`
	Port       int     `json:"port"`
	Address    *string `json:"address"`
	Changed    bool    `json:"changed"`
}

// CodeIISChanged: the IIS site or its PM2 app changed since it was
// reviewed (409).
const CodeIISChanged = "iis_changed"

// ErrIISChanged is the iis_changed error.
func ErrIISChanged(message string) *Error {
	return NewError(http.StatusConflict, CodeIISChanged, message)
}

// DockerDatabase is GET /api/sites/{name}/docker-database (docs/api.md
// 15.5).
type DockerDatabase struct {
	Database *dockerimport.Database        `json:"database"`
	Address  *dockerimport.DatabaseAddress `json:"address"`
}

// Events of imports (docs/api.md 15.4).
const (
	EventImport        = "import"         // Import
	EventImportDeleted = "import.deleted" // ImportDeleted
)

// Error codes of imports.
const (
	// CodeDocker: Docker could not be reached or refused a request (502).
	CodeDocker = "docker_error"
	// CodeDockerChanged: the Docker site changed since it was reviewed
	// (409).
	CodeDockerChanged = "docker_changed"
)

// ErrDocker is the docker_error error.
func ErrDocker(message string) *Error { return NewError(http.StatusBadGateway, CodeDocker, message) }

// ErrDockerChanged is the docker_changed error.
func ErrDockerChanged(message string) *Error {
	return NewError(http.StatusConflict, CodeDockerChanged, message)
}

// DockerStatus is GET /api/docker.
type DockerStatus struct {
	State      string                 `json:"state"`
	Message    *string                `json:"message"`
	Version    *string                `json:"version"`
	APIVersion *string                `json:"apiVersion"`
	Overview   *dockerimport.Overview `json:"overview"`
}

// DockerPlan is POST /api/docker/plan.
type DockerPlan struct {
	Plan      dockerimport.Plan `json:"plan"`
	NameTaken bool              `json:"nameTaken"`
	Import    *ImportSummary    `json:"import"`
	// GitHub is the access check of a GitHub source (docs/api.md 15.1),
	// null unless the plan's source is a GitHub repo.
	GitHub *GitHubAccess `json:"github"`
}

// GitHubAccess is whether an import can deploy from a GitHub repo and
// watch it (docs/api.md 15.1).
type GitHubAccess struct {
	State       string  `json:"state"` // ok | not_signed_in | no_access | not_found | branch_missing | error
	Message     *string `json:"message"`
	InstallURL  *string `json:"installUrl"`
	CanDeploy   bool    `json:"canDeploy"`
	Repo        string  `json:"repo"`
	Branch      *string `json:"branch"`
	BranchHead  *string `json:"branchHead"`
	LocalCommit *string `json:"localCommit"`
	Relation    string  `json:"relation"` // same | local_behind | local_ahead_or_different | unknown
	// DefaultBranch is the repo's default branch when the repo could be
	// read, else null.
	DefaultBranch *string `json:"defaultBranch"`
	// RepoSize is the size of branchHead's files (docs/api.md 4), null
	// when the repo can't be deployed now or its file list can't be read.
	RepoSize *RepoSize `json:"repoSize"`
}

// ImportRequest is a validated POST /api/imports body.
type ImportRequest struct {
	Project     string
	Fingerprint string
	Name        string
	// Source is "github", "folder" or "" (not chosen: GitHub when it can
	// be read now).
	Source string
	Repo   string
	Branch string
	// TagPattern makes a GitHub site follow tags matching it ("" the
	// branch).
	TagPattern      string
	Volumes         map[string]bool
	WithoutDatabase bool
	// EmptyDatabase sets up an empty database in place of the address in
	// the plan's databaseAddress.
	EmptyDatabase bool
	// Domains, if not nil, replaces the plan's domains (lowercased, no
	// duplicates).
	Domains *[]string
	// NotNeeded are requirement IDs marked Not needed on the review
	// (section 5.9).
	NotNeeded []string
}

// ImportChoices are the choices an import was made with.
type ImportChoices struct {
	Name            string          `json:"name"`
	Source          string          `json:"source"`
	Repo            *string         `json:"repo"`
	Branch          *string         `json:"branch"`
	TagPattern      *string         `json:"tagPattern"`
	Volumes         map[string]bool `json:"volumes"`
	WithoutDatabase bool            `json:"withoutDatabase"`
	EmptyDatabase   bool            `json:"emptyDatabase"`
	Domains         []string        `json:"domains"`
	// ImportEnvFiles (IIS): the folder's .env files' values were added.
	ImportEnvFiles bool `json:"importEnvFiles"`
}

// ImportStep is one step of an import's current job.
type ImportStep struct {
	Name    string  `json:"name"`
	Label   string  `json:"label"`
	Status  string  `json:"status"`
	Message *string `json:"message"`
	// DeployID is the deploy step's deploy once it is queued, else null.
	DeployID *string `json:"deployId"`
}

// ImportError is why an import's job stopped.
type ImportError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Step    string `json:"step"`
}

// ImportContainer is a container Switch over stopped.
type ImportContainer struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Role          string `json:"role"`
	RestartPolicy string `json:"restartPolicy"`
	WasRunning    bool   `json:"wasRunning"`
	Stopped       bool   `json:"stopped"`
	PolicyChanged bool   `json:"policyChanged"`
	Ports         []int  `json:"ports"`
}

// ImportDNSChange is a DNS record Switch over moved.
type ImportDNSChange struct {
	Hostname       string `json:"hostname"`
	OriginalTarget string `json:"originalTarget"`
	Repointed      bool   `json:"repointed"`
	Restored       bool   `json:"restored"`
	// Wildcard is the wildcard record that covered a name with no record
	// of its own; Switch over created NextServer's record for the name and
	// Switch back deletes it. Null for a repointed record.
	Wildcard *string `json:"wildcard"`
}

// ImportNameCheck is whether a domain reached NextServer after Switch
// over (docs/api.md 15.3).
type ImportNameCheck struct {
	Hostname  string  `json:"hostname"`
	OK        bool    `json:"ok"`
	Code      *string `json:"code"`
	Message   *string `json:"message"`
	Details   *string `json:"details"`
	CheckedAt Time    `json:"checkedAt"`
}

// ImportSwitch is what Switch over changed.
type ImportSwitch struct {
	Containers []ImportContainer `json:"containers"`
	Domains    []string          `json:"domains"`
	DNS        []ImportDNSChange `json:"dns"`
	Hints      []string          `json:"hints"`
	Checks     []ImportNameCheck `json:"checks"`
	Warning    bool              `json:"warning"`
	// IIS is what Switch over changed for an import from IIS (null for
	// Docker).
	IIS *IISSwitch `json:"iis"`
}

// Import is one import (docs/api.md 15.2).
type Import struct {
	ID string `json:"id"`
	// Kind is "docker" or "iis".
	Kind    string       `json:"kind"`
	Project string       `json:"project"`
	Site    string       `json:"site"`
	State   string       `json:"state"`
	Step    *string      `json:"step"`
	Steps   []ImportStep `json:"steps"`
	Error   *ImportError `json:"error"`
	// Plan is a Docker import's plan; IIS an IIS import's (the other null).
	Plan      *dockerimport.Plan `json:"plan"`
	IIS       *iisimport.Plan    `json:"iis"`
	Choices   ImportChoices      `json:"choices"`
	Switch    *ImportSwitch      `json:"switch"`
	Skipped   []string           `json:"skipped"`
	Previous  []string           `json:"previous"`
	Actions   []string           `json:"actions"`
	CreatedAt Time               `json:"createdAt"`
	UpdatedAt Time               `json:"updatedAt"`
}

// ImportSummary is the site object's "import" (docs/api.md 5.1).
type ImportSummary struct {
	ID      string       `json:"id"`
	Kind    string       `json:"kind"`
	State   string       `json:"state"`
	Step    *string      `json:"step"`
	Error   *ImportError `json:"error"`
	Actions []string     `json:"actions"`
	Stops   []string     `json:"stops"`
}

// ImportDeleted is the "import.deleted" event payload.
type ImportDeleted struct {
	ID string `json:"id"`
}

func (i Import) normalized() Import {
	i.Steps = nz(i.Steps)
	i.Skipped = nz(i.Skipped)
	i.Previous = nz(i.Previous)
	i.Actions = nz(i.Actions)
	i.Choices.Domains = nz(i.Choices.Domains)
	if i.Choices.Volumes == nil {
		i.Choices.Volumes = map[string]bool{}
	}
	if i.Kind == "" {
		i.Kind = "docker"
	}
	return i
}

func (s *Server) importRoutes() {
	s.handle("GET /api/docker", requireSession, s.getDocker)
	s.handle("POST /api/docker/plan", requireSession, s.dockerPlan)
	s.handle("POST /api/docker/github", requireSession, s.dockerGitHub)
	s.handle("GET /api/imports", requireSession, s.listImports)
	s.handle("POST /api/imports", requireSession, s.startImport)
	s.handle("GET /api/imports/{id}", requireSession, s.importRoute(s.getImport))
	s.handle("DELETE /api/imports/{id}", requireSession, s.importRoute(s.removeImport))
	s.handle("POST /api/imports/{id}/switch-over", requireSession, s.importRoute(s.switchOver))
	s.handle("POST /api/imports/{id}/switch-back", requireSession, s.importRoute(s.importAction(ImportsBackend.SwitchBack)))
	s.handle("POST /api/imports/{id}/retry", requireSession, s.importRoute(s.importAction(ImportsBackend.RetryImport)))
	s.handle("POST /api/imports/{id}/done", requireSession, s.importRoute(s.doneWithDocker))
	s.handle("POST /api/imports/{id}/check", requireSession, s.importRoute(s.checkImport))
	s.handle("GET /api/iis", requireSession, s.getIIS)
	s.handle("POST /api/iis/plan", requireSession, s.iisPlan)
	s.handle("GET /api/sites/{name}/docker-database", requireSession, s.site(s.getDockerDatabase))
	s.handle("POST /api/sites/{name}/docker-database/copy", requireSession, s.site(s.copyDockerDatabase))
}

func (s *Server) getDockerDatabase(w http.ResponseWriter, r *http.Request, name string) error {
	d, err := s.backend.DockerDatabase(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, d)
	return nil
}

func (s *Server) copyDockerDatabase(w http.ResponseWriter, r *http.Request, name string) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	d, err := s.backend.CopyDockerDatabase(r.Context(), name)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, d)
	return nil
}

var importIDRE = regexp.MustCompile(`^[0-9]{1,18}$`)

func (s *Server) importRoute(fn func(w http.ResponseWriter, r *http.Request, id string) error) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		if !importIDRE.MatchString(id) {
			return ErrNotFound("There's no such import.")
		}
		return fn(w, r, id)
	}
}

func (s *Server) getDocker(w http.ResponseWriter, r *http.Request) error {
	d, err := s.backend.Docker(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, d)
	return nil
}

type dockerPlanBody struct {
	Project *string `json:"project"`
}

func (s *Server) dockerPlan(w http.ResponseWriter, r *http.Request) error {
	var b dockerPlanBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Project == nil || strings.TrimSpace(*b.Project) == "" {
		return ErrInvalidInput("project", "Choose a Docker project.")
	}
	p, err := s.backend.DockerPlan(r.Context(), *b.Project)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, p)
	return nil
}

type dockerGitHubBody struct {
	Repo   *string `json:"repo"`
	Branch *string `json:"branch"`
	Commit *string `json:"commit"`
}

func (s *Server) dockerGitHub(w http.ResponseWriter, r *http.Request) error {
	var b dockerGitHubBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	var fe fieldErrors
	repo := ""
	if b.Repo != nil {
		repo = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(*b.Repo), "https://github.com/"), ".git")
	}
	if !repoNameRE.MatchString(repo) {
		fe.add("repo", "Enter the repo as owner/name, like acme/shop.")
	}
	branch, commit := "", ""
	if b.Branch != nil && *b.Branch != "" {
		if !validBranch(*b.Branch) {
			fe.add("branch", "That isn't a valid branch name.")
		}
		branch = *b.Branch
	}
	if b.Commit != nil && *b.Commit != "" {
		if !commitRE.MatchString(*b.Commit) {
			fe.add("commit", "That isn't a commit.")
		}
		commit = *b.Commit
	}
	if e := fe.err(); e != nil {
		return e
	}
	a, err := s.backend.DockerGitHub(r.Context(), repo, branch, commit)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, a)
	return nil
}

var commitRE = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

type importBody struct {
	// Kind is "docker" (the default) or "iis".
	Kind *string `json:"kind"`
	// Site is the IIS site (kind "iis").
	Site *string `json:"site"`
	// ImportEnvFiles (kind "iis") adds the folder's .env files' values.
	ImportEnvFiles  *bool              `json:"importEnvFiles"`
	Project         *string            `json:"project"`
	Source          *string            `json:"source"`
	Fingerprint     *string            `json:"fingerprint"`
	Name            *string            `json:"name"`
	Repo            *string            `json:"repo"`
	Branch          *string            `json:"branch"`
	TagPattern      *string            `json:"tagPattern"`
	Volumes         map[string]bool    `json:"volumes"`
	WithoutDatabase *bool              `json:"withoutDatabase"`
	EmptyDatabase   *bool              `json:"emptyDatabase"`
	Domains         Optional[[]string] `json:"domains"`
	NotNeeded       []string           `json:"notNeeded"`
}

var repoNameRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)

func (s *Server) startImport(w http.ResponseWriter, r *http.Request) error {
	var b importBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if b.Kind != nil && *b.Kind != "" && *b.Kind != "docker" {
		if *b.Kind != "iis" {
			return ErrInvalidInput("kind", "Choose docker or iis.")
		}
		return s.startIISImport(w, r, b)
	}
	var fe fieldErrors
	req := ImportRequest{Volumes: b.Volumes}
	ids, e := requirementIDs(b.NotNeeded)
	if e != nil {
		return e
	}
	req.NotNeeded = ids
	if b.Project == nil || strings.TrimSpace(*b.Project) == "" {
		fe.add("project", "Choose a Docker project.")
	} else {
		req.Project = *b.Project
	}
	if b.Fingerprint == nil || *b.Fingerprint == "" {
		fe.add("fingerprint", "Review the Docker project first.")
	} else {
		req.Fingerprint = *b.Fingerprint
	}
	if b.Name == nil || !validSiteName(*b.Name) {
		n := ""
		if b.Name != nil {
			n = *b.Name
		}
		fe.add("name", siteNameMessage(n))
	} else {
		req.Name = *b.Name
	}
	if b.Source != nil && *b.Source != "" {
		if *b.Source != "github" && *b.Source != "folder" {
			fe.add("source", "Choose GitHub or the folder as the source.")
		}
		req.Source = *b.Source
	}
	if b.Repo != nil && *b.Repo != "" {
		repo := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(*b.Repo), "https://github.com/"), ".git")
		if !repoNameRE.MatchString(repo) {
			fe.add("repo", "Enter the repo as owner/name, like acme/shop.")
		}
		req.Repo = repo
	}
	if b.Branch != nil && *b.Branch != "" {
		if !validBranch(*b.Branch) {
			fe.add("branch", "That isn't a valid branch name.")
		}
		req.Branch = *b.Branch
	}
	if b.TagPattern != nil && strings.TrimSpace(*b.TagPattern) != "" {
		tp := strings.TrimSpace(*b.TagPattern)
		if !tagPatternRE.MatchString(tp) {
			fe.add("tagPattern", "Enter a tag pattern such as v* or release-*.")
		}
		req.TagPattern = tp
	}
	if b.WithoutDatabase != nil {
		req.WithoutDatabase = *b.WithoutDatabase
	}
	if b.EmptyDatabase != nil {
		req.EmptyDatabase = *b.EmptyDatabase
	}
	if b.Domains.Set {
		var ds []string
		if !b.Domains.Null {
			ds = validateDomains(b.Domains.Value, &fe)
		}
		if ds == nil {
			ds = []string{}
		}
		req.Domains = &ds
	}
	if e := fe.err(); e != nil {
		return e
	}
	imp, err := s.backend.StartImport(r.Context(), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, imp.normalized())
	return nil
}

type importsResponse struct {
	Imports []Import `json:"imports"`
}

func (s *Server) listImports(w http.ResponseWriter, r *http.Request) error {
	list, err := s.backend.ListImports(r.Context())
	if err != nil {
		return err
	}
	out := importsResponse{Imports: make([]Import, 0, len(list))}
	for _, i := range list {
		out.Imports = append(out.Imports, i.normalized())
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) getImport(w http.ResponseWriter, r *http.Request, id string) error {
	imp, err := s.backend.GetImport(r.Context(), id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, imp.normalized())
	return nil
}

type confirmBody struct {
	Confirm *string `json:"confirm"`
}

// confirmed checks body's confirm against the import's site name.
func (s *Server) confirmed(w http.ResponseWriter, r *http.Request, id string) (string, error) {
	var b confirmBody
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return "", e
	}
	imp, err := s.backend.GetImport(r.Context(), id)
	if err != nil {
		return "", err
	}
	if b.Confirm == nil || *b.Confirm != imp.Site {
		return "", ErrInvalidInput("confirm", "Type the site's name to confirm.")
	}
	return *b.Confirm, nil
}

func (s *Server) switchOver(w http.ResponseWriter, r *http.Request, id string) error {
	confirm, err := s.confirmed(w, r, id)
	if err != nil {
		return err
	}
	imp, err := s.backend.SwitchOver(r.Context(), id, confirm)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, imp.normalized())
	return nil
}

func (s *Server) importAction(fn func(ImportsBackend, context.Context, string) (Import, error)) func(w http.ResponseWriter, r *http.Request, id string) error {
	return func(w http.ResponseWriter, r *http.Request, id string) error {
		var b struct{}
		if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
			return e
		}
		imp, err := fn(s.backend, r.Context(), id)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusAccepted, imp.normalized())
		return nil
	}
}

// checkImport is Check again: it answers when the checks are done (200).
func (s *Server) checkImport(w http.ResponseWriter, r *http.Request, id string) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	imp, err := s.backend.CheckImport(r.Context(), id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, imp.normalized())
	return nil
}

func (s *Server) doneWithDocker(w http.ResponseWriter, r *http.Request, id string) error {
	var b struct{}
	if e := decodeBody(w, r, s.opts.MaxBodyBytes, &b); e != nil {
		return e
	}
	if err := s.backend.DoneWithDocker(r.Context(), id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) removeImport(w http.ResponseWriter, r *http.Request, id string) error {
	confirm, err := s.confirmed(w, r, id)
	if err != nil {
		return err
	}
	if err := s.backend.RemoveImport(r.Context(), id, confirm); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
