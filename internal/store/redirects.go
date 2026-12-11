package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// SiteRedirect is one redirect or reverse-proxy rule configured on a site.
type SiteRedirect struct {
	ID     int64
	SiteID int64
	Host   string // optional hostname filter (e.g. "www.example.com"); "" = any host of the site
	From   string // path or pattern (e.g. "/discord", "/*")
	To     string // target URL or path (e.g. "https://discord.gg/...", "http://127.0.0.1:5173")
	Status int    // 301, 302, 307, 308, or 200 (proxy/rewrite)
}

var barePortRE = regexp.MustCompile(`^:?(\d{2,5})(/.*)?$`)
var localHostPortRE = regexp.MustCompile(`^(?:localhost|127\.0\.0\.1|\[::1\]):\d{2,5}(/.*)?$`)

// NormaliseRedirect validates and normalises one redirect/proxy rule.
func NormaliseRedirect(r SiteRedirect) (SiteRedirect, error) {
	host := strings.TrimSpace(r.Host)
	host = strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(host), "https://"), "http://")
	host = strings.TrimSuffix(strings.TrimSuffix(host, "/*"), "/")
	if host != "" {
		h, err := NormaliseHostname(host)
		if err != nil {
			return SiteRedirect{}, fmt.Errorf("invalid domain %q", r.Host)
		}
		host = h
	}

	from := strings.TrimSpace(r.From)
	// If the user typed a full domain in From (e.g. "www.example.com" or "https://www.example.com/*"),
	// split the host out automatically when Host was left blank.
	if strings.HasPrefix(strings.ToLower(from), "http://") || strings.HasPrefix(strings.ToLower(from), "https://") {
		if u, err := url.Parse(from); err == nil && u.Host != "" {
			if host == "" {
				if h, err := NormaliseHostname(u.Hostname()); err == nil {
					host = h
				}
			}
			from = u.Path
		}
	} else if !strings.HasPrefix(from, "/") && from != "" {
		if idx := strings.Index(from, "/"); idx > 0 && strings.Contains(from[:idx], ".") && host == "" {
			if h, err := NormaliseHostname(from[:idx]); err == nil {
				host = h
				from = from[idx:]
			}
		} else if strings.Contains(from, ".") && !strings.Contains(from, "/") && host == "" {
			if h, err := NormaliseHostname(from); err == nil {
				host = h
				from = "/*"
			}
		}
	}
	if from == "" || from == "/" && host != "" {
		from = "/*"
	}
	if !strings.HasPrefix(from, "/") {
		from = "/" + from
	}
	if len(from) > 500 || strings.ContainsAny(from, " \t\r\n\x00") {
		return SiteRedirect{}, fmt.Errorf("invalid path %q", r.From)
	}

	to := strings.TrimSpace(r.To)
	if to == "" || len(to) > 2000 || strings.ContainsAny(to, " \t\r\n\x00") {
		return SiteRedirect{}, fmt.Errorf("enter a destination URL or address")
	}
	// Convenience: bare port ("5173" or ":5173") or "127.0.0.1:5173" / "localhost:5173" -> "http://127.0.0.1:5173"
	if m := barePortRE.FindStringSubmatch(to); m != nil {
		to = "http://127.0.0.1:" + m[1] + m[2]
	} else if localHostPortRE.MatchString(strings.ToLower(to)) {
		to = "http://" + strings.Replace(to, "localhost:", "127.0.0.1:", 1)
	} else if !strings.HasPrefix(to, "/") && !strings.HasPrefix(strings.ToLower(to), "http://") && !strings.HasPrefix(strings.ToLower(to), "https://") {
		to = "https://" + to
	}

	status := r.Status
	if status == 0 {
		status = 302
	}
	switch status {
	case 200, 301, 302, 307, 308:
	default:
		return SiteRedirect{}, fmt.Errorf("unsupported redirect status %d", status)
	}

	return SiteRedirect{
		ID:     r.ID,
		SiteID: r.SiteID,
		Host:   host,
		From:   from,
		To:     to,
		Status: status,
	}, nil
}

// ListSiteRedirects returns a site's redirect rules in order.
func (s *Store) ListSiteRedirects(ctx context.Context, siteID int64) ([]SiteRedirect, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, site_id, host, from_path, to_url, status FROM site_redirects WHERE site_id = ? ORDER BY ord, id`,
		siteID)
	if err != nil {
		return nil, fmt.Errorf("list redirects of site %d: %w", siteID, err)
	}
	defer rows.Close()
	var out []SiteRedirect
	for rows.Next() {
		var r SiteRedirect
		if err := rows.Scan(&r.ID, &r.SiteID, &r.Host, &r.From, &r.To, &r.Status); err != nil {
			return nil, fmt.Errorf("list redirects of site %d: %w", siteID, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list redirects of site %d: %w", siteID, err)
	}
	return out, nil
}

// ReplaceSiteRedirects atomically replaces a site's redirect rules.
func (s *Store) ReplaceSiteRedirects(ctx context.Context, siteID int64, rules []SiteRedirect) ([]SiteRedirect, error) {
	norm := make([]SiteRedirect, 0, len(rules))
	for _, r := range rules {
		nr, err := NormaliseRedirect(r)
		if err != nil {
			return nil, fmt.Errorf("replace redirects of site %d: %w", siteID, err)
		}
		nr.SiteID = siteID
		norm = append(norm, nr)
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sites WHERE id = ?`, siteID).Scan(&one); err != nil {
			return classify(err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM site_redirects WHERE site_id = ?`, siteID); err != nil {
			return err
		}
		now := nowMillis()
		for i, r := range norm {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO site_redirects(site_id, ord, host, from_path, to_url, status, created_at) VALUES(?,?,?,?,?,?,?)`,
				siteID, i, r.Host, r.From, r.To, r.Status, now); err != nil {
				return classify(err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("replace redirects of site %d: %w", siteID, err)
	}
	return s.ListSiteRedirects(ctx, siteID)
}
