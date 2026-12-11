package api

import (
	"errors"
	"net/http"
)

// Error codes (docs/api.md 1, "Errors"). CodeBadHost is an addition: it is
// only ever seen by requests that fail the Host check, never by the UI.
const (
	CodeInvalidInput     = "invalid_input"
	CodeBadRequest       = "bad_request"
	CodeUnauthenticated  = "unauthenticated"
	CodeWrongPassword    = "wrong_password"
	CodeCSRFFailed       = "csrf_failed"
	CodeNotFound         = "not_found"
	CodeSetupDone        = "setup_done"
	CodeNameTaken        = "name_taken"
	CodeDomainTaken      = "domain_taken"
	CodeInvalidState     = "invalid_state"
	CodeDeployInProgress = "deploy_in_progress"
	CodeNoRelease        = "no_release"
	CodePortInUse        = "port_in_use"
	CodeSourceProblem    = "source_problem"
	CodeTooManyAttempts  = "too_many_attempts"
	CodeInternal         = "internal"
	// CodeVariableExists: the site already has its own value for the
	// variable a new database would set (docs/api.md 10.2).
	CodeVariableExists   = "variable_exists"
	CodeBadHost          = "bad_host"
	CodeMethodNotAllowed = "method_not_allowed"
)

// Error is an API error: HTTP status, stable code, one plain sentence, and
// optional per-field sentences. The Backend returns these for every
// outcome the contract names.
type Error struct {
	Status  int
	Code    string
	Message string
	Fields  map[string]string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// NewError builds an *Error.
func NewError(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

// WithField returns a copy of e with one more field message.
func (e *Error) WithField(path, message string) *Error {
	c := *e
	c.Fields = make(map[string]string, len(e.Fields)+1)
	for k, v := range e.Fields {
		c.Fields[k] = v
	}
	c.Fields[path] = message
	return &c
}

// Constructors for the codes a Backend returns.

// ErrNotFound: unknown site, deploy, release or variable.
func ErrNotFound(message string) *Error {
	return NewError(http.StatusNotFound, CodeNotFound, message)
}

// ErrSiteNotFound is the not_found error for a missing site.
func ErrSiteNotFound() *Error { return ErrNotFound("There's no site with that name.") }

// ErrInvalidInput: validation failed at field path.
func ErrInvalidInput(path, message string) *Error {
	return NewError(http.StatusBadRequest, CodeInvalidInput, message).WithField(path, message)
}

// ErrNameTaken: the site name is in use.
func ErrNameTaken() *Error {
	const m = "A site with this name already exists."
	return NewError(http.StatusConflict, CodeNameTaken, m).WithField("name", m)
}

// ErrDomainTaken: domain is used by another site.
func ErrDomainTaken(domain string) *Error {
	m := "The domain " + domain + " is already used by another site."
	return NewError(http.StatusConflict, CodeDomainTaken, m).WithField("domains", m)
}

// ErrInvalidState: the action is not valid in the site's state.
func ErrInvalidState(message string) *Error {
	return NewError(http.StatusConflict, CodeInvalidState, message)
}

// ErrDeployInProgress: a deploy is queued or running.
func ErrDeployInProgress() *Error {
	return NewError(http.StatusConflict, CodeDeployInProgress, "A deploy for this site is already in progress.")
}

// ErrNoRelease: the site has never deployed successfully.
func ErrNoRelease() *Error {
	return NewError(http.StatusConflict, CodeNoRelease, "This site has no working version yet. Deploy it first.")
}

// ErrPortInUse: a port is taken; field is "proxyPort" or "adminPort".
func ErrPortInUse(field string) *Error {
	const m = "Another program is already using this port."
	return NewError(http.StatusConflict, CodePortInUse, m).WithField(field, m)
}

// ErrSourceProblem: a blocking inspection problem; message comes from it.
func ErrSourceProblem(message string) *Error {
	return NewError(http.StatusUnprocessableEntity, CodeSourceProblem, message)
}

var (
	errUnauthenticated = NewError(http.StatusUnauthorized, CodeUnauthenticated, "Please sign in.")
	errWrongPassword   = NewError(http.StatusUnauthorized, CodeWrongPassword, "That password isn't right.")
	errCSRF            = NewError(http.StatusForbidden, CodeCSRFFailed, "This request could not be verified. Reload the page and try again.")
	errSetupDone       = NewError(http.StatusConflict, CodeSetupDone, "A password has already been set. Sign in instead.")
	errInternal        = NewError(http.StatusInternalServerError, CodeInternal, "Something went wrong. Details are in the service log.")
	errBadHost         = NewError(http.StatusMisdirectedRequest, CodeBadHost, "This address can't be used to reach NextServer.")
	errRouteNotFound   = NewError(http.StatusNotFound, CodeNotFound, "There's nothing here.")
	errMethod          = NewError(http.StatusMethodNotAllowed, CodeMethodNotAllowed, "This request method isn't supported here.")
	errShuttingDown    = NewError(http.StatusServiceUnavailable, CodeInternal, "NextServer is shutting down.")
)

func badRequest(message string) *Error {
	return NewError(http.StatusBadRequest, CodeBadRequest, message)
}

// asError extracts an *Error from err.
func asError(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

// fieldErrors collects validation messages; the first message becomes the
// error's message.
type fieldErrors struct {
	first  string
	fields map[string]string
}

func (f *fieldErrors) add(path, message string) {
	if f.fields == nil {
		f.fields = map[string]string{}
	}
	if _, dup := f.fields[path]; dup {
		return
	}
	if f.first == "" {
		f.first = message
	}
	f.fields[path] = message
}

func (f *fieldErrors) err() *Error {
	if f.fields == nil {
		return nil
	}
	return &Error{Status: http.StatusBadRequest, Code: CodeInvalidInput, Message: f.first, Fields: f.fields}
}
