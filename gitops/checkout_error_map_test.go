package gitops

import (
	"errors"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/contracts"
)

func TestCheckoutErrorMappingIgnoresStatusDigitsInPaths(t *testing.T) {
	m := &RunManager{opts: DefaultOptions()}
	spec := contracts.SFGitRepository{FullName: "acme/api"}

	notFound := m.formatCheckoutError(spec, "main", gitExecResult{
		Stderr: "Cloning into '/tmp/TestCheckout401/r404/r'...\nremote: Not Found\nfatal: repository 'http://127.0.0.1:9/acme/api.git/' not found",
	}, errors.New("exit status 128"))
	if !strings.Contains(notFound.Error(), "repository not found") {
		t.Fatalf("404 with status digits in the clone path mapped to %v", notFound)
	}

	badGateway := m.formatCheckoutError(spec, "main", gitExecResult{
		Stderr: "Cloning into '/tmp/TestCheckout404/r502/r'...\nfatal: unable to access 'http://127.0.0.1:9/acme/api.git/': The requested URL returned error: 502",
	}, errors.New("exit status 128"))
	if !strings.Contains(badGateway.Error(), "network or proxy error") {
		t.Fatalf("502 with status digits in the clone path mapped to %v", badGateway)
	}

	if shouldRetryClone(gitExecResult{
		Stderr: "Cloning into '/tmp/TestCheckout404/r502/r'...\nfatal: unable to access 'http://127.0.0.1:9/acme/api.git/': The requested URL returned error: 502",
	}, errors.New("exit status 128")) != true {
		t.Fatal("502 should still retry when the clone path contains 404")
	}
	if shouldRetryClone(gitExecResult{
		Stderr: "Cloning into '/tmp/TestCheckout401/r404/r'...\nremote: Not Found\nfatal: repository 'http://127.0.0.1:9/acme/api.git/' not found",
	}, errors.New("exit status 128")) {
		t.Fatal("404 should not retry")
	}
}
