//go:build windows

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/postgres"
)

// api.DatabaseElsewhereBackend: copy from a live Postgres server or restore
// from a dump file (SPEC section 24).

var _ api.DatabaseElsewhereBackend = (*backend)(nil)

func elsewhereErr(err error) error {
	if err == nil {
		return nil
	}
	var pe *postgres.Error
	if errors.As(err, &pe) {
		return pgErr(err)
	}
	return &api.Error{Status: http.StatusBadRequest, Code: api.CodeInvalidInput, Message: err.Error()}
}

func (b *backend) resolveSiteRemoteURL(ctx context.Context, siteName, envKey string) (string, string) {
	if siteName == "" {
		return "", envKey
	}
	keys := []string{envKey}
	if envKey == "" {
		keys = []string{postgres.DefaultEnvKey, "POSTGRES_URL", "PG_URL"}
	}
	for _, k := range keys {
		if k == "" {
			continue
		}
		if v, ok, err := (siteEnv{b.e}).GetVar(ctx, siteName, k); err == nil && ok && strings.HasPrefix(strings.ToLower(strings.TrimSpace(v)), "postgres") {
			return strings.TrimSpace(v), k
		}
	}
	return "", envKey
}

func (b *backend) InspectRemoteDatabase(ctx context.Context, remoteURL, siteName string, targetMajor int) (postgres.RemoteInspect, error) {
	if strings.TrimSpace(remoteURL) == "" && siteName != "" {
		remoteURL, _ = b.resolveSiteRemoteURL(ctx, siteName, "")
	}
	out, err := b.a.pg.InspectRemoteDatabase(ctx, remoteURL, targetMajor)
	if err != nil {
		return postgres.RemoteInspect{}, elsewhereErr(err)
	}
	return out, nil
}

func (b *backend) CopyFromRemote(ctx context.Context, req postgres.CopyRemoteRequest) (postgres.ElsewhereResult, error) {
	if strings.TrimSpace(req.RemoteURL) == "" && req.SiteName != "" {
		u, key := b.resolveSiteRemoteURL(ctx, req.SiteName, req.EnvKey)
		req.RemoteURL = u
		if req.EnvKey == "" {
			req.EnvKey = key
		}
	}
	out, err := b.a.pg.CopyFromRemote(ctx, req)
	if err != nil {
		return postgres.ElsewhereResult{}, elsewhereErr(err)
	}
	return out, nil
}

func (b *backend) SaveUploadedDump(ctx context.Context, filename string, r io.Reader) (api.UploadedDump, error) {
	dir := filepath.Join(b.a.layout.BackupsDir(), "uploads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return api.UploadedDump{}, err
	}
	base := filepath.Base(strings.ReplaceAll(filename, "\\", "/"))
	if base == "" || base == "." || base == "/" {
		base = "upload.dump"
	}
	// Strip unsafe path characters
	clean := strings.Map(func(c rune) rune {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			return c
		}
		return '_'
	}, base)
	dst := filepath.Join(dir, fmt.Sprintf("%s-%s", time.Now().Format("20060102-150405"), clean))
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return api.UploadedDump{}, err
	}
	n, copyErr := io.Copy(f, r)
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(dst)
		return api.UploadedDump{}, copyErr
	}
	if closeErr != nil {
		os.Remove(dst)
		return api.UploadedDump{}, closeErr
	}
	return api.UploadedDump{Path: dst, Name: base, SizeBytes: n}, nil
}

func (b *backend) InspectDumpFile(ctx context.Context, path string, targetMajor int) (postgres.FileInspect, error) {
	out, err := b.a.pg.InspectDumpFile(ctx, path, targetMajor)
	if err != nil {
		return postgres.FileInspect{}, elsewhereErr(err)
	}
	return out, nil
}

func (b *backend) RestoreFromFile(ctx context.Context, req postgres.RestoreFileRequest) (postgres.ElsewhereResult, error) {
	out, err := b.a.pg.RestoreFromFile(ctx, req)
	if err != nil {
		return postgres.ElsewhereResult{}, elsewhereErr(err)
	}
	return out, nil
}

func (b *backend) SitePreviousDatabase(ctx context.Context, site string) (postgres.PreviousAddress, error) {
	out, err := b.a.pg.PreviousAddress(ctx, site)
	if err != nil {
		return postgres.PreviousAddress{}, pgErr(err)
	}
	return out, nil
}

func (b *backend) SwitchBackPreviousDatabase(ctx context.Context, site string) error {
	return pgErr(b.a.pg.SwitchBackPreviousAddress(ctx, site))
}

func (b *backend) ForgetPreviousDatabase(ctx context.Context, site string) error {
	return pgErr(b.a.pg.ForgetPreviousAddress(ctx, site))
}
