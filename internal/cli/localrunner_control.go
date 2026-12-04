package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"time"

	"github.com/belevtsev/kitsu/v3/internal/harness"
	"github.com/belevtsev/kitsu/v3/internal/localrunner"
)

func workCommand() uxCommand {
	base := workflowCommand()
	var flags []uxFlag
	for _, f := range base.flags {
		if f.name == "local" || f.name == "release" {
			continue
		}
		flags = append(flags, f)
	}
	return uxCommand{
		path:     "work",
		args:     "<request> | --resume <task>",
		summary:  "Run an unattended local task end-to-end without babysitting",
		operands: base.operands,
		flags:    flags,
		examples: []string{
			`kitsu work "Fix CSV quoting" --commit`,
			`kitsu work "Add retry metrics" --detach --max-tokens 200000`,
			"kitsu work --resume task-abc12345",
		},
		run: runLocalWork,
	}
}

func runLocalWork(ctx context.Context, cfg Config, args []string) error {
	return runConfiguredWorkflow(ctx, cfg, append([]string{"--local"}, args...))
}

func taskLogsCommand() uxCommand {
	return uxCommand{
		path:    "task logs",
		args:    "<task>",
		summary: "Read or follow the live driver and worker logs of a local task run",
		flags: []uxFlag{
			uxOption("follow", "", "stream new log lines until the local task finishes"),
			uxOption("worker", "", "read the active or latest worker supervisor log instead of the driver log"),
		},
		examples: []string{
			"kitsu task logs fix-login",
			"kitsu task logs fix-login --follow",
			"kitsu task logs fix-login --worker --follow",
		},
		run: runTaskLogs,
	}
}

func taskStopCommand() uxCommand {
	return uxCommand{
		path:    "task stop",
		args:    "<task>",
		summary: "Cleanly stop a running local task driver and its active worker",
		flags: []uxFlag{
			uxOption("json", "", "print machine-readable JSON"),
		},
		examples: []string{
			"kitsu task stop fix-login",
			"kitsu task stop fix-login --json",
		},
		run: runTaskStop,
	}
}

func startDetachedLocalRun(s *session, o workflowOptions) error {
	r, ok := s.workflowRunner.(*localrunner.Runner)
	if !ok {
		return usagef("--detach is supported only for local runs")
	}
	alreadyRunning := r.DriverRunning(o.id)
	var logPath string
	var err error
	if alreadyRunning {
		logPath, _ = r.LogPaths(o.id, "")
	} else {
		logPath, err = r.StartDetached(o.id)
		if err != nil {
			return failf("start detached local run: %v", err)
		}
	}
	if o.json {
		return printJSON(s.cfg, map[string]any{
			"task":            o.id,
			"detached":        true,
			"already_running": alreadyRunning,
			"log":             logPath,
			"logs":            []string{"kitsu", "task", "logs", o.id, "--follow"},
			"stop":            []string{"kitsu", "task", "stop", o.id},
		})
	}
	if alreadyRunning {
		fmt.Fprintf(s.cfg.Out, "Kitsu task %s is already running in the background.\n", o.id)
	} else {
		fmt.Fprintf(s.cfg.Out, "Kitsu task %s started in the background.\n", o.id)
	}
	fmt.Fprintf(s.cfg.Out, "Follow logs: kitsu task logs %s --follow\n", o.id)
	fmt.Fprintf(s.cfg.Out, "Stop run:    kitsu task stop %s\n", o.id)
	return nil
}

func runTaskLogs(ctx context.Context, cfg Config, args []string) error {
	f := newFlags("task logs")
	follow := f.Bool("follow", false, "")
	worker := f.Bool("worker", false, "")
	p, err := parseArgs(f, args)
	if err != nil {
		return err
	}
	if len(p.pos) != 1 || p.dash || !validHarnessID(p.pos[0]) {
		return usagef("task logs requires one valid task ID")
	}
	id := p.pos[0]
	s, err := open(ctx, cfg, true)
	if err != nil {
		return err
	}
	if s, _, err = resolveTaskWorktree(ctx, s, id); err != nil {
		return failf("open task worktree: %v", err)
	}
	task, err := loadLocalTask(s, id)
	if err != nil {
		return err
	}
	r, err := localrunner.Load(s.repo.Root)
	if err != nil {
		return failf("%v", err)
	}
	path := selectLocalLogPath(r, id, task, *worker)
	if !*follow {
		return dumpLogFile(cfg.Out, path, id)
	}
	return followLocalLog(ctx, cfg.Out, s, r, id, *worker)
}

func runTaskStop(ctx context.Context, cfg Config, args []string) error {
	f := newFlags("task stop")
	asJSON := f.Bool("json", false, "")
	p, err := parseArgs(f, args)
	if err != nil {
		return err
	}
	if len(p.pos) != 1 || p.dash || !validHarnessID(p.pos[0]) {
		return usagef("task stop requires one valid task ID")
	}
	id := p.pos[0]
	s, err := open(ctx, cfg, true)
	if err != nil {
		return err
	}
	if s, _, err = resolveTaskWorktree(ctx, s, id); err != nil {
		return failf("open task worktree: %v", err)
	}
	task, err := loadLocalTask(s, id)
	if err != nil {
		return err
	}
	r, err := localrunner.Load(s.repo.Root)
	if err != nil {
		return failf("%v", err)
	}
	active := ""
	if task.Workflow.Active != nil {
		active = task.Workflow.Active.ID
	}
	stopped, err := r.RequestStop(ctx, id, active)
	if err != nil {
		return failf("stop task %s: %v", id, err)
	}
	if stopped {
		_ = reconcileStoppedLocalAttempt(ctx, s, r, id)
	}
	if *asJSON {
		return printJSON(cfg, map[string]any{"task": id, "stopped": stopped})
	}
	if stopped {
		fmt.Fprintf(cfg.Out, "Stopped local task %s. Resume later with: kitsu task run --resume %s\n", id, id)
	} else {
		fmt.Fprintf(cfg.Out, "Local task %s is not currently running.\n", id)
	}
	return nil
}

func loadLocalTask(s *session, id string) (*harness.Task, error) {
	l, err := readOnlyStageLedger(s.repo.GitDir)
	if err != nil {
		return nil, failf("read task ledger: %v", err)
	}
	defer l.close()
	task, err := readWorkflow(l, id)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, failf("there is no saved task %s", id)
		}
		return nil, failf("read task %s: %v", id, err)
	}
	if task.Workflow.Profile != localrunner.Profile {
		return nil, failf("task %s is not a local runner task", id)
	}
	return task, nil
}

func latestLocalAttemptID(t *harness.Task) string {
	if t == nil || t.Workflow == nil {
		return ""
	}
	if t.Workflow.Active != nil {
		return t.Workflow.Active.ID
	}
	if n := len(t.Workflow.Attempts); n > 0 {
		return t.Workflow.Attempts[n-1].ID
	}
	return ""
}

func selectLocalLogPath(r *localrunner.Runner, id string, task *harness.Task, worker bool) string {
	driverLog, attemptLog := r.LogPaths(id, latestLocalAttemptID(task))
	if worker {
		return attemptLog
	}
	if _, err := os.Stat(driverLog); err == nil {
		return driverLog
	}
	if attemptLog != "" {
		return attemptLog
	}
	return driverLog
}

func dumpLogFile(out io.Writer, path, id string) error {
	if path == "" {
		fmt.Fprintf(out, "No local logs recorded for task %s yet.\n", id)
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(out, "No local logs recorded for task %s yet.\n", id)
		return nil
	}
	if err != nil {
		return failf("read log %s: %v", path, err)
	}
	_, err = out.Write(data)
	return err
}

func followLocalLog(ctx context.Context, out io.Writer, s *session, r *localrunner.Runner, id string, worker bool) error {
	var currentPath string
	var offset int64
	drain := func() string {
		task := savedWorkflow(s, id)
		path := selectLocalLogPath(r, id, task, worker)
		if path != "" && path != currentPath {
			currentPath, offset = path, 0
		}
		if currentPath != "" {
			offset = copyLogDelta(out, currentPath, offset)
		}
		return latestLocalAttemptID(task)
	}
	for {
		attempt := drain()
		if !r.DriverRunning(id) && !r.AttemptRunning(attempt) {
			drain()
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func copyLogDelta(out io.Writer, path string, offset int64) int64 {
	f, err := os.Open(path)
	if err != nil {
		return offset
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.Size() <= offset {
		return offset
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return offset
	}
	n, _ := io.Copy(out, f)
	return offset + n
}

func reconcileStoppedLocalAttempt(ctx context.Context, s *session, r *localrunner.Runner, id string) error {
	task := savedWorkflow(s, id)
	if task == nil || task.Workflow == nil || task.Workflow.Active == nil {
		return nil
	}
	a := task.Workflow.Active
	deadline := time.Now().Add(5 * time.Second)
	for r.AttemptRunning(a.ID) && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	_, got, err := r.Status(ctx, a.ID, a.Binding)
	if err != nil || got.Status == "running" || !got.Stopped || !got.Release {
		return err
	}
	l, err := openStageLedgerWait(ctx, s, ledgerWait)
	if err != nil {
		return err
	}
	defer l.close()
	t, err := readWorkflow(l, id)
	if err != nil || t.Workflow == nil || t.Workflow.Active == nil || t.Workflow.Active.ID != a.ID {
		return err
	}
	finishWorkflowAttempt(t, "stopped")
	t.Generation++
	t.Workflow.Problem = "runner stopped without a completed result" + workflowStopReason(got)
	return l.write(harnessFile(t.ID), t)
}

func isWorkResumeFlagAllowed(name string) bool {
	return slices.Contains([]string{"resume", "retry", "release", "rework-limit", "max-tokens", "json", "include", "approve-assertion", "detach", "local", "pr", "draft", "notify", "on-done"}, name)
}

func sendWorkflowNotifications(ctx context.Context, s *session, taskID string, step workflowStep) {
	t := savedWorkflow(s, taskID)
	if t == nil || t.Workflow == nil || (!t.Workflow.Notify && len(t.Workflow.OnDone) == 0) {
		return
	}
	branch := ""
	if wt, err := readManagedWorktree(s.repo.CommonDir, taskID); err == nil {
		branch = wt.Branch
	}
	status := step.view.Next
	msg := fmt.Sprintf("Task %s finished (%s)", taskID, status)
	if step.prURL != "" {
		msg += " · " + step.prURL
	} else if branch != "" {
		msg += " · branch " + branch
	}
	if t.Workflow.Notify {
		_ = localrunner.Notify(ctx, "Kitsu", msg)
	}
	if len(t.Workflow.OnDone) > 0 {
		env := []string{
			"KITSU_TASK_ID=" + taskID,
			"KITSU_TASK_STATUS=" + status,
			"KITSU_TASK_BRANCH=" + branch,
			"KITSU_TASK_PR_URL=" + step.prURL,
			fmt.Sprintf("KITSU_TASK_TOKENS=%d", t.Workflow.TotalTokens()),
		}
		if err := localrunner.RunDoneHook(ctx, s.repo.Root, t.Workflow.OnDone, env); err != nil {
			fmt.Fprintf(s.cfg.Err, "kitsu: --on-done hook failed: %v\n", err)
		}
	}
}
