package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/belevtsev/kitsu/v3/internal/store"
)

const managedWorktreesDir = "kitsu-worktrees"

type managedWorktree struct {
	Task    string    `json:"task"`
	Branch  string    `json:"branch"`
	Path    string    `json:"path"`
	Created time.Time `json:"created_at"`
}

func worktreeRecordPath(commonDir, taskID string) string {
	return filepath.Join(commonDir, managedWorktreesDir, taskID+".json")
}

func readManagedWorktree(commonDir, taskID string) (*managedWorktree, error) {
	if !validHarnessID(taskID) {
		return nil, fs.ErrNotExist
	}
	data, err := os.ReadFile(worktreeRecordPath(commonDir, taskID))
	if err != nil {
		return nil, err
	}
	var wt managedWorktree
	if err := json.Unmarshal(data, &wt); err != nil {
		return nil, err
	}
	if wt.Task != taskID || wt.Path == "" || wt.Branch == "" {
		return nil, fs.ErrNotExist
	}
	return &wt, nil
}

func createTaskWorktree(ctx context.Context, s *session, taskID, branch string) (*session, error) {
	if err := s.repo.ValidateBranchName(ctx, branch); err != nil {
		return nil, usagef("%v", err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, failf("locate cache directory: %v", err)
	}
	canonical, err := filepath.EvalSymlinks(s.repo.CommonDir)
	if err != nil {
		canonical = s.repo.CommonDir
	}
	repoKey := fmt.Sprintf("%x", sha256.Sum256([]byte(canonical)))[:16]
	wtPath := filepath.Join(cache, "kitsu", "worktrees", repoKey, taskID)
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
		return nil, failf("create worktree parent: %v", err)
	}
	if err := s.repo.WorktreeAdd(ctx, wtPath, branch, "HEAD"); err != nil {
		return nil, failf("create worktree for branch %s: %v", branch, err)
	}
	wtSession, err := openAt(ctx, s.cfg, wtPath, true)
	if err != nil {
		_ = s.repo.WorktreeRemove(ctx, wtPath)
		return nil, err
	}
	wt := managedWorktree{Task: taskID, Branch: branch, Path: wtSession.repo.Root, Created: time.Now().UTC()}
	data, err := json.Marshal(wt)
	if err != nil {
		_ = s.repo.WorktreeRemove(ctx, wtPath)
		return nil, err
	}
	recPath := worktreeRecordPath(s.repo.CommonDir, taskID)
	if err := os.MkdirAll(filepath.Dir(recPath), 0o700); err != nil {
		_ = s.repo.WorktreeRemove(ctx, wtPath)
		return nil, err
	}
	if err := store.WriteFile(recPath, data, 0o600); err != nil {
		_ = s.repo.WorktreeRemove(ctx, wtPath)
		return nil, err
	}
	return wtSession, nil
}

func resolveTaskWorktree(ctx context.Context, s *session, taskID string) (*session, *managedWorktree, error) {
	if savedWorkflow(s, taskID) != nil {
		return s, nil, nil
	}
	wt, err := readManagedWorktree(s.repo.CommonDir, taskID)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil, nil
	}
	if err != nil {
		return s, nil, err
	}
	if _, err := os.Stat(wt.Path); err != nil {
		return s, nil, nil
	}
	wtSession, err := openAt(ctx, s.cfg, wt.Path, true)
	if err != nil {
		return s, nil, err
	}
	return wtSession, wt, nil
}

// autoCleanTaskWorktree removes a Kitsu-managed temporary worktree once its
// task finishes done, leaving the committed Git branch intact. If the task
// paused or failed, or has uncommitted edits, the worktree stays on disk so
// `--resume` continues seamlessly.
func autoCleanTaskWorktree(ctx context.Context, s *session, taskID string, quiet bool) {
	wt, err := readManagedWorktree(s.repo.CommonDir, taskID)
	if err != nil {
		return
	}
	mainRoot := filepath.Dir(s.repo.CommonDir)
	if filepath.Base(s.repo.CommonDir) != ".git" {
		return
	}
	// Leave the worktree directory before deleting it (required on Windows).
	if wd, err := os.Getwd(); err == nil {
		if wdReal, err := filepath.EvalSymlinks(wd); err == nil {
			if wtReal, err := filepath.EvalSymlinks(wt.Path); err == nil && wdReal == wtReal {
				_ = os.Chdir(mainRoot)
			}
		}
	}
	mainSession, err := openAt(ctx, s.cfg, mainRoot, true)
	if err != nil {
		return
	}
	if err := mainSession.repo.WorktreeRemove(ctx, wt.Path); err != nil {
		if !quiet {
			fmt.Fprintf(s.cfg.Err, "kitsu: kept worktree %s (%v)\n", wt.Path, err)
		}
		return
	}
	_ = os.Remove(worktreeRecordPath(s.repo.CommonDir, taskID))
	if !quiet {
		fmt.Fprintf(s.cfg.Err, "Cleaned up worktree; branch %s is ready.\n", wt.Branch)
	}
}
