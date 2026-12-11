//go:build windows

package app

import (
	"context"
	"os"
	"sort"

	"nextserver/internal/api"
	"nextserver/internal/engine"
	"nextserver/internal/postgres"
	"nextserver/internal/requirements"
)

// What an app needs (docs/api.md 5.9): the engine's side, and what the
// checks ask this server (the managed Postgres, the machine PATH, winget).

func (a *App) requirementsDeps() engine.RequirementsDeps {
	return engine.RequirementsDeps{
		Postgres: func() (bool, int, int, []string) {
			if a.pg == nil {
				return false, postgres.ManagedMajor(), 0, nil
			}
			st := a.pg.Status()
			on := st.State != "" && st.State != postgres.StateOff
			return on, postgres.ManagedMajor(), st.Port, a.pg.AvailableExtensions()
		},
		Packs:       postgres.PackFinder{},
		MachinePath: func() string { return machineEnv()["PATH"] },
		Winget: func() (string, []string, error) {
			env := machineEnv()
			exe, err := requirements.FindWinget(env["PATH"], os.Getenv("ProgramFiles"))
			if err != nil {
				return "", nil, err
			}
			root := env["SYSTEMROOT"]
			if root == "" {
				root = systemRoot()
			}
			out := make([]string, 0, len(env)+1)
			for k, v := range env {
				if k != "SYSTEMROOT" {
					out = append(out, k+"="+v)
				}
			}
			out = append(out, "SystemRoot="+root)
			sort.Strings(out)
			return exe, out, nil
		},
	}
}

func requirementsOut(v engine.RequirementsView) api.Requirements {
	out := api.Requirements{Requirements: v.Requirements, Open: v.Open, Blocking: v.Blocking, Installs: installsOut(v.Installs)}
	if out.Requirements == nil {
		out.Requirements = []requirements.Line{}
	}
	return out
}

func installOut(x engine.RequirementInstall) api.RequirementInstall {
	out := api.RequirementInstall{WingetID: x.WingetID, Title: x.Title, Command: x.Command, State: x.State, Output: x.Output,
		ExitCode: x.ExitCode, StartedAt: api.T(x.StartedAt.Time), FinishedAt: api.T(x.FinishedAt.Time)}
	if x.Message != "" {
		m := x.Message
		out.Message = &m
	}
	return out
}

func installsOut(xs []engine.RequirementInstall) []api.RequirementInstall {
	out := make([]api.RequirementInstall, 0, len(xs))
	for _, x := range xs {
		out = append(out, installOut(x))
	}
	return out
}

func (b *backend) SiteRequirements(ctx context.Context, site string) (api.Requirements, error) {
	v, err := b.e.SiteRequirements(ctx, site)
	if err != nil {
		return api.Requirements{}, errOut(err)
	}
	return requirementsOut(v), nil
}

func (b *backend) CheckRequirements(ctx context.Context, site string) (api.Requirements, error) {
	v, err := b.e.CheckSiteRequirements(ctx, site)
	if err != nil {
		return api.Requirements{}, errOut(err)
	}
	return requirementsOut(v), nil
}

func (b *backend) SetRequirementNotNeeded(ctx context.Context, site, id string, notNeeded bool) (api.Requirements, error) {
	v, err := b.e.SetRequirementNotNeeded(ctx, site, id, notNeeded)
	if err != nil {
		return api.Requirements{}, errOut(err)
	}
	return requirementsOut(v), nil
}

func (b *backend) UseAnotherServer(ctx context.Context, site, id, address, setting string) (api.Requirements, error) {
	v, err := b.e.UseAnotherServer(ctx, site, id, address, setting)
	if err != nil {
		return api.Requirements{}, errOut(err)
	}
	return requirementsOut(v), nil
}

func (b *backend) UseDockerCommand(ctx context.Context, site, id string) (api.Requirements, error) {
	v, err := b.e.UseDockerCommand(ctx, site, id)
	if err != nil {
		return api.Requirements{}, errOut(err)
	}
	return requirementsOut(v), nil
}

func (b *backend) InstallRequirement(ctx context.Context, id string) (api.RequirementInstall, error) {
	x, err := b.e.InstallRequirement(ctx, id)
	if err != nil {
		return api.RequirementInstall{}, errOut(err)
	}
	return installOut(x), nil
}

func (b *backend) RequirementInstalls(ctx context.Context) ([]api.RequirementInstall, error) {
	return installsOut(b.e.RequirementInstalls()), nil
}
