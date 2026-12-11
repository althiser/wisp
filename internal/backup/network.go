package backup

import (
	"errors"
	"fmt"
	"syscall"
)

// Connector makes a network share usable by this process (the service's
// logon session) with a stored sign-in. The real one (WNet) is in
// network_windows.go; tests use fakes.
type Connector interface {
	// Connect connects share (\\server\share) as user and returns the
	// function that disconnects it again. If this session already has a
	// working connection to share, it is used as it is and disconnect does
	// nothing (it belongs to someone else). One attempt only: a wrong
	// password is never retried (the account could be locked).
	Connect(share, user, password string) (disconnect func() error, err error)
}

// NetError is a failed network operation: the Windows error code and, for
// ERROR_EXTENDED_ERROR, the provider's text.
type NetError struct {
	Op   string
	Code uint32
	Text string
}

func (e *NetError) Error() string {
	if e.Text != "" {
		return fmt.Sprintf("%s: %s (%d)", e.Op, e.Text, e.Code)
	}
	return fmt.Sprintf("%s: %v", e.Op, syscall.Errno(e.Code))
}

// Windows error codes the messages below know about (spike S7).
const (
	errFileNotFound      = 2
	errPathNotFound      = 3
	errAccessDenied      = 5
	errNotReady          = 21
	errHandleDiskFull    = 39
	errBadNetpath        = 53
	errNetworkBusy       = 54
	errBadNetName        = 67
	errInvalidPassword   = 86
	errDiskFull          = 112
	errInvalidName       = 123
	errNoNetOrBadPath    = 1203
	errExtended          = 1208
	errSessionConflict   = 1219
	errNoNetwork         = 1222
	errNoLogonServers    = 1311
	errLogonFailure      = 1326
	errAccountRestrict   = 1327
	errPasswordExpired   = 1330
	errAccountDisabled   = 1331
	errAccountLocked     = 1909
	errBadUsername       = 2202
	errGuestLogonBlocked = 1272
	errBadDevice         = 1200
	errNotConnected      = 2250
)

// Problem codes of a run or a destination test (docs/api.md 10.3).
const (
	CodeServerOff      = "server_off"
	// CodePackMissing: the backup's database needs an extension pack that
	// can't be installed on the target server (SPEC section 22).
	CodePackMissing = "pack_missing"
	CodeDumpFailed     = "dump_failed"
	CodeCheckFailed    = "check_failed"
	CodeNotFound       = "not_found"
	CodeSignInMissing  = "sign_in_missing"
	CodeSignInRefused  = "sign_in_refused"
	CodeSignInConflict = "sign_in_conflict"
	CodeNoPermission   = "no_permission"
	CodeDiskFull       = "disk_full"
	CodeCopyFailed     = "copy_failed"
	CodeNetwork        = "network_failed"
	CodeInterrupted    = "interrupted"
	CodeNoDatabase     = "no_database"
	CodeStopFailed     = "site_stop_failed"
	CodeSafetyFailed   = "safety_backup_failed"
	CodeRestoreFailed  = "restore_failed"
	CodeBadFile        = "file_not_usable"
	CodeRedisFailed    = "redis_failed"
	CodePackFailed     = "pack_failed"
	CodeSiteBusy       = "site_busy"
	CodePasswordNeeded = "password_needed"
	CodeWrongPassword  = "wrong_password"
)

// Problem is a failure as the user sees it: a code and one plain sentence.
type Problem struct {
	Code    string
	Message string
}

func (p *Problem) Error() string { return p.Code + ": " + p.Message }

func problem(code, msg string) *Problem { return &Problem{Code: code, Message: msg} }

// errnoOf digs the Windows error code out of err (0 if none).
func errnoOf(err error) uint32 {
	var ne *NetError
	if errors.As(err, &ne) {
		return ne.Code
	}
	var en syscall.Errno
	if errors.As(err, &en) {
		return uint32(en)
	}
	return 0
}

// connectProblem explains a failed sign-in to server.
func connectProblem(err error, server string) *Problem {
	code := errnoOf(err)
	switch code {
	case errBadNetpath, errNoNetOrBadPath, errNetworkBusy:
		return problem(CodeNotFound, "Server "+server+" wasn't found. Check the name, that it's switched on, and that file sharing is on.")
	case errBadNetName:
		return problem(CodeNotFound, "Server "+server+" was found, but it has no shared folder with that name.")
	case errInvalidPassword:
		return problem(CodeSignInRefused, "The password for "+server+" is wrong. Repeated tries may lock the account.")
	case errLogonFailure:
		return problem(CodeSignInRefused, "Unknown username or wrong password for "+server+". For a PC, try SERVER\\username. Repeated tries may lock the account.")
	case errAccountLocked:
		return problem(CodeSignInRefused, "The account for "+server+" is locked.")
	case errPasswordExpired:
		return problem(CodeSignInRefused, "The password for "+server+" has expired. Change it on the server, then save the new one here.")
	case errAccountDisabled:
		return problem(CodeSignInRefused, "The account for "+server+" is turned off.")
	case errAccountRestrict, errNoLogonServers:
		return problem(CodeSignInRefused, server+" refused the sign-in for this account.")
	case errBadUsername:
		return problem(CodeSignInRefused, "The username isn't in a valid form. Use username or SERVER\\username.")
	case errGuestLogonBlocked:
		return problem(CodeSignInRefused, server+" only offers guest access, which Windows blocks. Make a user account on the server.")
	case errAccessDenied:
		return problem(CodeSignInRefused, "Signed in, but this account may not use that shared folder on "+server+".")
	case errSessionConflict:
		return problem(CodeSignInConflict, "This PC is already connected to "+server+" with a different username, and Windows allows only one per server. Use the same username for every folder on this server.")
	case errNoNetwork:
		return problem(CodeNotFound, "The network isn't available on this PC.")
	}
	var ne *NetError
	if errors.As(err, &ne) && ne.Text != "" {
		return problem(CodeNetwork, server+" couldn't be reached: "+ne.Text)
	}
	return problem(CodeNetwork, server+" couldn't be reached.")
}

// writeProblem explains a failed write at dest (a folder).
func writeProblem(err error, dest string) *Problem {
	switch errnoOf(err) {
	case errAccessDenied:
		return problem(CodeNoPermission, "NextServer isn't allowed to write to "+dest+".")
	case errDiskFull, errHandleDiskFull:
		return problem(CodeDiskFull, "There isn't enough free space in "+dest+".")
	case errPathNotFound, errFileNotFound, errBadNetpath, errBadNetName, errNotReady, errInvalidName, errBadDevice:
		return problem(CodeNotFound, "NextServer can't find "+dest+".")
	}
	if errors.Is(err, errMismatch) {
		return problem(CodeCopyFailed, "The copy in "+dest+" didn't match the original, so it was removed.")
	}
	return problem(CodeCopyFailed, "Writing to "+dest+" failed.")
}
