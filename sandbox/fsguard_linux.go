//go:build linux

package sandbox

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	landlockCreateRulesetVersion = 1
	landlockRulePathBeneath      = 1
)

type landlockRulesetAttr struct {
	HandledAccessFS uint64
}

func applyFSGuard(cfg FSGuardConfig) error {
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, landlockCreateRulesetVersion)
	if errno != 0 {
		return fmt.Errorf("landlock unavailable: %v", errno)
	}

	handled := uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE |
		unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR |
		unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
		unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM)
	if abi >= 2 {
		handled |= unix.LANDLOCK_ACCESS_FS_REFER
	}
	if abi >= 3 {
		handled |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	} else if os.Getenv("NORMA_GIT_FS_REMOUNT_OK") != "1" {
		return fmt.Errorf("landlock ABI %d cannot restrict truncate without read-only mounts", abi)
	}

	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}

	attr := landlockRulesetAttr{HandledAccessFS: handled}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return fmt.Errorf("create ruleset: %v", errno)
	}
	defer func() { _ = unix.Close(int(fd)) }()

	readAccess := uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR)
	if err := landlockAllow(int(fd), "/", readAccess); err != nil {
		return err
	}

	writeAccess := handled
	seen := map[string]bool{}
	addWrite := func(path string) error {
		if path == "" {
			return nil
		}
		clean, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		if seen[clean] {
			return nil
		}
		seen[clean] = true
		info, err := os.Lstat(clean)
		if err != nil {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		access := writeAccess
		if !info.IsDir() {
			access = uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_READ_FILE)
			if abi >= 3 {
				access |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
			}
		}
		return landlockAllow(int(fd), clean, access)
	}
	for _, p := range cfg.WritePaths {
		if err := addWrite(p); err != nil {
			return err
		}
	}
	devRW := uint64(unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE)
	if abi >= 3 {
		devRW |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	allowDev := func(path string, access uint64) error {
		if _, err := os.Lstat(path); err != nil {
			return nil
		}
		return landlockAllow(int(fd), path, access)
	}
	if err := allowDev("/dev/null", devRW); err != nil {
		return err
	}
	_ = allowDev("/dev/tty", devRW)
	_ = allowDev("/dev/pts", devRW|unix.LANDLOCK_ACCESS_FS_READ_DIR)

	_, _, errno = unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0)
	if errno != 0 {
		return fmt.Errorf("restrict self: %v", errno)
	}
	return nil
}

func dropFSGuardCaps() error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	data := [2]unix.CapUserData{}
	return unix.Capset(&hdr, &data[0])
}

func landlockAllow(rulesetFD int, path string, access uint64) error {
	parent, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = unix.Close(parent) }()

	if parent < 0 {
		return fmt.Errorf("open %s: invalid fd", path)
	}
	// landlock_path_beneath_attr is packed: u64 allowed_access + s32 parent_fd.
	var buf [12]byte
	binary.LittleEndian.PutUint64(buf[0:8], access)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(parent)) // #nosec G115 -- parent is a non-negative kernel fd
	_, _, errno := unix.Syscall6(
		unix.SYS_LANDLOCK_ADD_RULE,
		uintptr(rulesetFD),
		landlockRulePathBeneath,
		uintptr(unsafe.Pointer(&buf[0])),
		0, 0, 0,
	)
	if errno != 0 {
		return fmt.Errorf("add rule %s: %v", path, errno)
	}
	return nil
}
