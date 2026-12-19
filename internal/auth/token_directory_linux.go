package auth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"golang.org/x/sys/unix"
)

// OpenTokenDirectory permits search-only ancestors, never a redirected or unreadable token directory.
func OpenTokenDirectory(path string) (*os.Root, error) {
	root, err := util.OpenOrCreateDirectoryRoot(path, 0o700)
	if !errors.Is(err, os.ErrPermission) {
		return root, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	const flags = unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_DIRECTORY
	fd, err := unix.Open("/", flags|unix.O_PATH, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()
	for component := range strings.SplitSeq(strings.TrimPrefix(absolute, "/"), "/") {
		next, errOpen := unix.Openat(fd, component, flags|unix.O_PATH, 0)
		if errors.Is(errOpen, unix.ENOENT) {
			if err := unix.Mkdirat(fd, component, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
				return nil, err
			}
			next, errOpen = unix.Openat(fd, component, flags|unix.O_PATH, 0)
		}
		if errOpen != nil {
			return nil, fmt.Errorf("open token directory component: %w", errOpen)
		}
		_ = unix.Close(fd)
		fd = next
	}
	// Bind the Root to the vetted descriptor, not a second lookup of the original path.
	root, err = os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil {
		return nil, err
	}
	dir, err := root.Open(".")
	if err == nil {
		err = errors.Join(util.SecurePrivateFile(dir, true), dir.Close())
	}
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	return root, nil
}
