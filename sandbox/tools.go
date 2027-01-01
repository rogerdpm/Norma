package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// Tool safety limits matching agent_harnesses openai_agent_tools.py.
const (
	MaxFileBytes     = 1_000_000 // 1 MB
	MaxPatternChars  = 500
	MaxToolOutput    = 100_000
	truncationMarker = "\n[output truncated]"
)

func truncateOutput(s string) string {
	if len(s) <= MaxToolOutput {
		return s
	}
	return s[:MaxToolOutput] + truncationMarker
}

func allowRO(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

// FileWritePolicy restricts which paths write_file and edit_file may modify
// inside the confined workspace. Reading remains allowed.
type FileWritePolicy struct {
	// BlockDotGit prevents modifying any path with a ".git" segment (§5).
	BlockDotGit bool
	// ReadOnlyDirs names top-level directories (e.g. read-only git checkouts)
	// that cannot be modified (§4.5).
	ReadOnlyDirs []string
}

// CheckWrite reports whether cleanRel (slash-separated, workspace-relative)
// may be modified under this policy.
func (p FileWritePolicy) CheckWrite(cleanRel string) error {
	return p.checkWrite(cleanRel)
}

func (p FileWritePolicy) checkWrite(cleanRel string) error {
	parts := strings.Split(cleanRel, "/")
	if p.BlockDotGit {
		for _, seg := range parts {
			if strings.EqualFold(seg, ".git") {
				return fmt.Errorf("writing to .git internals (%q) is not allowed", cleanRel)
			}
		}
	}
	if len(parts) > 0 && len(p.ReadOnlyDirs) > 0 {
		top := parts[0]
		for _, ro := range p.ReadOnlyDirs {
			roClean := strings.Trim(strings.TrimSpace(ro), "/")
			if roClean != "" && strings.EqualFold(top, roClean) {
				return fmt.Errorf("repository directory %q is read-only; modifying files in it is not allowed", roClean)
			}
		}
	}
	return nil
}

// ConfinedTools builds the 7 workspace-confined Norma CoreTools matching
// agent_harnesses' WorkdirTools: ls, read_file, write_file, edit_file, glob,
// grep, and write_todos. Every file operation is jailed inside workDir.
func ConfinedTools(workDir string) []tool.CoreTool {
	return ConfinedToolsWithPolicy(workDir, FileWritePolicy{})
}

// ConfinedToolsWithPolicy builds the 7 workspace-confined tools with additional
// write restrictions (e.g., blocking .git internals and read-only repositories).
func ConfinedToolsWithPolicy(workDir string, policy FileWritePolicy) []tool.CoreTool {
	return []tool.CoreTool{
		newConfinedLS(workDir),
		newConfinedReadFile(workDir),
		newConfinedWriteFile(workDir, policy),
		newConfinedEditFile(workDir, policy),
		newConfinedGlob(workDir),
		newConfinedGrep(workDir),
		newWriteTodos(),
	}
}

func newConfinedLS(workDir string) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "ls",
		Description: "List files and directories inside the confined workspace.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Relative directory path (default '.')."},
			},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return true },
		Permissions: allowRO,
		Run: func(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(in, &args)
			entries, err := ListConfinedFiles(workDir, args.Path)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if len(entries) == 0 {
				return tool.Text("(empty directory)"), nil
			}
			return tool.Text(truncateOutput(strings.Join(entries, "\n"))), nil
		},
	})
}

func newConfinedReadFile(workDir string) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "read_file",
		Description: "Read a UTF-8 text file inside the confined workspace (max 1 MB).",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Relative path to the file."},
			},
			"required": []any{"path"},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return true },
		Permissions: allowRO,
		Run: func(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Result{}, err
			}
			data, err := ReadConfinedFile(workDir, args.Path, MaxFileBytes)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if bytes.IndexByte(data, 0) >= 0 {
				return tool.Errorf("Error: binary file cannot be read as text"), nil
			}
			return tool.Text(truncateOutput(string(data))), nil
		},
	})
}

func newConfinedWriteFile(workDir string, policy FileWritePolicy) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "write_file",
		Description: "Create or overwrite a UTF-8 text file inside the confined workspace.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": "Relative path to write."},
				"content": map[string]any{"type": "string", "description": "UTF-8 file contents."},
			},
			"required": []any{"path", "content"},
		},
		Run: func(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Result{}, err
			}
			clean, err := CleanRelativePath(args.Path, false)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if err := policy.checkWrite(clean); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if err := WriteConfinedFile(workDir, clean, []byte(args.Content)); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			return tool.Text("wrote " + clean), nil
		},
	})
}

func newConfinedEditFile(workDir string, policy FileWritePolicy) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "edit_file",
		Description: "Replace a single exact occurrence of old with new inside a confined workspace file.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Relative file path."},
				"old":  map[string]any{"type": "string", "description": "Exact unique text to replace."},
				"new":  map[string]any{"type": "string", "description": "Replacement text."},
			},
			"required": []any{"path", "old", "new"},
		},
		Run: func(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Path string `json:"path"`
				Old  string `json:"old"`
				New  string `json:"new"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Result{}, err
			}
			clean, err := CleanRelativePath(args.Path, false)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			if err := policy.checkWrite(clean); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			data, err := ReadConfinedFile(workDir, clean, MaxFileBytes)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			text := string(data)
			if count := strings.Count(text, args.Old); count != 1 {
				return tool.Errorf(fmt.Sprintf("Error: expected 1 match for old text, found %d", count)), nil
			}
			updated := strings.Replace(text, args.Old, args.New, 1)
			if err := WriteConfinedFile(workDir, clean, []byte(updated)); err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			return tool.Text("edited " + clean), nil
		},
	})
}

func newConfinedGlob(workDir string) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "glob",
		Description: "Find files matching a relative glob pattern inside the confined workspace.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Relative glob pattern (e.g. '*.go', '**/*.py')."},
			},
			"required": []any{"pattern"},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return true },
		Permissions: allowRO,
		Run: func(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Pattern string `json:"pattern"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Result{}, err
			}
			if strings.HasPrefix(args.Pattern, "/") || strings.Contains(args.Pattern, "..") {
				return tool.Errorf("Error: pattern must be relative to workspace"), nil
			}
			root, err := os.OpenRoot(workDir)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			defer func() { _ = root.Close() }()

			var matches []string
			err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, werr error) error {
				if werr != nil || p == "." {
					return nil
				}
				if d.Type()&os.ModeSymlink != 0 {
					return nil
				}
				if matchGlob(args.Pattern, p) {
					matches = append(matches, p)
				}
				return nil
			})
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			sort.Strings(matches)
			if len(matches) == 0 {
				return tool.Text("(no matches)"), nil
			}
			return tool.Text(truncateOutput(strings.Join(matches, "\n"))), nil
		},
	})
}

func matchGlob(pattern, relPath string) bool {
	if strings.Contains(pattern, "**") {
		reStr := "^" + regexp.QuoteMeta(pattern) + "$"
		reStr = strings.ReplaceAll(reStr, `\*\*/`, `(?:.*/)?`)
		reStr = strings.ReplaceAll(reStr, `\*\*`, `.*`)
		reStr = strings.ReplaceAll(reStr, `\*`, `[^/]*`)
		reStr = strings.ReplaceAll(reStr, `\?`, `[^/]`)
		re, err := regexp.Compile(reStr)
		return err == nil && re.MatchString(relPath)
	}
	ok, err := filepath.Match(pattern, relPath)
	if err == nil && ok {
		return true
	}
	ok, err = filepath.Match(pattern, filepath.Base(relPath))
	return err == nil && ok
}

func newConfinedGrep(workDir string) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "grep",
		Description: "Search text files in the confined workspace with a regular expression.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Regular expression (max 500 chars)."},
				"path":    map[string]any{"type": "string", "description": "Optional relative file or directory (default '.')."},
			},
			"required": []any{"pattern"},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return true },
		Permissions: allowRO,
		Run: func(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Pattern string `json:"pattern"`
				Path    string `json:"path"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Result{}, err
			}
			if len(args.Pattern) > MaxPatternChars {
				return tool.Errorf(fmt.Sprintf("Error: pattern exceeds %d characters", MaxPatternChars)), nil
			}
			re, err := regexp.Compile(args.Pattern)
			if err != nil {
				return tool.Errorf("Error: invalid regex: " + err.Error()), nil
			}
			start := "."
			if strings.TrimSpace(args.Path) != "" {
				start, err = CleanRelativePath(args.Path, true)
				if err != nil {
					return tool.Errorf("Error: " + err.Error()), nil
				}
			}
			root, err := os.OpenRoot(workDir)
			if err != nil {
				return tool.Errorf("Error: " + err.Error()), nil
			}
			defer func() { _ = root.Close() }()

			var hits []string
			_ = fs.WalkDir(root.FS(), start, func(p string, d fs.DirEntry, werr error) error {
				if werr != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
					return nil
				}
				data, rerr := ReadConfinedFile(workDir, p, MaxFileBytes)
				if rerr != nil || bytes.IndexByte(data, 0) >= 0 {
					return nil
				}
				for idx, line := range strings.Split(string(data), "\n") {
					if re.MatchString(line) {
						hits = append(hits, fmt.Sprintf("%s:%d:%s", p, idx+1, line))
					}
				}
				return nil
			})
			if len(hits) == 0 {
				return tool.Text("(no matches)"), nil
			}
			return tool.Text(truncateOutput(strings.Join(hits, "\n"))), nil
		},
	})
}

func newWriteTodos() tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:        "write_todos",
		Description: "Record the current checklist of todos for this run.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"todos": map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "string"},
				},
			},
			"required": []any{"todos"},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return true },
		Permissions: allowRO,
		Run: func(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var args struct {
				Todos []string `json:"todos"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return tool.Result{}, err
			}
			var b strings.Builder
			b.WriteString("todos:\n")
			for _, t := range args.Todos {
				b.WriteString("- ")
				b.WriteString(t)
				b.WriteByte('\n')
			}
			return tool.Text(strings.TrimRight(b.String(), "\n")), nil
		},
	})
}
