package dockerimport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"nextserver/internal/docker"
)

// fingerprint identifies the containers a plan was made from: each one's ID,
// image ID and the names (never the values) of its environment. A container
// recreated by compose gets a new ID; a rebuilt image a new image ID; an
// added or removed setting changes the names.
func fingerprint(cs []*ctr) string {
	lines := make([]string, 0, len(cs))
	for _, c := range cs {
		if c == nil {
			continue
		}
		names := append([]string(nil), c.envNames...)
		sort.Strings(names)
		lines = append(lines, c.d.ID+"\x00"+c.d.Image+"\x00"+strings.Join(names, "\x00"))
	}
	sort.Strings(lines)
	h := sha256.Sum256([]byte("dockerimport/1\n" + strings.Join(lines, "\n")))
	return "v1:" + hex.EncodeToString(h[:])
}

// ErrChanged is wrapped by a [ChangedError].
var ErrChanged = errors.New("the Docker site changed since the review")

// ChangedError says the containers no longer match the reviewed plan; the
// plan must be made again. errors.Is(err, ErrChanged) is true.
type ChangedError struct {
	// Container is the container's name as planned.
	Container string
	// What changed: "removed", "recreated", "image" or "settings" (the
	// names of a container's settings; Container is then "").
	What string
}

func (e *ChangedError) Error() string {
	switch e.What {
	case "removed":
		return fmt.Sprintf("dockerimport: the container %s no longer exists; scan the project again", e.Container)
	case "image":
		return fmt.Sprintf("dockerimport: the container %s now runs another image; scan the project again", e.Container)
	case "settings":
		if e.Container == "" {
			return "dockerimport: the settings of the Docker site changed; scan the project again"
		}
		return fmt.Sprintf("dockerimport: the settings of %s changed; scan the project again", e.Container)
	case "recreated":
		return fmt.Sprintf("dockerimport: the container %s was recreated; scan the project again", e.Container)
	}
	return "dockerimport: the Docker site changed since the review; scan the project again"
}

func (e *ChangedError) Unwrap() error { return ErrChanged }

// Values is what the engine stores at import time, read again from the live
// containers. It holds secrets: keep it in memory, never log or return it.
type Values struct {
	// Settings are the kept settings by name, from the web container.
	Settings map[string]string
	// DatabasePassword is the database container's POSTGRES_PASSWORD, for
	// the copy (passed to package docker's pg_dump command with
	// WithPassword); "" when it has none or no database is planned.
	DatabasePassword string
}

// Values re-inspects the plan's containers, checks they are the ones the
// plan was made from (same IDs, images and setting names, by the plan's
// fingerprint), and returns the values of the kept settings. A mismatch is
// a *[ChangedError].
func (s *Scanner) Values(ctx context.Context, p Plan) (Values, error) {
	if p.Web == nil {
		return Values{}, errors.New("dockerimport: the plan has no web service")
	}
	cs := make([]*ctr, 0, len(p.Containers))
	var web, db *ctr
	for _, ref := range p.Containers {
		d, err := s.dk.InspectContainer(ctx, ref.ID)
		if err != nil {
			if docker.KindOf(err) == docker.KindNotFound {
				return Values{}, &ChangedError{Container: ref.Name, What: "removed"}
			}
			return Values{}, fmt.Errorf("inspect Docker container %s: %w", ref.Name, err)
		}
		if d.ID != ref.ID {
			return Values{}, &ChangedError{Container: ref.Name, What: "recreated"}
		}
		if d.Image != ref.ImageID {
			return Values{}, &ChangedError{Container: ref.Name, What: "image"}
		}
		c := newCtr(d)
		cs = append(cs, c)
		if ref.ID == p.Web.ContainerID {
			web = c
		}
		if p.Database != nil && ref.ID == p.Database.ContainerID {
			db = c
		}
	}
	if web == nil {
		return Values{}, &ChangedError{Container: p.Web.Container, What: "removed"}
	}
	if fingerprint(cs) != p.Fingerprint {
		// IDs and images matched, so the setting names differ.
		return Values{}, &ChangedError{What: "settings"}
	}
	v := Values{Settings: map[string]string{}}
	for _, st := range p.Settings {
		if st.Decision != DecisionKept {
			continue
		}
		val, ok := web.env[st.Name]
		if !ok {
			return Values{}, &ChangedError{Container: web.name, What: "settings"}
		}
		v.Settings[st.Name] = val
	}
	if db != nil {
		v.DatabasePassword = db.env["POSTGRES_PASSWORD"]
	}
	return v, nil
}
