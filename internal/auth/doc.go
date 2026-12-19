// Package auth is the admin UI's single-user authentication: first-run
// detection, the admin password, server-side sessions and login throttling
// (SPEC section 11, "Security"; docs/api.md section 1, "Session and CSRF").
//
// Password: hashed with argon2id (64 MiB, 3 passes, 2 lanes, 16-byte salt,
// 32-byte key) and stored as a PHC-style string under the setting
// [SettingPassword]. While that setting is absent the service is in first-run
// mode: [Service.SetupRequired] is true and only [Service.Setup] can set a
// password. Deleting the setting (for example from a future
// "reset-password" command) re-opens first-run setup. Hashing is limited to
// two concurrent computations so a burst of logins cannot exhaust memory.
//
// Sessions: a session token is 32 random bytes, base64url-encoded, and is
// only ever handed to the client. The server keeps sessions keyed by the
// SHA-256 of the token, in memory and persisted under settings named
// "auth.session.<hex hash>" so they survive a service restart. A session
// expires after [Options.IdleTimeout] without use (default 7 days, sliding)
// and in any case [Options.AbsoluteTimeout] after creation (default 30
// days). Logout deletes the session. A password change deletes every other
// session in the same transaction as the password update. Last-use times are
// written to the store at most once a minute.
//
// Throttling: failed password checks are counted per client key (the API
// passes the remote IP). [Options.MaxFailures] failures (default 5) inside
// [Options.FailureWindow] (default 5 minutes) block further attempts from
// that client until the oldest failure leaves the window, so a lock-out
// always ends by itself, and a remote client cannot lock out the loopback
// user. While blocked, no password is checked at all.
//
// Exported surface: [New], [Options], [Service] (SetupRequired, Setup,
// Login, LoginReplacing, Authenticate, Valid, Logout, ChangePassword, RevokeAll),
// [SettingsStore], [ValidatePassword], [MinPasswordLen], [MaxPasswordLen],
// the errors [ErrSetupDone], [ErrSetupRequired], [ErrWrongPassword],
// [ErrInvalidPassword], [ErrSessionEnded], and the types [PasswordError] and
// [ThrottledError].
package auth
