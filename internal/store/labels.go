package store

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"
)

// SiteLabel is how a site is shown in the list: a friendly display name
// and the group it sits under. Empty fields mean "use the site name" and
// "ungrouped".
type SiteLabel struct {
	SiteID      int64
	DisplayName string
	Group       string
}

// MaxLabelLen is the longest display name or group name, in characters.
const MaxLabelLen = 60

// NormaliseLabel trims s and collapses inner whitespace; it rejects
// control characters and over-long values.
func NormaliseLabel(s string) (string, error) {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > MaxLabelLen {
		return "", fmt.Errorf("label is longer than %d characters", MaxLabelLen)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("label contains a control character")
		}
	}
	return s, nil
}

// SetSiteLabel saves a site's display name and group (both normalised).
func (s *Store) SetSiteLabel(ctx context.Context, l SiteLabel) (SiteLabel, error) {
	var err error
	if l.DisplayName, err = NormaliseLabel(l.DisplayName); err != nil {
		return SiteLabel{}, fmt.Errorf("set label of site %d: %w", l.SiteID, err)
	}
	if l.Group, err = NormaliseLabel(l.Group); err != nil {
		return SiteLabel{}, fmt.Errorf("set label of site %d: %w", l.SiteID, err)
	}
	if l.DisplayName == "" && l.Group == "" {
		_, err = s.db.ExecContext(ctx, `DELETE FROM site_labels WHERE site_id = ?`, l.SiteID)
	} else {
		_, err = s.db.ExecContext(ctx, `INSERT INTO site_labels(site_id, display_name, group_name) VALUES(?,?,?)
			ON CONFLICT(site_id) DO UPDATE SET display_name = excluded.display_name, group_name = excluded.group_name`,
			l.SiteID, l.DisplayName, l.Group)
	}
	if err != nil {
		return SiteLabel{}, fmt.Errorf("set label of site %d: %w", l.SiteID, classify(err))
	}
	return l, nil
}

// GetSiteLabel returns a site's label (zero fields when it has none).
func (s *Store) GetSiteLabel(ctx context.Context, siteID int64) (SiteLabel, error) {
	l := SiteLabel{SiteID: siteID}
	err := s.db.QueryRowContext(ctx, `SELECT display_name, group_name FROM site_labels WHERE site_id = ?`, siteID).
		Scan(&l.DisplayName, &l.Group)
	if err != nil && classify(err) != ErrNotFound {
		return l, fmt.Errorf("get label of site %d: %w", siteID, err)
	}
	return l, nil
}

// RenameSiteGroup moves every site in group from to group to ("" =
// ungroup them). It returns the IDs of the sites changed. Groups match
// case-insensitively.
func (s *Store) RenameSiteGroup(ctx context.Context, from, to string) ([]int64, error) {
	from, err := NormaliseLabel(from)
	if err != nil || from == "" {
		return nil, fmt.Errorf("rename group: invalid group %q", from)
	}
	if to, err = NormaliseLabel(to); err != nil {
		return nil, fmt.Errorf("rename group: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT site_id FROM site_labels WHERE group_name = ? COLLATE NOCASE`, from)
	if err != nil {
		return nil, fmt.Errorf("rename group: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("rename group: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if _, err := s.db.ExecContext(ctx, `UPDATE site_labels SET group_name = ? WHERE group_name = ? COLLATE NOCASE`, to, from); err != nil {
		return nil, fmt.Errorf("rename group: %w", err)
	}
	s.db.ExecContext(ctx, `DELETE FROM site_labels WHERE display_name = '' AND group_name = ''`)
	return ids, nil
}
