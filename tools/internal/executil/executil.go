package executil

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// RunResult captures the raw outcome of running a subprocess.
type RunResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Err      error
}

// RunExec executes a command with optional timeout and environment overrides.
func RunExec(cwd, program string, args []string, extraEnv map[string]string, timeout time.Duration) RunResult {
	var ctx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), timeout)
		defer cancel()
	} else {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = cwd
	if len(extraEnv) > 0 {
		cmd.Env = MergeEnv(os.Environ(), extraEnv)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if ctx.Err() != nil {
		code = -1
		err = ctx.Err()
	} else if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
			err = nil
		} else {
			code = -1
		}
	}
	return RunResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: code,
		Err:      err,
	}
}

// Run executes a command, capturing output or inheriting stdio.
func Run(cwd, program string, args []string, extraEnv map[string]string, inherit bool) (string, error) {
	cmd := exec.Command(program, args...)
	cmd.Dir = cwd
	if len(extraEnv) > 0 {
		cmd.Env = MergeEnv(os.Environ(), extraEnv)
	}
	if inherit {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("%s %s failed: %w", program, strings.Join(args, " "), err)
		}
		return "", nil
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s failed: %w\n%s%s", program, strings.Join(args, " "), err, stderr.String(), stdout.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

// RunBytes executes a command and returns raw stdout bytes without trimming.
func RunBytes(cwd, program string, args []string, extraEnv map[string]string) ([]byte, error) {
	cmd := exec.Command(program, args...)
	cmd.Dir = cwd
	if len(extraEnv) > 0 {
		cmd.Env = MergeEnv(os.Environ(), extraEnv)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s %s failed: %w\n%s%s", program, strings.Join(args, " "), err, stderr.String(), stdout.String())
	}
	return stdout.Bytes(), nil
}

// Git runs a git command capturing trimmed stdout.
func Git(cwd string, args ...string) (string, error) {
	return Run(cwd, "git", args, nil, false)
}

// GitInherit runs a git command streaming stdout/stderr.
func GitInherit(cwd string, args ...string) error {
	_, err := Run(cwd, "git", args, nil, true)
	return err
}

// MergeEnv overrides or deletes keys (empty value keeps empty, nil-value not possible;
// use RemoveEnvKeys when deletion is needed).
func MergeEnv(base []string, extra map[string]string) []string {
	merged := make([]string, 0, len(base)+len(extra))
	overrides := make(map[string]string, len(extra))
	for k, v := range extra {
		overrides[k] = v
	}
	seen := make(map[string]bool, len(extra))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			merged = append(merged, entry)
			continue
		}
		if v, exists := overrides[k]; exists {
			merged = append(merged, k+"="+v)
			seen[k] = true
			continue
		}
		merged = append(merged, entry)
	}
	for k, v := range overrides {
		if !seen[k] {
			merged = append(merged, k+"="+v)
		}
	}
	return merged
}

// SHA256Bytes returns the lowercase hex SHA-256 digest of data.
func SHA256Bytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SHA256File returns the lowercase hex SHA-256 digest of a file.
func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CopyFile copies src to dst preserving file mode permissions.
func CopyFile(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// ReadJSON reads and unmarshals a JSON file.
func ReadJSON(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

// WriteJSON marshals v with 2-space indentation and trailing newline.
func WriteJSON(path string, v any, perm os.FileMode) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), perm)
}

// WriteGitHubOutput appends single-line key=value pairs to GITHUB_OUTPUT if set,
// and optionally prints them as JSON to stdout.
func WriteGitHubOutput(values map[string]any, printJSON bool) error {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var lines strings.Builder
	for _, k := range keys {
		v := fmt.Sprint(values[k])
		if strings.ContainsAny(v, "\r\n") {
			return errors.New("Multiline workflow output is forbidden.")
		}
		lines.WriteString(k)
		lines.WriteByte('=')
		lines.WriteString(v)
		lines.WriteByte('\n')
	}
	if outPath := os.Getenv("GITHUB_OUTPUT"); outPath != "" {
		f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		_, wErr := f.WriteString(lines.String())
		cErr := f.Close()
		if wErr != nil {
			return wErr
		}
		if cErr != nil {
			return cErr
		}
	}
	if printJSON {
		data, err := json.Marshal(values)
		if err != nil {
			return err
		}
		fmt.Println(string(data))
	}
	return nil
}

// FindRepoRoot walks upward from start looking for .github/baidu-upstream-version.
func FindRepoRoot(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".github", "baidu-upstream-version")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("repository root not found from %s", start)
		}
		dir = parent
	}
}
