//go:build windows

package docker

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// The only changes this package makes in Docker: stop, start, and the
// restart policy (SPEC section 14, "Switch over"). Each takes a container ID
// (not a name: a recreated container has a new ID and must not be touched by
// mistake) and inspects the container immediately before acting.

var containerIDRe = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

// target re-inspects id before a change. A container that is gone, or an ID
// that resolves to a container with a different ID (Docker also resolves
// names), is KindNotFound and nothing is sent.
func (c *Client) target(ctx context.Context, op, id string) (ContainerDetails, error) {
	if !containerIDRe.MatchString(id) {
		return ContainerDetails{}, fmt.Errorf("docker: %s: %q is not a container ID", op, id)
	}
	d, err := c.InspectContainer(ctx, id)
	if err != nil {
		e := classify(op, err)
		if e.Kind == KindNotFound {
			e.Subject = "container"
		}
		return d, e
	}
	if !strings.HasPrefix(d.ID, id) {
		return d, &Error{Kind: KindNotFound, Op: op, Subject: "container", Message: "no container has ID " + id}
	}
	return d, nil
}

// Stop stops a container, giving it grace to exit before Docker kills it
// (POST /containers/{id}/stop?t=). A container that is already stopped is
// not an error.
func (c *Client) Stop(ctx context.Context, id string, grace time.Duration) error {
	op := "stop container"
	d, err := c.target(ctx, op, id)
	if err != nil {
		return err
	}
	secs := int(math.Ceil(max(grace, 0).Seconds()))
	_, err = c.call(ctx, op, http.MethodPost, fmt.Sprintf("/containers/%s/stop?t=%d", esc(d.ID), secs), nil, nil,
		time.Duration(secs)*time.Second)
	return err
}

// Start starts a stopped container (POST /containers/{id}/start). A
// container that is already running is not an error.
func (c *Client) Start(ctx context.Context, id string) error {
	op := "start container"
	d, err := c.target(ctx, op, id)
	if err != nil {
		return err
	}
	_, err = c.call(ctx, op, http.MethodPost, "/containers/"+esc(d.ID)+"/start", nil, nil, 0)
	return err
}

// UpdateRestartPolicy sets a container's restart policy (POST
// /containers/{id}/update with only RestartPolicy). An empty Name means
// "no". MaximumRetryCount is allowed with "on-failure" only.
func (c *Client) UpdateRestartPolicy(ctx context.Context, id string, p RestartPolicy) error {
	op := "change restart policy"
	if p.Name == "" {
		p.Name = "no"
	}
	switch p.Name {
	case "no", "always", "unless-stopped":
		if p.MaximumRetryCount != 0 {
			return fmt.Errorf("docker: %s: a retry count needs restart policy on-failure, not %q", op, p.Name)
		}
	case "on-failure":
		if p.MaximumRetryCount < 0 {
			return fmt.Errorf("docker: %s: negative retry count", op)
		}
	default:
		return fmt.Errorf("docker: %s: unknown restart policy %q", op, p.Name)
	}
	d, err := c.target(ctx, op, id)
	if err != nil {
		return err
	}
	body := struct{ RestartPolicy RestartPolicy }{p}
	_, err = c.call(ctx, op, http.MethodPost, "/containers/"+esc(d.ID)+"/update", body, nil, 0)
	return err
}
