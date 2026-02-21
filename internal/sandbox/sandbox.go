package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Sandbox manages an isolated git clone for making code changes.
type Sandbox struct {
	baseDir    string
	repoDir    string
	branch     string
	repoURL    string
	ghToken    string
	ghOwner    string
}

type Config struct {
	BaseDir string
	Token   string
	Owner   string
}

// New creates a sandbox for a specific repo and branch.
func New(cfg Config, repo, branch string) *Sandbox {
	var repoURL string
	if cfg.Token != "" {
		repoURL = fmt.Sprintf("https://x-access-token:%s@github.com/%s/%s.git", cfg.Token, cfg.Owner, repo)
	} else {
		repoURL = fmt.Sprintf("https://github.com/%s/%s.git", cfg.Owner, repo)
	}
	return &Sandbox{
		baseDir: cfg.BaseDir,
		repoDir: filepath.Join(cfg.BaseDir, repo, branch),
		branch:  branch,
		repoURL: repoURL,
		ghToken: cfg.Token,
		ghOwner: cfg.Owner,
	}
}

// HasToken returns true if the sandbox was configured with a GitHub token.
func (s *Sandbox) HasToken() bool {
	return s.ghToken != ""
}

// Dir returns the path to the sandbox working directory.
func (s *Sandbox) Dir() string {
	return s.repoDir
}

// Setup clones the repo and creates the branch.
func (s *Sandbox) Setup(ctx context.Context, baseBranch string) error {
	if err := os.MkdirAll(filepath.Dir(s.repoDir), 0o755); err != nil {
		return fmt.Errorf("creating sandbox directory: %w", err)
	}

	// Clean up any previous sandbox
	os.RemoveAll(s.repoDir)

	// Shallow clone the default branch
	if err := s.run(ctx, filepath.Dir(s.repoDir), "git", "clone", "--depth=1", "--branch", baseBranch, s.repoURL, filepath.Base(s.repoDir)); err != nil {
		return fmt.Errorf("cloning repo: %w", err)
	}

	// Create the fix branch
	if err := s.run(ctx, s.repoDir, "git", "checkout", "-b", s.branch); err != nil {
		return fmt.Errorf("creating branch: %w", err)
	}

	// Configure git identity
	if err := s.run(ctx, s.repoDir, "git", "config", "user.name", "sentry-agent"); err != nil {
		return err
	}
	if err := s.run(ctx, s.repoDir, "git", "config", "user.email", "sentry-agent@noreply.github.com"); err != nil {
		return err
	}

	return nil
}

// ReadFile reads a file from the sandbox.
func (s *Sandbox) ReadFile(_ context.Context, path string) (string, error) {
	fullPath := filepath.Join(s.repoDir, path)
	content, err := os.ReadFile(fullPath)
	if err != nil {
		return "", fmt.Errorf("reading file %s: %w", path, err)
	}
	return string(content), nil
}

// WriteFile writes a file in the sandbox.
func (s *Sandbox) WriteFile(_ context.Context, path, content string) error {
	fullPath := filepath.Join(s.repoDir, path)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return fmt.Errorf("creating directory for %s: %w", path, err)
	}
	return os.WriteFile(fullPath, []byte(content), 0o644)
}

// SearchCode searches for a pattern in the sandbox using ripgrep or grep.
func (s *Sandbox) SearchCode(ctx context.Context, query string, maxResults int) (string, error) {
	// Try ripgrep first, fall back to grep
	var cmd *exec.Cmd
	if _, err := exec.LookPath("rg"); err == nil {
		cmd = exec.CommandContext(ctx, "rg", "--no-heading", "--line-number", "--max-count", fmt.Sprintf("%d", maxResults), query, s.repoDir)
	} else {
		cmd = exec.CommandContext(ctx, "grep", "-rn", "--max-count", fmt.Sprintf("%d", maxResults), query, s.repoDir)
	}

	out, err := cmd.CombinedOutput()
	if err != nil {
		// grep/rg returns exit 1 when no match
		if len(out) == 0 {
			return "No matches found.", nil
		}
	}

	// Strip the sandbox dir prefix from results for cleaner output
	result := strings.ReplaceAll(string(out), s.repoDir+"/", "")
	return result, nil
}

// ListFiles lists files matching a glob pattern.
func (s *Sandbox) ListFiles(ctx context.Context, pattern string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "find", s.repoDir, "-type", "f", "-name", pattern, "-not", "-path", "*/.git/*")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("listing files: %w", err)
	}

	var files []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			files = append(files, strings.TrimPrefix(line, s.repoDir+"/"))
		}
	}
	return files, nil
}

// Commit stages all changes and commits.
func (s *Sandbox) Commit(ctx context.Context, message string) error {
	if err := s.run(ctx, s.repoDir, "git", "add", "-A"); err != nil {
		return fmt.Errorf("staging changes: %w", err)
	}
	if err := s.run(ctx, s.repoDir, "git", "commit", "-m", message); err != nil {
		return fmt.Errorf("committing: %w", err)
	}
	return nil
}

// Push pushes the branch to the remote.
func (s *Sandbox) Push(ctx context.Context) error {
	if err := s.run(ctx, s.repoDir, "git", "push", "-u", "origin", s.branch); err != nil {
		return fmt.Errorf("pushing: %w", err)
	}
	return nil
}

// Diff returns the diff of staged and unstaged changes.
func (s *Sandbox) Diff(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "diff", "HEAD")
	cmd.Dir = s.repoDir
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return "", fmt.Errorf("getting diff: %w", err)
	}
	return string(out), nil
}

// Cleanup removes the sandbox directory.
func (s *Sandbox) Cleanup() error {
	return os.RemoveAll(s.repoDir)
}

func (s *Sandbox) run(ctx context.Context, dir string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, string(out))
	}
	return nil
}
