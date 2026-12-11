package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"nextserver/internal/store"
)

// settingKey holds the global defaults (JSON of stored).
const settingKey = "backups"

// DefaultKeep is how many backups a site keeps unless told otherwise.
const DefaultKeep = 14

// Settings are backup settings: the global defaults, or a database's
// effective ones. An empty Destination in the global settings means the
// default folder (backups\ under the NextServer folder).
type Settings struct {
	Schedule    Schedule
	Destination string
	Keep        int
}

// Override is a site's own settings; nil fields use the global value.
type Override struct {
	Schedule    *Schedule
	Destination *string
	Keep        *int
}

// IsZero reports whether nothing is overridden.
func (o Override) IsZero() bool { return o.Schedule == nil && o.Destination == nil && o.Keep == nil }

// stored is the JSON form of the global settings and of an override.
// ScheduleSince is when the schedule last changed: a slot before it is
// never treated as missed.
type stored struct {
	Schedule      *Schedule `json:"schedule,omitempty"`
	Destination   *string   `json:"destination,omitempty"`
	Keep          *int      `json:"keep,omitempty"`
	ScheduleSince time.Time `json:"scheduleSince,omitzero"`
	// ExcludeStorage: the site leaves its storage folder out of its
	// backups (per site only; default included).
	ExcludeStorage bool `json:"excludeStorage,omitempty"`
}

// CheckKeep returns the message for a bad keep count, or "".
func CheckKeep(n int) string {
	if n < 1 || n > 1000 {
		return "Keep from 1 to 1000 backups."
	}
	return ""
}

func (m *Manager) loadGlobal(ctx context.Context) (stored, error) {
	v, err := m.o.Store.GetSetting(ctx, settingKey)
	if errors.Is(err, store.ErrNotFound) {
		return stored{}, nil
	}
	if err != nil {
		return stored{}, err
	}
	var s stored
	if err := json.Unmarshal([]byte(v), &s); err != nil {
		return stored{}, fmt.Errorf("read the backup settings: %w", err)
	}
	return s, nil
}

// globalFrom fills in the defaults.
func globalFrom(s stored) Settings {
	out := Settings{Schedule: DefaultSchedule(), Keep: DefaultKeep}
	if s.Schedule != nil {
		out.Schedule = *s.Schedule
	}
	if s.Destination != nil {
		out.Destination = *s.Destination
	}
	if s.Keep != nil {
		out.Keep = *s.Keep
	}
	return out
}

func overrideFrom(raw string) (stored, error) {
	if raw == "" {
		return stored{}, nil
	}
	var s stored
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return stored{}, fmt.Errorf("read a site's backup settings: %w", err)
	}
	return s, nil
}

func (s stored) override() Override {
	return Override{Schedule: s.Schedule, Destination: s.Destination, Keep: s.Keep}
}

// effective combines the global settings with a database's override. since
// is when the schedule in force last changed.
func (m *Manager) effective(global, own stored) (Settings, time.Time) {
	out := globalFrom(global)
	// Either change (a new default, an override set or removed) restarts
	// the count; a later one never makes a slot look missed.
	since := global.ScheduleSince
	if own.ScheduleSince.After(since) {
		since = own.ScheduleSince
	}
	if own.Schedule != nil {
		out.Schedule = *own.Schedule
	}
	if own.Destination != nil {
		out.Destination = *own.Destination
	}
	if own.Keep != nil {
		out.Keep = *own.Keep
	}
	if out.Destination == "" {
		out.Destination = m.o.Layout.BackupsDir()
	}
	return out, since
}

// Global returns the global settings with the default folder filled in.
func (m *Manager) Global(ctx context.Context) (Settings, error) {
	g, err := m.loadGlobal(ctx)
	if err != nil {
		return Settings{}, err
	}
	out := globalFrom(g)
	if out.Destination == "" {
		out.Destination = m.o.Layout.BackupsDir()
	}
	return out, nil
}

// SetGlobal checks and saves the global settings. A destination equal to
// the default folder is saved as "the default".
func (m *Manager) SetGlobal(ctx context.Context, s Settings) (Settings, error) {
	fields := map[string]string{}
	for k, v := range s.Schedule.Check() {
		fields["schedule."+k] = v
	}
	dest, derr := m.parseDestination(s.Destination)
	if derr != "" {
		fields["destination"] = derr
	}
	if msg := CheckKeep(s.Keep); msg != "" {
		fields["keep"] = msg
	}
	if len(fields) > 0 {
		return Settings{}, invalidInput(fields)
	}
	m.settingsMu.Lock()
	defer m.settingsMu.Unlock()
	old, err := m.loadGlobal(ctx)
	if err != nil {
		return Settings{}, err
	}
	sched := s.Schedule.Normalize()
	path := dest.Path
	if equalPath(path, m.o.Layout.BackupsDir()) {
		path = ""
	}
	n := stored{Schedule: &sched, Destination: &path, Keep: &s.Keep, ScheduleSince: old.ScheduleSince}
	if old.Schedule == nil || !sameSchedule(*old.Schedule, sched) {
		n.ScheduleSince = m.now()
	}
	b, _ := json.Marshal(n)
	if err := m.o.Store.SetSetting(ctx, settingKey, string(b)); err != nil {
		return Settings{}, err
	}
	m.log.Info("backup defaults saved", "schedule", sched.Describe(), "keep", s.Keep)
	m.wake()
	m.publishAll(ctx)
	return m.Global(ctx)
}

// SetOverride checks and saves a site's own settings (nil fields use the
// global ones). includeStorage, when not nil, sets whether the site's
// storage folder is in its backups.
func (m *Manager) SetOverride(ctx context.Context, site string, o Override, includeStorage *bool) error {
	fields := map[string]string{}
	var sched *Schedule
	if o.Schedule != nil {
		for k, v := range o.Schedule.Check() {
			fields["schedule."+k] = v
		}
		n := o.Schedule.Normalize()
		sched = &n
	}
	var dest *string
	if o.Destination != nil {
		d, msg := m.parseDestination(*o.Destination)
		if msg != "" {
			fields["destination"] = msg
		}
		dest = &d.Path
	}
	if o.Keep != nil {
		if msg := CheckKeep(*o.Keep); msg != "" {
			fields["keep"] = msg
		}
	}
	if len(fields) > 0 {
		return invalidInput(fields)
	}
	m.settingsMu.Lock()
	defer m.settingsMu.Unlock()
	s, err := m.site(ctx, site)
	if err != nil {
		return err
	}
	old, err := m.siteOverride(ctx, s.ID)
	if err != nil {
		return err
	}
	n := stored{Schedule: sched, Destination: dest, Keep: o.Keep, ScheduleSince: old.ScheduleSince, ExcludeStorage: old.ExcludeStorage}
	if includeStorage != nil {
		n.ExcludeStorage = !*includeStorage
	}
	if sched != nil && (old.Schedule == nil || !sameSchedule(*old.Schedule, *sched)) || sched == nil && old.Schedule != nil {
		n.ScheduleSince = m.now()
	}
	raw := ""
	if !n.override().IsZero() || !n.ScheduleSince.IsZero() || n.ExcludeStorage {
		b, _ := json.Marshal(n)
		raw = string(b)
	}
	if err := m.o.Store.SetSiteBackup(ctx, s.ID, raw); err != nil {
		return err
	}
	m.wake()
	m.publish(ctx, site)
	return nil
}

// siteOverride reads a site's own settings.
func (m *Manager) siteOverride(ctx context.Context, siteID int64) (stored, error) {
	raw, err := m.o.Store.GetSiteBackup(ctx, siteID)
	if err != nil {
		return stored{}, err
	}
	return overrideFrom(raw)
}

func sameSchedule(a, b Schedule) bool {
	ja, _ := json.Marshal(a.Normalize())
	jb, _ := json.Marshal(b.Normalize())
	return string(ja) == string(jb)
}
