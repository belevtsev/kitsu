package gitx

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWorktreeAddListRemoveAndIgnored(t *testing.T) {
	dir := newRepo(t)
	write(t, dir, ".gitignore", "node_modules/\n")
	write(t, dir, "a.txt", "hello\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "init")

	repo, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !repo.IsIgnored(t.Context(), "node_modules") || repo.IsIgnored(t.Context(), "a.txt") {
		t.Fatalf("unexpected IsIgnored results")
	}
	if err := repo.ValidateBranchName(t.Context(), "../bad"); err == nil {
		t.Fatal("accepted invalid branch name")
	}

	wtPath := filepath.Join(t.TempDir(), "wt")
	if err := repo.WorktreeAdd(t.Context(), wtPath, "feat/wt-test", "HEAD"); err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}
	list, err := repo.Worktrees(t.Context())
	if err != nil {
		t.Fatalf("Worktrees: %v", err)
	}
	if !slices.ContainsFunc(list, func(w Worktree) bool { return w.Branch == "feat/wt-test" }) {
		t.Fatalf("Worktrees did not include feat/wt-test: %+v", list)
	}
	write(t, wtPath, "b.txt", "from wt\n")
	git(t, wtPath, "add", "b.txt")
	git(t, wtPath, "commit", "-qm", "worktree commit")

	if err := repo.WorktreeRemove(t.Context(), wtPath); err != nil {
		t.Fatalf("WorktreeRemove: %v", err)
	}
	if _, err := os.Stat(wtPath); err == nil {
		t.Fatalf("worktree directory still exists after removal")
	}
	if got := git(t, dir, "rev-parse", "--verify", "refs/heads/feat/wt-test"); got == "" {
		t.Fatal("branch was not preserved after worktree removal")
	}
}
