package contracts

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Git contract v1 constants.
const (
	GitContractVersion   = 1
	MaxGitReposPerRun    = 20
	MaxCheckoutDirLength = 128
	MaxIdentityFieldLen  = 256
)

var checkoutDirRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// SFGitIdentity specifies commit author/committer identity for a run or repository.
type SFGitIdentity struct {
	Mode  string `json:"mode"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// Validate checks SFGitIdentity fields per contract v1 §3.5.
func (id *SFGitIdentity) Validate(prefix string) error {
	if id == nil {
		return fmt.Errorf("%s is required", prefix)
	}
	switch id.Mode {
	case "app", "user":
	default:
		return fmt.Errorf("%s.mode must be \"app\" or \"user\"", prefix)
	}
	if err := validateIdentityText(id.Name, prefix+".name"); err != nil {
		return err
	}
	if err := validateIdentityText(id.Email, prefix+".email"); err != nil {
		return err
	}
	return nil
}

func validateIdentityText(s, field string) error {
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	if len(s) > MaxIdentityFieldLen {
		return fmt.Errorf("%s exceeds %d characters", field, MaxIdentityFieldLen)
	}
	if hasControlChars(s) {
		return fmt.Errorf("%s must not contain control characters or newlines", field)
	}
	return nil
}

// SFGitRepository describes one workspace Git repository attached to a run.
type SFGitRepository struct {
	ID             string         `json:"id"`
	ConnectionID   string         `json:"connection_id"`
	Host           string         `json:"host"`
	FullName       string         `json:"full_name"`
	CloneURL       string         `json:"clone_url"`
	APIBaseURL     string         `json:"api_base_url"`
	DefaultBranch  string         `json:"default_branch"`
	Ref            string         `json:"ref,omitempty"`
	Access         string         `json:"access"` // read | write
	AllowWorkflows bool           `json:"allow_workflows,omitempty"`
	CheckoutDir    string         `json:"checkout_dir"`
	Identity       *SFGitIdentity `json:"identity,omitempty"`
}

// EffectiveRef returns Ref if non-empty, otherwise DefaultBranch.
func (r SFGitRepository) EffectiveRef() string {
	if strings.TrimSpace(r.Ref) != "" {
		return r.Ref
	}
	return r.DefaultBranch
}

// EffectiveIdentity returns the per-repository identity override, falling back to fallback.
func (r SFGitRepository) EffectiveIdentity(fallback *SFGitIdentity) *SFGitIdentity {
	if r.Identity != nil {
		return r.Identity
	}
	return fallback
}

// SFGitConfig is the forwardedProps.sf_runtime.git payload (contract version 1).
type SFGitConfig struct {
	Version      *int              `json:"version"`
	ProxyBaseURL string            `json:"proxy_base_url"`
	Repositories []SFGitRepository `json:"repositories"`
	Identity     *SFGitIdentity    `json:"identity"`
}

// HasRepositories reports whether this run has at least one repository to check out.
func (g *SFGitConfig) HasRepositories() bool {
	return g != nil && len(g.Repositories) > 0
}

// Validate enforces all contract v1 validation rules (§3.4 and §3.5) without echoing secrets.
func (g *SFGitConfig) Validate() error {
	if g == nil {
		return nil
	}
	if g.Version == nil || *g.Version != GitContractVersion {
		return fmt.Errorf("sf_runtime.git.version must be %d", GitContractVersion)
	}
	if g.Repositories == nil {
		return errors.New("sf_runtime.git.repositories is required")
	}
	if len(g.Repositories) == 0 {
		return nil
	}
	if len(g.Repositories) > MaxGitReposPerRun {
		return fmt.Errorf("sf_runtime.git.repositories exceeds maximum of %d repositories per run", MaxGitReposPerRun)
	}

	proxyURL, err := validateCleanHTTPURL(g.ProxyBaseURL, "sf_runtime.git.proxy_base_url")
	if err != nil {
		return err
	}
	proxyBase := strings.TrimRight(proxyURL.Scheme+"://"+proxyURL.Host+proxyURL.Path, "/")

	if err := g.Identity.Validate("sf_runtime.git.identity"); err != nil {
		return err
	}

	seenDirs := make(map[string]bool, len(g.Repositories))
	seenIDs := make(map[string]bool, len(g.Repositories))

	for i, r := range g.Repositories {
		pfx := fmt.Sprintf("sf_runtime.git.repositories[%d]", i)
		if strings.TrimSpace(r.ID) == "" || hasControlChars(r.ID) {
			return fmt.Errorf("%s.id is required", pfx)
		}
		if seenIDs[r.ID] {
			return fmt.Errorf("%s.id %q is duplicated", pfx, r.ID)
		}
		seenIDs[r.ID] = true

		if strings.TrimSpace(r.ConnectionID) == "" || hasControlChars(r.ConnectionID) || strings.ContainsAny(r.ConnectionID, `/\`) {
			return fmt.Errorf("%s.connection_id is invalid", pfx)
		}
		if strings.TrimSpace(r.Host) == "" || hasControlChars(r.Host) {
			return fmt.Errorf("%s.host is required", pfx)
		}
		if strings.TrimSpace(r.APIBaseURL) == "" || hasControlChars(r.APIBaseURL) {
			return fmt.Errorf("%s.api_base_url is required", pfx)
		}
		if err := ValidateGitFullName(r.FullName); err != nil {
			return fmt.Errorf("%s.full_name: %w", pfx, err)
		}
		if err := ValidateCheckoutDir(r.CheckoutDir); err != nil {
			return fmt.Errorf("%s.checkout_dir: %w", pfx, err)
		}
		lowDir := strings.ToLower(r.CheckoutDir)
		if seenDirs[lowDir] {
			return fmt.Errorf("%s.checkout_dir %q duplicates another repository directory", pfx, r.CheckoutDir)
		}
		seenDirs[lowDir] = true

		switch r.Access {
		case "read", "write":
		default:
			return fmt.Errorf("%s.access must be \"read\" or \"write\"", pfx)
		}

		cloneURL, err := validateCleanHTTPURL(r.CloneURL, pfx+".clone_url")
		if err != nil {
			return err
		}
		expectedURL := proxyBase + "/git-" + r.ConnectionID + "/" + r.FullName + ".git"
		expectedParsed, err := url.Parse(expectedURL)
		if err != nil {
			return fmt.Errorf("%s.clone_url: invalid expected proxy path", pfx)
		}
		if cloneURL.Scheme != expectedParsed.Scheme ||
			cloneURL.Host != expectedParsed.Host ||
			cloneURL.Path != expectedParsed.Path {
			return fmt.Errorf("%s.clone_url must match proxy_base_url/git-{connection_id}/{full_name}.git", pfx)
		}

		if err := ValidateGitBranchName(r.DefaultBranch); err != nil {
			return fmt.Errorf("%s.default_branch: %w", pfx, err)
		}
		if r.Ref != "" {
			if err := ValidateGitBranchName(r.Ref); err != nil {
				return fmt.Errorf("%s.ref: %w", pfx, err)
			}
		}
		if r.Identity != nil {
			if err := r.Identity.Validate(pfx + ".identity"); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateCheckoutDir enforces §3.5 checkout_dir rules.
func ValidateCheckoutDir(dir string) error {
	if dir == "" || len(dir) > MaxCheckoutDirLength {
		return fmt.Errorf("must be 1..%d characters", MaxCheckoutDirLength)
	}
	if dir == "." || dir == ".." || strings.EqualFold(dir, ".git") || strings.HasPrefix(dir, "-") {
		return fmt.Errorf("disallowed value %q", dir)
	}
	if !checkoutDirRe.MatchString(dir) {
		return fmt.Errorf("contains invalid characters %q", dir)
	}
	return nil
}

// ValidateGitFullName enforces owner/name with two non-empty segments and no . or .. or control chars.
func ValidateGitFullName(name string) error {
	if hasControlChars(name) {
		return errors.New("must not contain control characters")
	}
	parts := strings.Split(name, "/")
	if len(parts) != 2 {
		return errors.New("must be owner/name")
	}
	for _, p := range parts {
		if strings.TrimSpace(p) == "" || p == "." || p == ".." {
			return errors.New("owner and repo segments must be non-empty and not '.' or '..'")
		}
	}
	return nil
}

// ValidateGitBranchName enforces git check-ref-format --branch rules plus no leading '-' or control chars.
func ValidateGitBranchName(branch string) error {
	if branch == "" {
		return errors.New("branch name must not be empty")
	}
	if strings.HasPrefix(branch, "-") {
		return errors.New("branch name must not start with '-'")
	}
	if hasControlChars(branch) || strings.ContainsAny(branch, " \t~^:?*[\\") {
		return errors.New("branch name contains invalid characters")
	}
	if branch == "@" || branch == "HEAD" ||
		strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") ||
		strings.HasSuffix(branch, ".") || strings.HasSuffix(branch, ".lock") ||
		strings.Contains(branch, "..") || strings.Contains(branch, "//") || strings.Contains(branch, "@{") {
		return errors.New("invalid git branch name")
	}
	for _, seg := range strings.Split(branch, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return errors.New("invalid git branch name segment")
		}
	}
	return nil
}

func validateCleanHTTPURL(raw, field string) (*url.URL, error) {
	if strings.TrimSpace(raw) == "" || hasControlChars(raw) {
		return nil, fmt.Errorf("%s is required", field)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s must be a valid URL", field)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%s must use http or https scheme", field)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%s must include a host", field)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%s must not contain user info", field)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("%s must not contain query or fragment", field)
	}
	return u, nil
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
