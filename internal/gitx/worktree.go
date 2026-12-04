package gitx

import (
	"context"
	"fmt"
	"strings"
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
