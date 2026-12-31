//go:build linux

package gitops

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// CreateTokenFile stores token in an anonymous Linux memfd (never touching disk)
// and rewinds it to offset 0 so child processes can read it via pread (ReadAt).
func CreateTokenFile(token string) (*os.File, error) {
	fd, err := unix.MemfdCreate("sf_git_token", unix.MFD_CLOEXEC)
	if err != nil {
		return createUnlinkedTempTokenFile(token)
	}
	f := os.NewFile(uintptr(fd), "sf_git_token")
	if f == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("gitops: memfd returned invalid descriptor")
	}
	if _, err := io.WriteString(f, token); err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func createUnlinkedTempTokenFile(token string) (*os.File, error) {
	f, err := os.CreateTemp("", "norma-git-tok-*")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(f.Name())
	if _, err := io.WriteString(f, token); err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
