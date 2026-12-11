package pgbrowser

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ConnInfo holds the connection parameters for one PostgreSQL database.
type ConnInfo struct {
	Host     string
	Port     int
	Database string
	User     string
	Password string
	Major    int
}

// ConnProvider resolves connection details for a server major version and
// database name.
type ConnProvider interface {
	BrowserConn(ctx context.Context, major int, database string, asAdmin bool) (ConnInfo, error)
}

// DefaultIdleTimeout is how long an unused per-database pool stays open
// before being closed (SPEC section 23: five idle minutes).
const DefaultIdleTimeout = 5 * time.Minute

type poolKey struct {
	major    int
	database string
	asAdmin  bool
}

type poolEntry struct {
	pool     *pgxpool.Pool
	lastUsed time.Time
}

// Manager holds small pgx connection pools per database, closing each after
// IdleTimeout of inactivity. Safe for concurrent use.
type Manager struct {
	provider    ConnProvider
	idleTimeout time.Duration

	mu     sync.Mutex
	pools  map[poolKey]*poolEntry
	closed bool
	stopCh chan struct{}
	doneCh chan struct{}
}

// New creates a Manager. Call Close on shutdown.
func New(provider ConnProvider, idleTimeout time.Duration) *Manager {
	if idleTimeout <= 0 {
		idleTimeout = DefaultIdleTimeout
	}
	m := &Manager{
		provider:    provider,
		idleTimeout: idleTimeout,
		pools:       map[poolKey]*poolEntry{},
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
	go m.reapLoop()
	return m
}

// Close closes every pool and stops the idle reaper.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	close(m.stopCh)
	entries := make([]*poolEntry, 0, len(m.pools))
	for k, e := range m.pools {
		entries = append(entries, e)
		delete(m.pools, k)
	}
	m.mu.Unlock()
	for _, e := range entries {
		e.pool.Close()
	}
	<-m.doneCh
}

// DropPool closes any cached pools for a database (e.g. after delete or
// password reset).
func (m *Manager) DropPool(major int, database string) {
	m.mu.Lock()
	var toClose []*pgxpool.Pool
	for k, e := range m.pools {
		if (major == 0 || k.major == major) && (database == "" || k.database == database) {
			toClose = append(toClose, e.pool)
			delete(m.pools, k)
		}
	}
	m.mu.Unlock()
	for _, p := range toClose {
		p.Close()
	}
}

func (m *Manager) reapLoop() {
	defer close(m.doneCh)
	interval := m.idleTimeout / 2
	if interval > time.Minute {
		interval = time.Minute
	}
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-t.C:
			m.reapIdle(time.Now())
		}
	}
}

func (m *Manager) reapIdle(now time.Time) {
	m.mu.Lock()
	var toClose []*pgxpool.Pool
	for k, e := range m.pools {
		if now.Sub(e.lastUsed) >= m.idleTimeout {
			toClose = append(toClose, e.pool)
			delete(m.pools, k)
		}
	}
	m.mu.Unlock()
	for _, p := range toClose {
		p.Close()
	}
}

func (m *Manager) pool(ctx context.Context, major int, database string, asAdmin bool) (*pgxpool.Pool, error) {
	key := poolKey{major: major, database: database, asAdmin: asAdmin}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("database browser is closed")
	}
	if e, ok := m.pools[key]; ok {
		e.lastUsed = time.Now()
		p := e.pool
		m.mu.Unlock()
		return p, nil
	}
	m.mu.Unlock()

	if m.provider == nil {
		return nil, errors.New("database browser has no connection provider")
	}
	ci, err := m.provider.BrowserConn(ctx, major, database, asAdmin)
	if err != nil {
		return nil, err
	}
	dsn := buildDSN(ci)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse database connection: %w", err)
	}
	cfg.MaxConns = 4
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = m.idleTimeout
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := p.Ping(ctx); err != nil {
		p.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		p.Close()
		return nil, errors.New("database browser is closed")
	}
	if existing, ok := m.pools[key]; ok {
		existing.lastUsed = time.Now()
		ep := existing.pool
		m.mu.Unlock()
		p.Close()
		return ep, nil
	}
	m.pools[key] = &poolEntry{pool: p, lastUsed: time.Now()}
	m.mu.Unlock()
	return p, nil
}

func buildDSN(ci ConnInfo) string {
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(ci.User, ci.Password),
		Host:   net.JoinHostPort(ci.Host, strconv.Itoa(ci.Port)),
		Path:   "/" + ci.Database,
	}
	q := u.Query()
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	return u.String()
}
