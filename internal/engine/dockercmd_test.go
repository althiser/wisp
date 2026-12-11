package engine

import (
	"context"
	"encoding/json"
	"testing"

	"nextserver/internal/dockerimport"
	"nextserver/internal/store"
)

// The "Use Docker's command" suggestion gets the Dockerfile's build command
// from the site's Docker import record, and nothing otherwise.
func TestDockerBuildCommand(t *testing.T) {
	v := newEnv(t, "")
	ctx := context.Background()
	add := func(site, kind string, d *dockerimport.Detection) {
		t.Helper()
		b, _ := json.Marshal(dockerimport.Plan{Detect: d})
		if _, err := v.st.AddImport(ctx, store.Import{Kind: kind, Project: site, Site: site, State: "imported", Plan: string(b)}); err != nil {
			t.Fatal(err)
		}
	}
	add("fromfile", "docker", &dockerimport.Detection{BuildCommand: "pnpm build", BuildCommandFrom: "dockerfile"})
	add("detected", "docker", &dockerimport.Detection{BuildCommand: `pnpm --filter "app..." run build`})
	add("iis", "iis", &dockerimport.Detection{BuildCommand: "pnpm build", BuildCommandFrom: "dockerfile"})

	for site, want := range map[string]string{"fromfile": "pnpm build", "detected": "", "iis": "", "none": ""} {
		if got := v.e.dockerBuildCommand(ctx, store.Site{Name: site}); got != want {
			t.Errorf("%s: got %q, want %q", site, got, want)
		}
	}
}
