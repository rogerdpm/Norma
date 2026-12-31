// Package gitops implements Software Factory Git repository checkout, anonymous
// FD-backed credential delivery, disk/timeout enforcement, read-only enforcement,
// and Norma agent git_* tools per contract v1.
package gitops

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

const (
	envTokenFD          = "SF_GIT_TOKEN_FD"
	envExpectedProtocol = "SF_GIT_EXPECTED_PROTOCOL"
	envExpectedHost     = "SF_GIT_EXPECTED_HOST"
	envExpectedPath     = "SF_GIT_EXPECTED_PATH"
	maxTokenReadBytes   = 16 * 1024
)

// RunCredentialHelper implements the hidden `norma git-credential-helper` subcommand.
// It answers only `get` requests whose protocol, host, and path match the
// expected proxy repository route, reading the session token via pread (ReadAt)
// from the inherited anonymous file descriptor SF_GIT_TOKEN_FD.
func RunCredentialHelper(args []string, stdin io.Reader, stdout io.Writer) int {
	if len(args) == 0 || args[0] != "get" {
		return 0
	}
	fdStr := strings.TrimSpace(os.Getenv(envTokenFD))
	expProto := strings.TrimSpace(os.Getenv(envExpectedProtocol))
	expHost := strings.TrimSpace(os.Getenv(envExpectedHost))
	expPath := normalizeCredPath(os.Getenv(envExpectedPath))
	if fdStr == "" || expProto == "" || expHost == "" || expPath == "" {
		return 0
	}
	fdNum, err := strconv.Atoi(fdStr)
	if err != nil || fdNum < 3 {
		return 0
	}

	req := make(map[string]string)
	sc := bufio.NewScanner(io.LimitReader(stdin, 64*1024))
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, "=")
		if ok {
			req[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}

	if !strings.EqualFold(req["protocol"], expProto) {
		return 0
	}
	if !strings.EqualFold(req["host"], expHost) {
		return 0
	}
	gotPath := normalizeCredPath(req["path"])
	if gotPath != expPath && !strings.HasPrefix(gotPath, expPath+"/") {
		return 0
	}

	tok, err := readTokenFromFD(uintptr(fdNum))
	if err != nil || tok == "" {
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "username=x-access-token\npassword=%s\n\n", tok)
	return 0
}

func normalizeCredPath(p string) string {
	return strings.Trim(strings.TrimSpace(p), "/")
}

func readTokenFromFD(fd uintptr) (string, error) {
	f := os.NewFile(fd, "sf_git_token_fd")
	if f == nil {
		return "", fmt.Errorf("invalid fd %d", fd)
	}
	// Do NOT call f.Close() if caller could reuse the fd in-process; in the
	// helper subprocess the OS reclaims all descriptors on exit.
	buf := make([]byte, maxTokenReadBytes)
	n, err := f.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		return "", err
	}
	return strings.TrimRight(string(buf[:n]), "\r\n"), nil
}
