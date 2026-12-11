package docker

import (
	"io/fs"
	"time"
)

// API versions. Calls go to /v<version>/..., where version is the engine's
// own ApiVersion capped at MaxAPIVersion (the newest NextServer was tested
// against: Docker Desktop 4.75, engine 29.5.2, in S9). An engine older than
// MinAPIVersion (Docker Engine 25, January 2024; engine 29 itself refuses
// older clients) is refused with KindTooOld.
const (
	MinAPIVersion = "1.44"
	MaxAPIVersion = "1.54"
)

// The engine's JSON answers, trimmed to the fields NextServer reads. Field
// names follow the Engine API so encoding/json maps them without tags where
// it can.

// Version is GET /version.
type Version struct {
	Version       string
	APIVersion    string `json:"ApiVersion"`
	MinAPIVersion string `json:"MinAPIVersion"`
	GitCommit     string
	GoVersion     string
	Os            string
	Arch          string
	KernelVersion string
	Platform      struct{ Name string }
}

// Info is GET /info.
type Info struct {
	ID                string
	Name              string
	ServerVersion     string
	OperatingSystem   string
	OSType            string
	Architecture      string
	NCPU              int
	MemTotal          int64
	Containers        int
	ContainersRunning int
	ContainersPaused  int
	ContainersStopped int
	Images            int
	DockerRootDir     string
}

// Container is one entry of GET /containers/json.
type Container struct {
	ID      string `json:"Id"`
	Names   []string
	Image   string
	ImageID string
	Command string
	Created int64
	State   string // created, running, paused, restarting, removing, exited, dead
	Status  string // "Up 3 hours", "Exited (0) 2 days ago"
	Ports   []Port
	Labels  map[string]string
	Mounts  []Mount
}

// Port is a published or exposed port in a container listing. IP is empty
// for a port that is exposed but not published.
type Port struct {
	IP          string
	PrivatePort uint16
	PublicPort  uint16
	Type        string
}

// ContainerDetails is GET /containers/{id}/json.
type ContainerDetails struct {
	ID              string `json:"Id"`
	Name            string // with Docker's leading "/"
	Created         string
	Path            string
	Args            []string
	Image           string // the image ID
	State           ContainerState
	Config          ContainerConfig
	HostConfig      HostConfig
	NetworkSettings NetworkSettings
	Mounts          []Mount
}

// ContainerState is the State part of a container inspect.
type ContainerState struct {
	Status     string
	Running    bool
	Paused     bool
	Restarting bool
	Dead       bool
	ExitCode   int
	Error      string
	StartedAt  string
	FinishedAt string
}

// ContainerConfig is the Config part of a container inspect.
type ContainerConfig struct {
	Hostname     string
	User         string
	Env          []string
	Cmd          []string
	Entrypoint   []string
	Image        string // the reference the container was created from
	WorkingDir   string
	Labels       map[string]string
	ExposedPorts map[string]struct{}
}

// HostConfig is the HostConfig part of a container inspect.
type HostConfig struct {
	RestartPolicy RestartPolicy
	PortBindings  map[string][]PortBinding
	NetworkMode   string
	Binds         []string
}

// RestartPolicy is a container's restart policy. Name is "no", "always",
// "unless-stopped" or "on-failure"; MaximumRetryCount applies to
// "on-failure" only.
type RestartPolicy struct {
	Name              string
	MaximumRetryCount int
}

// PortBinding is one host binding of a container port. HostIP is "0.0.0.0"
// or "::" for all addresses.
type PortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string
}

// NetworkSettings is the NetworkSettings part of a container inspect. Ports
// maps "3000/tcp" to its bindings (nil when not published).
type NetworkSettings struct {
	Ports    map[string][]PortBinding
	Networks map[string]EndpointSettings
}

// EndpointSettings is one network a container is attached to. Aliases and
// DNSNames are the host names other containers on that network use.
type EndpointSettings struct {
	NetworkID string
	IPAddress string
	Aliases   []string
	DNSNames  []string
}

// Mount is a volume, bind or tmpfs mount. Name is set for volumes only.
type Mount struct {
	Type        string // volume, bind, tmpfs, npipe, cluster
	Name        string
	Source      string
	Destination string
	Driver      string
	Mode        string
	RW          bool
	Propagation string
}

// Image is GET /images/{name}/json.
type Image struct {
	ID          string `json:"Id"`
	RepoTags    []string
	RepoDigests []string
	Created     string
	Size        int64
	Config      ImageConfig
}

// ImageConfig is the Config part of an image inspect. Env holds the
// variables the image itself sets, which an import subtracts from the
// container's.
type ImageConfig struct {
	User         string
	Env          []string
	Cmd          []string
	Entrypoint   []string
	WorkingDir   string
	Labels       map[string]string
	ExposedPorts map[string]struct{}
}

// VolumeSize is one named volume from GET /system/df?type=volume. Size and
// RefCount are -1 when Docker does not know them (it reports -1, or no usage
// data at all, for volumes it has not measured).
type VolumeSize struct {
	Name       string
	Driver     string
	Mountpoint string
	Size       int64
	RefCount   int64
}

// PathStat is the X-Docker-Container-Path-Stat header of an archive read:
// the requested path inside the container.
type PathStat struct {
	Name       string      `json:"name"`
	Size       int64       `json:"size"`
	Mode       fs.FileMode `json:"mode"`
	Mtime      time.Time   `json:"mtime"`
	LinkTarget string      `json:"linkTarget"`
}

// IsDir reports whether the path is a directory.
func (s PathStat) IsDir() bool { return s.Mode.IsDir() }

// ExecResult is the outcome of [Client.Exec]. A non-zero ExitCode is not an
// error of Exec itself; the caller decides what it means.
type ExecResult struct {
	ExitCode    int
	StdoutBytes int64
	// Stderr is the last StderrLimit bytes the command wrote to stderr.
	Stderr          string
	StderrBytes     int64
	StderrTruncated bool
	Duration        time.Duration
}
