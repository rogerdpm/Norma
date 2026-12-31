//go:build !linux

package gitops

import (
	"io"
	"os"
)

// CreateTokenFile creates an unlinked anonymous file descriptor holding token
// on non-Linux development platforms (never leaving a named file on disk).
func CreateTokenFile(token string) (*os.File, error) {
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
