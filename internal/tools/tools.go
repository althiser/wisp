package tools

import (
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"nextserver/internal/paths"
)

// Default sources and pins.
const (
	DefaultNodeDistURL    = "https://nodejs.org/dist"
	DefaultNpmRegistryURL = "https://registry.npmjs.org"
	// DefaultPnpmVersion is used when a project does not name a pnpm version
	// in packageManager. Verified end to end in spike S1.
	DefaultPnpmVersion = "12.18.0"
)

// Progress phases.
const (
	PhaseDownload = "download"
	PhaseVerify   = "verify"
	PhaseUnpack   = "unpack"
	PhaseDone     = "done"
)

// Progress reports the state of a tool installation. Done and Total are
// bytes during PhaseDownload (Total is -1 if unknown).
type Progress struct {
	Tool    string // "node" or "pnpm"
	Version string
	Phase   string
	Done    int64
	Total   int64
}

// ProgressFunc receives progress events. It is called synchronously from
// the installing goroutine and must not block for long.
type ProgressFunc func(Progress)

// Options configure a Manager.
type Options struct {
	Layout         paths.Layout
	HTTPClient     *http.Client  // nil: a client with sane timeouts
	NodeDistURL    string        // default DefaultNodeDistURL
	NpmRegistryURL string        // default DefaultNpmRegistryURL
	IndexTTL       time.Duration // how long the Node release index is cached; default 1h
	Logger         *slog.Logger
	// PostgresURL is the folder PostgresAsset is downloaded from (default
	// DefaultPostgresURL) and PostgresSHA256 its expected checksum (default
	// the pinned one); tests serve their own.
	PostgresURL    string
	PostgresSHA256 string
	// CloudflaredURL is the folder CloudflaredAsset is downloaded from
	// (default DefaultCloudflaredURL) and CloudflaredSHA256 its expected
	// checksum (default the pinned one); tests serve their own.
	CloudflaredURL    string
	CloudflaredSHA256 string
	// RedisURL is the folder RedisAsset is downloaded from (default
	// DefaultRedisURL) and RedisSHA256 its expected checksum (default the
	// pinned one); tests serve their own.
	RedisURL    string
	RedisSHA256 string
}

// Manager resolves and installs portable tools. It is safe for concurrent
// use; concurrent requests for one version share a single download.
type Manager struct {
	layout   paths.Layout
	client   *http.Client
	nodeDist string
	registry string
	indexTTL time.Duration
	log      *slog.Logger

	postgresURL string
	postgresSHA string

	cloudflaredURL string
	cloudflaredSHA string

	redisURL string
	redisSHA string

	mu      sync.Mutex
	flights map[string]*flight
	index   []nodeRelease
	indexAt time.Time
}

// New returns a Manager.
func New(opts Options) *Manager {
	m := &Manager{
		layout:   opts.Layout,
		client:   opts.HTTPClient,
		nodeDist: strings.TrimRight(opts.NodeDistURL, "/"),
		registry: strings.TrimRight(opts.NpmRegistryURL, "/"),
		indexTTL: opts.IndexTTL,
		log:      opts.Logger,
		flights:  map[string]*flight{},

		postgresURL: strings.TrimRight(opts.PostgresURL, "/"),
		postgresSHA: strings.ToLower(opts.PostgresSHA256),

		cloudflaredURL: strings.TrimRight(opts.CloudflaredURL, "/"),
		cloudflaredSHA: strings.ToLower(opts.CloudflaredSHA256),

		redisURL: strings.TrimRight(opts.RedisURL, "/"),
		redisSHA: strings.ToLower(opts.RedisSHA256),
	}
	if m.redisURL == "" {
		m.redisURL = DefaultRedisURL
	}
	if m.redisSHA == "" {
		m.redisSHA = RedisSHA256
	}
	if m.postgresURL == "" {
		m.postgresURL = DefaultPostgresURL
	}
	if m.postgresSHA == "" {
		m.postgresSHA = PostgresSHA256
	}
	if m.cloudflaredURL == "" {
		m.cloudflaredURL = DefaultCloudflaredURL
	}
	if m.cloudflaredSHA == "" {
		m.cloudflaredSHA = CloudflaredSHA256
	}
	if m.client == nil {
		m.client = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
		}}
	}
	if m.nodeDist == "" {
		m.nodeDist = DefaultNodeDistURL
	}
	if m.registry == "" {
		m.registry = DefaultNpmRegistryURL
	}
	if m.indexTTL <= 0 {
		m.indexTTL = time.Hour
	}
	if m.log == nil {
		m.log = slog.New(slog.DiscardHandler)
	}
	return m
}
