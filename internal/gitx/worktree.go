package gitx

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/belevtsev/kitsu/v3/internal/proc"
)

// Worktree describes one Git working tree reported by `git worktree list`.
type Worktree struct {
	Path   string
	Branch string
}

// ValidateBranchName verifies that name is a legal Git branch name.
func (r *Repo) ValidateBranchName(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" || strings.HasPrefix(name, "-") {
		return fmt.Errorf("invalid branch name %q", name)
	}
	if _, err := r.git(ctx, nil, "check-ref-format", "--branch", name); err != nil {
		return fmt.Errorf("invalid branch name %q", name)
	}
	return nil
}

// WorktreeAdd creates a linked working tree at path on a new branch created
// from startPoint (default HEAD).
func (r *Repo) WorktreeAdd(ctx context.Context, path, branch, startPoint string) error {
	if err := r.ValidateBranchName(ctx, branch); err != nil {
		return err
	}
	if startPoint == "" {
		startPoint = "HEAD"
	}
	_, err := r.git(ctx, nil, "worktree", "add", "-b", branch, path, startPoint)
	return err
}

// WorktreeRemove removes a clean linked working tree at path without forcing.
func (r *Repo) WorktreeRemove(ctx context.Context, path string) error {
	_, err := r.git(ctx, nil, "worktree", "remove", path)
	return err
}

// Worktrees returns all working trees linked to this repository.
func (r *Repo) Worktrees(ctx context.Context) ([]Worktree, error) {
	out, err := r.git(ctx, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var list []Worktree
	var cur Worktree
	flush := func() {
		if cur.Path != "" {
			list = append(list, cur)
			cur = Worktree{}
		}
	}
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "worktree "):
			flush()
			cur.Path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch "):
			cur.Branch = strings.TrimPrefix(strings.TrimPrefix(line, "branch "), "refs/heads/")
		}
	}
	flush()
	return list, nil
}

// IsIgnored reports whether rel matches Git's ignore rules in this repository.
func (r *Repo) IsIgnored(ctx context.Context, rel string) bool {
	_, err := r.git(ctx, nil, "check-ignore", "--no-index", "--", rel)
	return err == nil
}

// PushBranch pushes branch to remote (default "origin") and sets upstream tracking.
func (r *Repo) PushBranch(ctx context.Context, remote, branch string) error {
	if remote == "" {
		remote = "origin"
	}
	if err := r.ValidateBranchName(ctx, branch); err != nil {
		return err
	}
	_, err := r.git(ctx, nil, "push", "-u", remote, branch)
	return err
}

// CreatePullRequest opens a GitHub pull request for branch using `gh pr create`
// with body delivered on standard input, returning the created PR URL.
func (r *Repo) CreatePullRequest(ctx context.Context, branch, title, body string, draft bool) (string, error) {
	if err := r.ValidateBranchName(ctx, branch); err != nil {
		return "", err
	}
	args := []string{"pr", "create", "--head", branch, "--title", title, "--body-file", "-"}
	if draft {
		args = append(args, "--draft")
	}
	result := proc.Run(ctx, proc.Spec{
		Path: "gh", Args: args, Dir: r.Root, Env: os.Environ(),
		Stdin: strings.NewReader(body), StdoutLimit: 16 << 10, StderrLimit: 16 << 10,
	})
	if result.Err != nil {
		return "", fmt.Errorf("create pull request with gh: %w", result.Err)
	}
	if result.Stopped || result.Overflow || result.Cleanup != nil || result.Code != 0 {
		msg := strings.TrimSpace(string(result.Stderr))
		if msg == "" {
			msg = fmt.Sprintf("exit status %d", result.Code)
		}
		return "", fmt.Errorf("gh pr create failed: %s", msg)
	}
	return strings.TrimSpace(string(result.Stdout)), nil
}
