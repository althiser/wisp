package dockerimport

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"

	"nextserver/internal/detect"
	"nextserver/internal/docker"
)

// Docker is the part of the engine client the scan uses: reads, and the
// read-only commands of package docker. *docker.Client satisfies it; tests
// use a fake.
type Docker interface {
	ListContainers(ctx context.Context, all bool) ([]docker.Container, error)
	InspectContainer(ctx context.Context, id string) (docker.ContainerDetails, error)
	InspectImage(ctx context.Context, ref string) (docker.Image, error)
	VolumeSizes(ctx context.Context) ([]docker.VolumeSize, error)
	Exec(ctx context.Context, containerID string, cmd docker.Command, stdout io.Writer) (docker.ExecResult, error)
}

// FS reads the files the scan needs: compose files, build folders and .git.
// Names are Windows paths (or \\wsl.localhost paths). [OSFS] is the real
// file system.
type FS interface {
	ReadFile(name string) ([]byte, error)
	Stat(name string) (fs.FileInfo, error)
}

// OSFS reads the real file system.
type OSFS struct{}

// ReadFile is os.ReadFile.
func (OSFS) ReadFile(name string) ([]byte, error) { return os.ReadFile(name) }

// Stat is os.Stat.
func (OSFS) Stat(name string) (fs.FileInfo, error) { return os.Stat(name) }

// ReadDir is os.ReadDir (what an app needs is read from whole folders).
func (OSFS) ReadDir(name string) ([]fs.DirEntry, error) { return os.ReadDir(name) }

// Inspector inspects a build folder the way the Add site form does: srcDir
// is the source top (a Git clone's root, or the build folder itself) and
// rootDir the app's folder inside it in slash form ("" for the top).
type Inspector func(srcDir, rootDir string) (detect.Result, error)

// DetectInspector is the default [Inspector]: [detect.Detect], picking the
// best app of a workspace when rootDir is "".
func DetectInspector(srcDir, rootDir string) (detect.Result, error) {
	return detect.Detect(srcDir, rootDir, detect.Overrides{PickApp: rootDir == ""})
}

func isNotExist(err error) bool   { return errors.Is(err, fs.ErrNotExist) }
func isPermission(err error) bool { return errors.Is(err, fs.ErrPermission) }

func isDir(fsys FS, p string) bool {
	fi, err := fsys.Stat(p)
	return err == nil && fi.IsDir()
}
