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
	"strings"
	"time"

	"github.com/belevtsev/kitsu/v3/internal/localrunner"
	"github.com/belevtsev/kitsu/v3/internal/store"
)

const (
	managedWorktreesDir = "kitsu-worktrees"
	archivedReceiptsDir = "kitsu-receipts"
)

type managedWorktree struct {
	Task    string    `json:"task"`
	Branch  string    `json:"branch"`
	Path    string    `json:"path"`
	Created time.Time `json:"created_at"`
}

func worktreeRecordPath(commonDir, taskID string) string {
	return filepath.Join(commonDir, managedWorktreesDir, taskID+".json")
}

func archivedReceiptPath(commonDir, taskID string) string {
	return filepath.Join(commonDir, archivedReceiptsDir, taskID+".md")
}

func listManagedWorktrees(commonDir string) []managedWorktree {
	entries, err := os.ReadDir(filepath.Join(commonDir, managedWorktreesDir))
	if err != nil {
		return nil
	}
	var out []managedWorktree
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		if wt, err := readManagedWorktree(commonDir, name); err == nil {
			out = append(out, *wt)
		}
	}
	return out
}

func archiveTaskReceipt(ctx context.Context, s *session, taskID string) string {
	md, err := renderMarkdownReceipt(ctx, s, taskID)
	if err != nil || md == "" {
		return ""
	}
	path := archivedReceiptPath(s.repo.CommonDir, taskID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return md
	}
	_ = store.WriteFile(path, []byte(md), 0o600)
	return md
}

func deliverTaskPR(ctx context.Context, s *session, taskID string) (string, error) {
	task := savedWorkflow(s, taskID)
	if task == nil || task.Workflow == nil || !task.Workflow.CreatePR {
		return "", nil
	}
	wt, err := readManagedWorktree(s.repo.CommonDir, taskID)
	if err != nil || wt.Branch == "" {
		return "", failf("cannot open pull request for task %s: no managed branch recorded", taskID)
	}
	body := archiveTaskReceipt(ctx, s, taskID)
	if body == "" {
		body = fmt.Sprintf("Automated Kitsu task `%s`.\n", taskID)
	}
	title := boundedSummary(strings.Join(strings.Fields(task.Request), " "), 72)
	if title == "" {
		title = "Kitsu task " + taskID
	}
	if err := s.repo.PushBranch(ctx, "origin", wt.Branch); err != nil {
		return "", failf("push branch %s: %v", wt.Branch, err)
	}
	url, err := s.repo.CreatePullRequest(ctx, wt.Branch, title, body, task.Workflow.DraftPR)
	if err != nil {
		return "", failf("open pull request for %s: %v", wt.Branch, err)
	}
	return url, nil
}

func appendManagedWorktreeTaskViews(ctx context.Context, s *session, id string, views []uxTaskView) []uxTaskView {
	seen := make(map[string]int, len(views))
	for i := range views {
		seen[views[i].Task] = i
	}
	if r, err := localrunner.Load(s.repo.Root); err == nil {
		for i := range views {
			if r.DriverRunning(views[i].Task) {
				views[i].Running = true
			}
		}
	}
	for _, wt := range listManagedWorktrees(s.repo.CommonDir) {
		if id != "" && wt.Task != id {
			continue
		}
		if idx, exists := seen[wt.Task]; exists {
			views[idx].Branch = wt.Branch
			continue
		}
		wtSession, err := openAt(ctx, s.cfg, wt.Path, true)
		if err != nil {
			continue
		}
		wtViews, err := appendDailyTaskViews(ctx, wtSession, wt.Task, nil)
		if err != nil || len(wtViews) == 0 {
			continue
		}
		v := wtViews[0]
		v.Branch = wt.Branch
		if r, err := localrunner.Load(wtSession.repo.Root); err == nil {
			v.Running = r.DriverRunning(wt.Task)
		}
		views = append(views, v)
	}
	return views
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
	archiveTaskReceipt(ctx, s, taskID)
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
