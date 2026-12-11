//go:build windows

package app

import (
	"context"
	"errors"
	"net/http"

	"nextserver/internal/api"
	"nextserver/internal/updater"
)

func updateOut(s updater.Status) api.UpdateStatus {
	out := api.UpdateStatus{
		CurrentVersion: s.CurrentVersion,
		Repo:           strPtr(s.Repo),
		State:          s.State,
		CheckedAt:      api.T(s.CheckedAt),
		Error:          strPtr(s.Error),
		CanInstall:     s.CanInstall,
	}
	if s.Latest != nil {
		out.Latest = &api.UpdateRelease{
			Version:     s.Latest.Version,
			Tag:         s.Latest.Tag,
			ReleaseURL:  s.Latest.ReleaseURL,
			PublishedAt: api.T(s.Latest.PublishedAt),
			Notes:       strPtr(s.Latest.Notes),
			SizeBytes:   s.Latest.SizeBytes,
			HasBinary:   s.Latest.AssetURL != "" && s.Latest.ChecksumsURL != "",
		}
	}
	if s.Progress != nil {
		p := &api.UpdateProgress{Step: s.Progress.Step}
		if s.Progress.ReceivedBytes >= 0 && s.Progress.Step == "download" {
			r := s.Progress.ReceivedBytes
			p.ReceivedBytes = &r
		}
		if s.Progress.TotalBytes > 0 {
			t := s.Progress.TotalBytes
			p.TotalBytes = &t
		}
		out.Progress = p
	}
	return out
}

func updateErr(err error) error {
	var ue *updater.Error
	if errors.As(err, &ue) {
		if ue.Kind == updater.KindInvalidState {
			return api.NewError(http.StatusConflict, api.CodeInvalidState, ue.Message)
		}
		return api.NewError(http.StatusBadGateway, "update_error", ue.Message)
	}
	return errOut(err)
}

func (b *backend) UpdateStatus(context.Context) (api.UpdateStatus, error) {
	return updateOut(b.a.upd.Status()), nil
}

func (b *backend) CheckUpdate(ctx context.Context) (api.UpdateStatus, error) {
	st, err := b.a.upd.Check(ctx)
	if err != nil {
		return api.UpdateStatus{}, updateErr(err)
	}
	return updateOut(st), nil
}

func (b *backend) InstallUpdate(ctx context.Context) (api.UpdateStatus, error) {
	st, err := b.a.upd.Install(ctx)
	if err != nil {
		return api.UpdateStatus{}, updateErr(err)
	}
	return updateOut(st), nil
}
