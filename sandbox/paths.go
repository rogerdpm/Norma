// Package sandbox implements modular WorkspaceManager and SandboxBackend
// confinement (local_path and docker_sandbox) matching agent_harnesses.
package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ValidateSegment rejects blank, ".", "..", path separators, or NUL bytes.
func ValidateSegment(seg string) error {
	if strings.TrimSpace(seg) == "" || seg == "." || seg == ".." {
		return fmt.Errorf("%w: invalid path segment %q", ErrSandboxPath, seg)
	}
	if strings.ContainsAny(seg, `/\`) || strings.ContainsRune(seg, 0) {
		return fmt.Errorf("%w: invalid characters in path segment %q", ErrSandboxPath, seg)
	}
	return nil
}

// CleanRelativePath validates and normalizes a sandbox-relative path.
// Absolute paths, NUL bytes, backslashes, and ".." segments are rejected.
func CleanRelativePath(rel string, allowDot bool) (string, error) {
	if strings.TrimSpace(rel) == "" {
		return "", fmt.Errorf("%w: path must not be empty", ErrSandboxPath)
	}
	if strings.ContainsRune(rel, 0) || strings.ContainsRune(rel, '\\') {
		return "", fmt.Errorf("%w: invalid path %q", ErrSandboxPath, rel)
	}
	if strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: absolute path not allowed: %q", ErrSandboxPath, rel)
	}
	parts := strings.Split(rel, "/")
	cleaned := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return "", fmt.Errorf("%w: parent traversal not allowed: %q", ErrSandboxPath, rel)
		}
		cleaned = append(cleaned, p)
	}
	if len(cleaned) == 0 {
		if allowDot {
			return ".", nil
		}
		return "", fmt.Errorf("%w: path must name a file", ErrSandboxPath)
	}
	return strings.Join(cleaned, "/"), nil
}

// ReadConfinedFile reads a file strictly confined beneath rootDir using os.OpenRoot,
// rejecting symlinks and parent traversal. maxBytes <= 0 disables the size cap.
func ReadConfinedFile(rootDir, rel string, maxBytes int64) ([]byte, error) {
	clean, err := CleanRelativePath(rel, false)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("%w: open root: %v", ErrSandboxPath, err)
	}
	defer func() { _ = root.Close() }()

	if info, err := root.Lstat(clean); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: symlinks are not allowed: %q", ErrSandboxPath, rel)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("%w: %q is a directory", ErrSandboxPath, rel)
		}
		if maxBytes > 0 && info.Size() > maxBytes {
			return nil, fmt.Errorf("file %q exceeds limit (%d > %d bytes)", rel, info.Size(), maxBytes)
		}
	}

	f, err := root.Open(clean)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	if maxBytes > 0 {
		data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > maxBytes {
			return nil, fmt.Errorf("file %q exceeds limit (%d bytes)", rel, maxBytes)
		}
		return data, nil
	}
	return io.ReadAll(f)
}

// WriteConfinedFile writes content to a file strictly beneath rootDir, creating
// parent directories safely inside the root and rejecting symlink escapes.
func WriteConfinedFile(rootDir, rel string, content []byte) error {
	clean, err := CleanRelativePath(rel, false)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fmt.Errorf("%w: open root: %v", ErrSandboxPath, err)
	}
	defer func() { _ = root.Close() }()

	parts := strings.Split(clean, "/")
	if len(parts) > 1 {
		cur := ""
		for _, dir := range parts[:len(parts)-1] {
			if cur == "" {
				cur = dir
			} else {
				cur = cur + "/" + dir
			}
			info, err := root.Lstat(cur)
			if err == nil {
				if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
					return fmt.Errorf("%w: non-directory or symlink segment %q", ErrSandboxPath, cur)
				}
				continue
			}
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: %v", ErrSandboxPath, err)
			}
			if err := root.Mkdir(cur, 0o750); err != nil {
				return fmt.Errorf("%w: mkdir %q: %v", ErrSandboxPath, cur, err)
			}
		}
	}

	if info, err := root.Lstat(clean); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlinks are not allowed: %q", ErrSandboxPath, rel)
		}
		if info.IsDir() {
			return fmt.Errorf("%w: %q is a directory", ErrSandboxPath, rel)
		}
	}

	f, err := root.OpenFile(clean, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(content)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// ListConfinedFiles returns sorted entries in a confined directory, appending "/"
// to directory names (matching agent_harnesses sandbox.paths.list_sandbox_files).
func ListConfinedFiles(rootDir, rel string) ([]string, error) {
	if strings.TrimSpace(rel) == "" {
		rel = "."
	}
	clean, err := CleanRelativePath(rel, true)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("%w: open root: %v", ErrSandboxPath, err)
	}
	defer func() { _ = root.Close() }()

	if clean != "." {
		if info, err := root.Lstat(clean); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("%w: symlinks are not allowed: %q", ErrSandboxPath, rel)
			}
		}
	}
	f, err := root.Open(clean)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}
