package dockerimport

import "nextserver/internal/docker"

// The engine client is what the engine passes as Options.Docker.
var _ Docker = (*docker.Client)(nil)
