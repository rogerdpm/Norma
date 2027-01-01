//go:build !linux

package sandbox

import (
	"strings"
	"testing"
)

func TestApplyFSGuardFailsClosedOnNonLinux(t *testing.T) {
	err := applyFSGuard(FSGuardConfig{})
	if err == nil {
		t.Fatal("non-Linux hosts must refuse native bash rather than run unguarded")
	}
	if !strings.Contains(err.Error(), "Linux Landlock") {
		t.Fatalf("unexpected error: %v", err)
	}
}
