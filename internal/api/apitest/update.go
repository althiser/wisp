package apitest

import (
	"context"

	"wisp/internal/api"
)

func (f *Fake) UpdateStatus(context.Context) (api.UpdateStatus, error) {
	return api.UpdateStatus{
		CurrentVersion: "0.5.3",
		State:          "idle",
		CanInstall:     false,
	}, nil
}

func (f *Fake) CheckUpdate(context.Context) (api.UpdateStatus, error) {
	return api.UpdateStatus{
		CurrentVersion: "0.5.3",
		State:          "up_to_date",
		CanInstall:     false,
	}, nil
}

func (f *Fake) InstallUpdate(context.Context) (api.UpdateStatus, error) {
	return api.UpdateStatus{}, api.NewError(409, api.CodeInvalidState, "WISP is already up to date.")
}
