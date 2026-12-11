package docker

import (
	"errors"
	"fmt"
	"strings"
)

// Kind classifies an [Error] so callers can react and the UI can say one
// plain sentence ([Explain]).
type Kind string

// Error kinds.
const (
	// KindNotRunning: no engine pipe exists. Docker Desktop is not running
	// (it runs only while a user is signed in to Windows).
	KindNotRunning Kind = "not_running"
	// KindNotAnswering: the pipe exists but the engine did not answer within
	// the deadline, the pipe was busy, or the connection dropped. Docker may
	// still be starting.
	KindNotAnswering Kind = "not_answering"
	// KindAccessDenied: the pipe's ACL refused this account.
	KindAccessDenied Kind = "access_denied"
	// KindEngine: the engine answered with an error status. Status and
	// Message (Docker's own "message", possibly empty) say which.
	KindEngine Kind = "engine_error"
	// KindNotFound: the container, image, exec or path does not exist (any
	// more). Subject says which.
	KindNotFound Kind = "not_found"
	// KindContainerStopped: a command cannot run in a container that is not
	// running.
	KindContainerStopped Kind = "container_stopped"
	// KindTooOld: the engine's API is older than [MinAPIVersion].
	KindTooOld Kind = "too_old"
	// KindInterrupted: a stream (exec output or archive) stopped partway:
	// no data for the idle timeout, or the connection ended early.
	KindInterrupted Kind = "interrupted"
	// KindCanceled: the caller's context was cancelled.
	KindCanceled Kind = "canceled"
)

// Error is a failed engine call. It never contains an exec's environment
// (where passwords travel) or a stream's data.
type Error struct {
	Kind Kind
	// Op is what was being done, such as "list containers".
	Op string
	// Subject is what was missing for KindNotFound: "container", "image",
	// "exec" or "path".
	Subject string
	// Status is the HTTP status for KindEngine, KindNotFound and
	// KindContainerStopped when the engine answered (0 otherwise).
	Status int
	// Message is Docker's own error message, if it gave one.
	Message string
	// APIVersion is the engine's API version for KindTooOld.
	APIVersion string
	// Err is the underlying error, if any.
	Err error
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("docker")
	if e.Op != "" {
		b.WriteString(": " + e.Op)
	}
	b.WriteString(": " + string(e.Kind))
	if e.Status != 0 {
		fmt.Fprintf(&b, " (HTTP %d)", e.Status)
	}
	switch {
	case e.Message != "":
		b.WriteString(": " + e.Message)
	case e.Err != nil:
		b.WriteString(": " + e.Err.Error())
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.Err }

// KindOf returns the Kind of err if it is (or wraps) an *Error, else "".
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return ""
}

// Explain turns an error from this package into one plain sentence for the
// UI. It returns "" for nil.
func Explain(err error) string {
	if err == nil {
		return ""
	}
	var e *Error
	if !errors.As(err, &e) {
		return "Something went wrong talking to Docker: " + err.Error()
	}
	switch e.Kind {
	case KindNotRunning:
		return "Docker isn't running on this PC. Start Docker Desktop (it runs only while someone is signed in to Windows) and try again."
	case KindNotAnswering:
		return "Docker didn't answer. It may still be starting; try again in a minute."
	case KindAccessDenied:
		return "NextServer isn't allowed to use Docker on this PC (Windows denied access to Docker's engine pipe)."
	case KindEngine:
		if e.Message != "" {
			return "Docker refused the request: " + sentence(e.Message)
		}
		if e.Status != 0 {
			return fmt.Sprintf("Docker answered with an error (HTTP %d) and gave no reason. Restarting Docker Desktop may help.", e.Status)
		}
		return "Docker answered with something NextServer couldn't read. Restarting Docker Desktop may help."
	case KindNotFound:
		switch e.Subject {
		case "path":
			return "That folder or file does not exist inside the container."
		case "image":
			return "Docker no longer has that image."
		case "exec":
			return "Docker lost track of the command it was running. Try again."
		default:
			return "Docker no longer has that container; it may have been removed or recreated."
		}
	case KindContainerStopped:
		return "The container is stopped, so NextServer can't read from it. Start it in Docker Desktop and try again."
	case KindTooOld:
		return fmt.Sprintf("Docker is too old for NextServer (its engine API is %s; %s or newer is needed). Update Docker Desktop.", e.APIVersion, MinAPIVersion)
	case KindInterrupted:
		return "Docker stopped sending data partway through. Try again; if it keeps happening, restart Docker Desktop."
	case KindCanceled:
		return "The request to Docker was cancelled."
	}
	return "Something went wrong talking to Docker: " + e.Error()
}

// sentence ends s with a full stop unless it already ends with punctuation.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") || strings.HasSuffix(s, "?") {
		return s
	}
	return s + "."
}

// statusError is a non-success HTTP answer before classification.
type statusError struct {
	Status  int
	Message string
}

func (s *statusError) Error() string {
	if s.Message == "" {
		return fmt.Sprintf("HTTP %d with no message", s.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", s.Status, s.Message)
}

// fromStatus classifies an engine answer with an error status.
func fromStatus(op string, s *statusError) *Error {
	e := &Error{Kind: KindEngine, Op: op, Status: s.Status, Message: s.Message}
	low := strings.ToLower(s.Message)
	switch {
	case s.Status == 404:
		e.Kind = KindNotFound
		switch {
		case strings.Contains(low, "no such image"):
			e.Subject = "image"
		case strings.Contains(low, "no such exec"):
			e.Subject = "exec"
		case strings.Contains(low, "no such container"):
			e.Subject = "container"
		case strings.Contains(low, "could not find the file"), strings.Contains(low, "no such file"):
			e.Subject = "path"
		default:
			e.Subject = "container"
		}
	case s.Status == 409 && (strings.Contains(low, "is not running") || strings.Contains(low, "is paused") || strings.Contains(low, "is restarting")):
		e.Kind = KindContainerStopped
	}
	return e
}
