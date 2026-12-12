package paths

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// ShimsName is the directory in the state directory that holds one
// directory per run of a server.
const ShimsName = "shims"

// ShimsDir returns the directory in stateDir that holds the run directories.
func ShimsDir(stateDir string) string { return filepath.Join(stateDir, ShimsName) }

// SockPathLimit is the longest unix socket path the platform takes: the
// size of sun_path less its terminating zero (104 on macOS, 108 on Linux).
func SockPathLimit() int {
	if runtime.GOOS == "darwin" {
		return 103
	}
	return 107
}

// CheckSockPath reports an error naming the limit when path is too long to
// be a unix socket's path.
func CheckSockPath(path string) error {
	if limit := SockPathLimit(); len(path) > limit {
		return fmt.Errorf("the socket path %s is %d bytes, over the %d this system allows; use a shorter state directory", path, len(path), limit)
	}
	return nil
}

// WriteDurable replaces path with data so that it survives a crash of the
// machine once it returns nil: a fresh private temporary file in the same
// directory, fsync, a rename to path and an fsync of the directory. The
// directory must exist.
func WriteDurable(path string, data []byte) error {
	tmp, err := writeSyncedTemp(path, data)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp) // never renamed: nothing else names it
		return err
	}
	return SyncDir(filepath.Dir(path))
}

// WriteOnce creates path with data unless path exists: a fresh private
// temporary file, fsync, a hard link to path (which fails when path
// exists) and an fsync of the directory. created reports whether this call
// made path. The directory is synced in both cases, so a nil error means
// path is durable; created with an error means path exists, written by this
// call, but the directory's fsync failed.
func WriteOnce(path string, data []byte) (created bool, err error) {
	tmp, err := writeSyncedTemp(path, data)
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp) //nolint:errcheck // the temporary name; path is the link
	switch err := os.Link(tmp, path); {
	case err == nil:
		created = true
	case !errors.Is(err, os.ErrExist):
		return false, err
	}
	return created, SyncDir(filepath.Dir(path))
}

// writeSyncedTemp writes data to a fresh private temporary file next to
// path, syncs and closes it, and returns its name.
func writeSyncedTemp(path string, data []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*"+tempSuffix)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(FileMode)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(f.Name()) // never published: nothing else names it
		return "", err
	}
	return f.Name(), nil
}

// SyncDir makes the entries of dir (a creation, rename or removal in it)
// durable.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
