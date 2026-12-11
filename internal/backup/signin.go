package backup

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"nextserver/internal/store"
)

// Network sign-ins: one per server, because Windows allows one username per
// server in a logon session (spike S7, error 1219). The username is kept as
// it is; the password is sealed with the secrets box, bound to the server
// name, and only ever leaves the store to go to WNetAddConnection2.

const signinPrefix = "backups.signin."

func signinAAD(server string) []byte { return []byte("backups/signin/" + server) }

type storedSignin struct {
	Username string `json:"username"`
	Password string `json:"password"` // base64 of the sealed password
}

// Signin is a saved sign-in as the API shows it: never the password.
type Signin struct {
	Server   string
	Username string
}

// CheckSignin returns field errors for a sign-in ("server", "username",
// "password") or nil.
func CheckSignin(server, username, password string) map[string]string {
	bad := map[string]string{}
	if msg := CheckServer(server); msg != "" {
		bad["server"] = msg
	}
	switch {
	case strings.TrimSpace(username) == "":
		bad["username"] = "Enter the username."
	case len(username) > 256 || strings.IndexFunc(username, unicode.IsControl) >= 0:
		bad["username"] = "Use a shorter username without special characters."
	}
	switch {
	case password == "":
		bad["password"] = "Enter the password."
	case len(password) > 256 || strings.ContainsRune(password, 0):
		bad["password"] = "Use a password of at most 256 characters."
	}
	if len(bad) == 0 {
		return nil
	}
	return bad
}

// SaveSignin stores the sign-in for server (replacing an earlier one).
func (m *Manager) SaveSignin(ctx context.Context, server, username, password string) (Signin, error) {
	server = strings.ToLower(strings.TrimSpace(server))
	username = strings.TrimSpace(username)
	if bad := CheckSignin(server, username, password); bad != nil {
		return Signin{}, invalidInput(bad)
	}
	sealed, err := m.o.Secrets.Seal([]byte(password), signinAAD(server))
	if err != nil {
		return Signin{}, err
	}
	b, _ := json.Marshal(storedSignin{Username: username, Password: base64.StdEncoding.EncodeToString(sealed)})
	if err := m.o.Store.SetSetting(ctx, signinPrefix+server, string(b)); err != nil {
		return Signin{}, err
	}
	m.log.Info("network sign-in saved", "server", server)
	m.publishAll(ctx)
	return Signin{Server: server, Username: username}, nil
}

// DeleteSignin forgets the sign-in for server.
func (m *Manager) DeleteSignin(ctx context.Context, server string) error {
	server = strings.ToLower(strings.TrimSpace(server))
	if _, ok, err := m.signin(ctx, server); err != nil {
		return err
	} else if !ok {
		return &Error{Kind: KindNotFound, Message: "There's no saved sign-in for that server."}
	}
	if err := m.o.Store.DeleteSetting(ctx, signinPrefix+server); err != nil {
		return err
	}
	m.publishAll(ctx)
	return nil
}

// Signins lists the saved sign-ins by server.
func (m *Manager) Signins(ctx context.Context) ([]Signin, error) {
	all, err := m.o.Store.ListSettings(ctx)
	if err != nil {
		return nil, err
	}
	out := []Signin{}
	for k, v := range all {
		server, ok := strings.CutPrefix(k, signinPrefix)
		if !ok {
			continue
		}
		var s storedSignin
		if json.Unmarshal([]byte(v), &s) == nil {
			out = append(out, Signin{Server: server, Username: s.Username})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Server < out[j].Server })
	return out, nil
}

// signin returns the stored username for server and whether there is one.
func (m *Manager) signin(ctx context.Context, server string) (string, bool, error) {
	v, err := m.o.Store.GetSetting(ctx, signinPrefix+server)
	if errors.Is(err, store.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var s storedSignin
	if err := json.Unmarshal([]byte(v), &s); err != nil {
		return "", false, fmt.Errorf("read the sign-in for %s: %w", server, err)
	}
	return s.Username, true, nil
}

// credentials opens the stored sign-in for server.
func (m *Manager) credentials(ctx context.Context, server string) (user, password string, ok bool, err error) {
	v, err := m.o.Store.GetSetting(ctx, signinPrefix+server)
	if errors.Is(err, store.ErrNotFound) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	var s storedSignin
	if err := json.Unmarshal([]byte(v), &s); err != nil {
		return "", "", false, fmt.Errorf("read the sign-in for %s: %w", server, err)
	}
	ct, err := base64.StdEncoding.DecodeString(s.Password)
	if err != nil {
		return "", "", false, fmt.Errorf("read the sign-in for %s: %w", server, err)
	}
	pt, err := m.o.Secrets.Open(ct, signinAAD(server))
	if err != nil {
		return "", "", false, fmt.Errorf("read the sign-in for %s: %w", server, err)
	}
	return s.Username, string(pt), true, nil
}

// SigninSecret is a saved network sign-in with its password (secrets
// export). Never log it.
type SigninSecret struct {
	Server, Username, Password string
}

// ExportSignins returns every saved network sign-in with its password.
func (m *Manager) ExportSignins(ctx context.Context) ([]SigninSecret, error) {
	list, err := m.Signins(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SigninSecret, 0, len(list))
	for _, s := range list {
		u, p, ok, err := m.credentials(ctx, s.Server)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, SigninSecret{Server: s.Server, Username: u, Password: p})
		}
	}
	return out, nil
}
