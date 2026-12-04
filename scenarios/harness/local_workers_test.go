package harness_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/belevtsev/kitsu/v3/internal/kitsutest"
)

var (
	completed = map[string]any{"status": "complete", "note": "Done as asked."}
	approved  = map[string]any{"decision": "approve", "note": "The change does what was asked.", "findings": []string{}}
)

// In localRunRoles the developer is Codex and the reviewer is Claude Code.
func TestLocalRunSendsFailedChecksAndFindingsBackToTheDeveloper(t *testing.T) {
	r := localRunRepo(t, kitsutest.Demo(t))
	r.Setenv("GITHUB_TOKEN", "a secret of another service")
	r.Setenv("CLAUDECODE", "1")
	calls := scriptHosts(t, r, map[string][]hostTurn{
		"codex": {
			{Write: map[string]string{"src/app.txt": "broken\n", "src/hello.txt": "hello", "build/out.bin": "built"}, Result: completed},
			{Write: map[string]string{"src/app.txt": "ok\n"}, Result: completed},
			{Write: map[string]string{"src/hello.txt": "hello\n"}, Result: completed},
		},
		"claude": {
			{Diff: true, Result: map[string]any{"decision": "findings", "note": "One defect.", "findings": []string{"test: src/hello.txt has no final newline"}}},
			{Diff: true, Result: approved},
		},
	})
	got := r.Kitsu("task", "run", "--local", "Add a greeting", "--id", "greeting", "--entry", "implement", "--require-review")
	if got.Code != 0 || !strings.Contains(got.Output(), "next done") {
		t.Fatalf("the run did not end verified and reviewed, exit %d:\n%s", got.Code, got.Output())
	}
	if r.Read("src/app.txt") != "ok\n" || r.Read("src/hello.txt") != "hello\n" {
		t.Errorf("the worktree does not hold the repaired change: %q, %q", r.Read("src/app.txt"), r.Read("src/hello.txt"))
	}
	if r.Exists("build/out.bin") {
		t.Error("a file that git ignores in the private copy was imported")
	}

	developer, reviewer := calls("codex"), calls("claude")
	if len(developer) != 3 || len(reviewer) != 2 {
		t.Fatalf("want 3 developer and 2 reviewer starts, got %d and %d:\n%s", len(developer), len(reviewer), got.Output())
	}
	if !strings.Contains(developer[0].Prompt, "Fix the code, not the gate") || !strings.Contains(reviewer[0].Prompt, "weakened or removed") {
		t.Errorf("the workers were not told to leave the checks as strong as they were:\n%s\n%s", developer[0].Prompt, reviewer[0].Prompt)
	}
	if !strings.Contains(developer[1].Prompt, "failed_assertion") || !strings.Contains(developer[1].Prompt, "failed_logs") || !strings.Contains(developer[2].Prompt, "has no final newline") {
		t.Errorf("a repair was not told what failed with its check output:\n%s\n%s", developer[1].Prompt, developer[2].Prompt)
	}
	if !strings.Contains(reviewer[0].Prompt, "review_diff_text") || !strings.Contains(reviewer[0].Prompt, "+hello") {
		t.Errorf("the reviewer did not receive an inline unified diff:\n%s", reviewer[0].Prompt)
	}
	for _, call := range append(developer, reviewer...) {
		names := strings.ToUpper(strings.Join(call.Env, " ")) // Windows spells it Path.
		if strings.HasPrefix(call.Dir, r.Dir) || strings.Contains(names, "GITHUB_TOKEN") || strings.Contains(names, "CLAUDECODE") || !slices.Contains(strings.Fields(names), "PATH") {
			t.Errorf("a worker ran in the worktree or inherited more than the passed variables: %s %v", call.Dir, call.Env)
		}
	}
	if args := strings.Join(developer[0].Args, " "); !strings.HasPrefix(args, "exec --cd ") || !strings.Contains(args, "--sandbox workspace-write") {
		t.Errorf("the developer was not started to write in its copy: %s", args)
	}
	if args := strings.Join(reviewer[0].Args, " "); !strings.Contains(args, "--permission-mode plan") || !strings.Contains(args, "--setting-sources user") {
		t.Errorf("the reviewer was not started read-only with the user's settings alone: %s", args)
	}
	// The private copy can read the objects of the project, so the comparison
	// that the assignment names runs there.
	if !strings.Contains(reviewer[1].Diff, "+hello") || strings.HasPrefix(reviewer[1].Diff, "failed") {
		t.Errorf("the reviewer could not run the comparison of its assignment:\n%s", reviewer[1].Diff)
	}
	if show := r.Kitsu("task", "show", "greeting"); !strings.Contains(show.Output(), "repository checks: passed (runner: local)") {
		t.Errorf("the saved task lost its local evidence:\n%s", show.Output())
	}
	receipt := r.Kitsu("task", "receipt", "greeting", "--markdown")
	for _, want := range []string{
		"Runner-signed review (runner: local) has no open findings.",
		"| `unit` | Passed |",
		"| `lint` | Passed |",
	} {
		if receipt.Code != 0 || !strings.Contains(receipt.Stdout, want) {
			t.Errorf("receipt missing %q (exit %d):\n%s", want, receipt.Code, receipt.Output())
		}
	}
	// Passing local-run checks must satisfy the Git gate for a plain git commit.
	if init := r.Kitsu("init"); init.Code != 0 {
		t.Fatalf("kitsu init failed: %s", init.Output())
	}
	r.Git("add", "-A")
	r.Git("commit", "-m", "Add greeting")
	if afterCommit := r.Kitsu("task", "receipt", "greeting", "--markdown"); afterCommit.Code != 0 || !strings.Contains(afterCommit.Stdout, "Verified commit `") {
		t.Errorf("receipt did not link plain git commit (exit %d):\n%s", afterCommit.Code, afterCommit.Output())
	}
}

func TestLocalRunRefusesAWorkerThatChangesProtectedPaths(t *testing.T) {
	for name, write := range map[string]map[string]string{
		"host settings":        {".claude/settings.json": `{"permissions":{"allow":["Bash"]}}`, "src/hello.txt": "hello\n"},
		"the check policy":     {"kitsu.toml": "version = 1\n", "src/hello.txt": "hello\n"},
		"the role assignments": {"kitsu-roles.toml": "version = 2\n"},
		"a change record":      {"openspec/changes/greeting/proposal.md": "# Greeting\n", "src/hello.txt": "hello\n"},
	} {
		t.Run(name, func(t *testing.T) {
			r := localRunRepo(t, kitsutest.Demo(t))
			before := r.Git("status", "--porcelain", "--ignored")
			write["../outside.txt"] = "written beside the private copy\n"
			calls := scriptHosts(t, r, map[string][]hostTurn{"codex": {{Write: write, Result: completed}}})
			got := r.Kitsu("task", "run", "--local", "Add a greeting", "--id", "refused", "--entry", "implement")
			if got.Code == 0 || !strings.Contains(got.Output(), "invalid or protected path") {
				t.Fatalf("a change to %s was not refused, exit %d:\n%s", name, got.Code, got.Output())
			}
			if after := r.Git("status", "--porcelain", "--ignored"); after != before || r.Exists("src/hello.txt") {
				t.Errorf("the refused result changed the worktree:\n%s", after)
			}
			if len(calls("codex")) != 1 {
				t.Errorf("want one developer start, got %d", len(calls("codex")))
			}
		})
	}
}

func TestLocalRunSupportsArchitectTestWriterAndOnDoneHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script on-done hook")
	}
	r := kitsutest.Demo(t)
	r.Write("unit.sh", "#!/bin/sh\ngrep -q hello src/app.txt\n")
	r.Write("kitsu-roles.toml", localRunRoles+"[paths]\ntests = [\"tests/**\"]\n")
	r.Git("add", "-A")
	r.Git("commit", "-qm", "Prepare planned local run")
	r.Setenv("LOCALAPPDATA", r.Home+"/cache")
	approveCIRepo(t, r)

	hookOut := filepath.Join(t.TempDir(), "hook.env")
	hookScript := filepath.Join(t.TempDir(), "on-done.sh")
	if err := os.WriteFile(hookScript, []byte("#!/bin/sh\nprintf '%s|%s|%s\\n' \"$KITSU_TASK_ID\" \"$KITSU_TASK_STATUS\" \"$KITSU_TASK_TOKENS\" > "+hookOut+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	plan := map[string]any{
		"status": "complete",
		"note":   "Plan greeting update.",
		"plan": map[string]any{
			"code_paths": []string{"src/app.txt"},
			"test_paths": []string{"tests/greet.txt"},
			"baseline":   "fail",
			"shared":     []any{},
		},
	}
	qe := map[string]any{
		"status": "complete",
		"note":   "Added greeting test spec.",
		"assertion": map[string]any{
			"argv":    []string{"sh", "unit.sh"},
			"expect":  "src/app.txt contains hello",
			"test_id": "unit",
		},
	}
	calls := scriptHosts(t, r, map[string][]hostTurn{
		"codex": {
			{Result: plan},
			{Write: map[string]string{"src/app.txt": "hello\n"}, Result: completed},
		},
		"claude": {
			{Write: map[string]string{"tests/greet.txt": "expect hello\n"}, Result: qe},
			{Diff: true, Result: approved},
		},
	})

	got := r.Kitsu("work", "Add hello to app", "--id", "planned", "--entry", "plan", "--on-done", hookScript)
	if got.Code != 0 || !strings.Contains(got.Output(), "next done") {
		t.Fatalf("planned local run failed, exit %d:\n%s", got.Code, got.Output())
	}
	if len(calls("codex")) != 2 || len(calls("claude")) != 2 {
		t.Fatalf("want 2 codex (architect+developer) and 2 claude (qe+reviewer) calls, got %d and %d", len(calls("codex")), len(calls("claude")))
	}
	if r.Read("src/app.txt") != "hello\n" || r.Read("tests/greet.txt") != "expect hello\n" {
		t.Fatalf("expected planned edits imported: app=%q test=%q", r.Read("src/app.txt"), r.Read("tests/greet.txt"))
	}
	hookData, err := os.ReadFile(hookOut)
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(hookData)), "planned|done|440") {
		t.Fatalf("--on-done hook did not record expected env: %q (err=%v)", string(hookData), err)
	}
}

// Codex 0.171.0 sets both variables for every command of a chat, and keeps
// the Git directory read-only there: Kitsu cannot write the records of a task,
// and an agent cannot sign in.
func TestLocalRunIsRefusedInsideTheSandboxOfACodexChat(t *testing.T) {
	r := localRunRepo(t, kitsutest.Demo(t))
	calls := scriptHosts(t, r, nil)
	if got := r.Kitsu("task", "run", "--local", "Verify the demo", "--id", "outside", "--entry", "verify"); got.Code != 0 {
		t.Fatalf("the checks did not run outside the sandbox, exit %d:\n%s", got.Code, got.Output())
	}
	r.Setenv("CODEX_SANDBOX", "seatbelt")
	r.Setenv("CODEX_SANDBOX_NETWORK_DISABLED", "1")
	for name, args := range map[string][]string{
		"a run with agents":     {"--local", "Add a greeting", "--id", "sandboxed"},
		"a run of the checks":   {"--local", "Verify the demo", "--id", "sandboxed", "--entry", "verify"},
		"a resume of a run":     {"--resume", "outside"},
		"a reply for a chat":    {"--local", "Add a greeting", "--id", "sandboxed", "--json"},
		"a resume with a reply": {"--resume", "outside", "--json"},
	} {
		got := r.Kitsu(append([]string{"task", "run"}, args...)...)
		if got.Code != 1 || !strings.Contains(got.Output(), "Run the same command in your own terminal") {
			t.Errorf("%s was not refused in the sandbox, exit %d:\n%s", name, got.Code, got.Output())
		}
	}
	if show := r.Kitsu("task", "show", "sandboxed"); show.Code == 0 || len(calls("codex"))+len(calls("claude")) != 0 {
		t.Fatalf("a refused run saved a task or started a host:\n%s", show.Output())
	}
}

func TestLocalRunExplainsUncommittedDeclaration(t *testing.T) {
	r := localRunRepo(t, kitsutest.Demo(t))
	r.Write("kitsu.toml", kitsutest.DemoDeclaration+"\n[[check]]\nid = \"extra\"\nrun = [\"sh\", \"lint.sh\"]\n")
	approveCIRepo(t, r)
	got := r.Kitsu("task", "run", "--local", "Verify the demo", "--id", "uncommitted", "--entry", "verify")
	if got.Code == 0 || !strings.Contains(got.Output(), "commit kitsu.toml") {
		t.Fatalf("uncommitted kitsu.toml did not give actionable guidance, exit %d:\n%s", got.Code, got.Output())
	}
}

func TestLocalRunSuppliesSelectedSkillsToWorkers(t *testing.T) {
	r := kitsutest.Demo(t)
	r.Write(".agents/skills/greet-style/SKILL.md", "---\nname: greet-style\ndescription: Format greetings cleanly.\n---\nAlways greet politely.\n")
	r.Write("kitsu-roles.toml", strings.Replace(localRunRoles, "[roles.developer]\nhost = \"codex\"\n", "[roles.developer]\nhost = \"codex\"\nskills = [\"greet-style\"]\n", 1))
	r.Git("add", "-A")
	r.Git("commit", "-qm", "Add developer skill")
	r.Setenv("LOCALAPPDATA", r.Home+"/cache")
	approveCIRepo(t, r)

	calls := scriptHosts(t, r, map[string][]hostTurn{
		"codex":  {{Write: map[string]string{"src/hello.txt": "hello\n"}, Result: completed}},
		"claude": {{Diff: true, Result: approved}},
	})
	got := r.Kitsu("task", "run", "--local", "Add a greeting", "--id", "skilled")
	if got.Code != 0 || !strings.Contains(got.Output(), "next done") {
		t.Fatalf("skilled local run failed, exit %d:\n%s", got.Code, got.Output())
	}
	dev := calls("codex")
	if len(dev) != 1 || !strings.Contains(dev[0].Prompt, "selected_skills") || !strings.Contains(dev[0].Prompt, "Always greet politely.") {
		t.Fatalf("local developer did not receive verified selected skill:\n%v", dev)
	}
}

func TestLocalRunHandlesSymlinksAndSharedIgnoredDeps(t *testing.T) {
	r := kitsutest.Demo(t)
	r.Write(".gitignore", "build/\ndeps/\n")
	r.Write("kitsu.toml", `version = 1

[workspace]
share = ["deps"]

[[check]]
id = "unit"
run = ["sh", "deps/check.sh"]
`)
	r.Write("kitsu-roles.toml", localRunRoles)
	if runtime.GOOS != "windows" {
		if err := os.Symlink("src/app.txt", filepath.Join(r.Dir, "LINK.txt")); err != nil {
			t.Fatal(err)
		}
	}
	r.Git("add", "-A")
	r.Git("commit", "-qm", "Add symlink and shared ignored deps config")
	// Write ignored dependency only in the worktree (not committed in Git).
	r.Write("deps/check.sh", "#!/bin/sh\ngrep -q ok src/app.txt\n")
	r.Setenv("LOCALAPPDATA", r.Home+"/cache")
	approveCIRepo(t, r)

	calls := scriptHosts(t, r, map[string][]hostTurn{
		"codex":  {{Write: map[string]string{"src/hello.txt": "hello\n"}, Result: completed}},
		"claude": {{Diff: true, Result: approved}},
	})
	got := r.Kitsu("task", "run", "--local", "Add a greeting", "--id", "shared-deps")
	if got.Code != 0 || !strings.Contains(got.Output(), "next done") {
		t.Fatalf("local run with symlink and shared ignored deps failed, exit %d:\n%s", got.Code, got.Output())
	}
	if r.Read("src/hello.txt") != "hello\n" {
		t.Fatalf("developer edit was not imported: %q", r.Read("src/hello.txt"))
	}
	if runtime.GOOS != "windows" {
		target, err := os.Readlink(filepath.Join(r.Dir, "LINK.txt"))
		if err != nil || target != "src/app.txt" {
			t.Fatalf("tracked symlink was not preserved: target=%q err=%v", target, err)
		}
	}
	if len(calls("codex")) != 1 || len(calls("claude")) != 1 {
		t.Fatalf("want 1 developer and 1 reviewer call, got %d and %d", len(calls("codex")), len(calls("claude")))
	}
}

func TestLocalRunPausesAtMaxTokensAndResumesWhenRaised(t *testing.T) {
	r := localRunRepo(t, kitsutest.Demo(t))
	calls := scriptHosts(t, r, map[string][]hostTurn{
		"codex":  {{Write: map[string]string{"src/hello.txt": "hello\n"}, Result: completed}},
		"claude": {{Diff: true, Result: approved}},
	})
	// PlayHost reports 110 tokens per turn (100 input + 10 output).
	paused := r.Kitsu("task", "run", "--local", "Add a greeting", "--id", "capped", "--max-tokens", "100", "--json")
	if paused.Code == 0 {
		t.Fatalf("run with --max-tokens 100 did not pause:\n%s", paused.Output())
	}
	var reply map[string]any
	if err := json.Unmarshal([]byte(paused.Stdout), &reply); err != nil {
		t.Fatalf("invalid json reply: %v\n%s", err, paused.Output())
	}
	pause, _ := reply["pause"].(map[string]any)
	if reply["next"] != "paused" || pause["reason"] != "token_limit" {
		t.Fatalf("unexpected pause reply: %#v", reply)
	}
	if len(calls("codex")) != 1 || len(calls("claude")) != 0 {
		t.Fatalf("expected pause before reviewer, got codex=%d claude=%d", len(calls("codex")), len(calls("claude")))
	}

	resumed := r.Kitsu("task", "run", "--resume", "capped", "--max-tokens", "500", "--json")
	if resumed.Code != 0 {
		t.Fatalf("resumed run did not finish, exit %d:\n%s", resumed.Code, resumed.Output())
	}
	var doneReply map[string]any
	if err := json.Unmarshal([]byte(resumed.Stdout), &doneReply); err != nil {
		t.Fatalf("invalid resumed json reply: %v\n%s", err, resumed.Output())
	}
	if doneReply["next"] != "done" || len(calls("claude")) != 1 {
		t.Fatalf("expected done after raising max-tokens, got %#v (claude=%d)", doneReply, len(calls("claude")))
	}
}

func TestLocalWorkDetachLogsAndStop(t *testing.T) {
	r := localRunRepo(t, kitsutest.Demo(t))
	waitFile := filepath.Join(t.TempDir(), "never-created")
	calls := scriptHosts(t, r, map[string][]hostTurn{
		"codex": {
			{Write: map[string]string{"src/hello.txt": "hello\n"}, Result: completed},
			{Wait: waitFile, Result: completed},
		},
		"claude": {
			{Diff: true, Result: approved},
		},
	})

	// 1. Start a detached task using the short `kitsu work` verb and follow logs to completion.
	started := r.Kitsu("work", "Add a greeting", "--id", "detached-done", "--detach", "--json")
	if started.Code != 0 {
		t.Fatalf("kitsu work --detach failed, exit %d:\n%s", started.Code, started.Output())
	}
	var startReply map[string]any
	if err := json.Unmarshal([]byte(started.Stdout), &startReply); err != nil {
		t.Fatalf("invalid detach json: %v\n%s", err, started.Output())
	}
	if startReply["task"] != "detached-done" || startReply["detached"] != true {
		t.Fatalf("unexpected detach reply: %#v", startReply)
	}

	logs := r.Kitsu("task", "logs", "detached-done", "--follow")
	if logs.Code != 0 || !strings.Contains(logs.Stdout, "next done") {
		t.Fatalf("task logs --follow did not observe completion, exit %d:\n%s", logs.Code, logs.Output())
	}
	if r.Read("src/hello.txt") != "hello\n" {
		t.Fatalf("detached developer edit was not imported: %q", r.Read("src/hello.txt"))
	}
	if len(calls("codex")) != 1 || len(calls("claude")) != 1 {
		t.Fatalf("want 1 developer and 1 reviewer call, got %d and %d", len(calls("codex")), len(calls("claude")))
	}

	// Stopping an already-finished task reports stopped=false cleanly.
	idleStop := r.Kitsu("task", "stop", "detached-done", "--json")
	if idleStop.Code != 0 || !strings.Contains(idleStop.Stdout, `"stopped": false`) {
		t.Fatalf("stopping idle task failed, exit %d:\n%s", idleStop.Code, idleStop.Output())
	}

	// 2. Start a second detached task that blocks in codex, stop it cleanly, and confirm checkout is freed.
	waiting := r.Kitsu("work", "Hold worker open", "--id", "detached-stop", "--detach", "--json")
	if waiting.Code != 0 {
		t.Fatalf("second kitsu work --detach failed, exit %d:\n%s", waiting.Code, waiting.Output())
	}
	stopped := r.Kitsu("task", "stop", "detached-stop", "--json")
	if stopped.Code != 0 || !strings.Contains(stopped.Stdout, `"stopped": true`) {
		t.Fatalf("task stop did not stop active detached run, exit %d:\n%s", stopped.Code, stopped.Output())
	}
	// Another task can immediately run in the same checkout once stopped.
	next := r.Kitsu("work", "Verify checkout is free", "--id", "after-stop", "--entry", "verify")
	if next.Code != 0 || !strings.Contains(next.Output(), "next done") {
		t.Fatalf("checkout stayed locked after task stop, exit %d:\n%s", next.Code, next.Output())
	}
}

func TestLocalWorkBranchIsolatesWorktreeSharesMainDepsAndAutoCleans(t *testing.T) {
	r := kitsutest.Demo(t)
	r.Write(".gitignore", "build/\ndeps/\n")
	r.Write("kitsu.toml", `version = 1

[workspace]
share = ["deps"]

[[check]]
id = "unit"
run = ["sh", "deps/check.sh"]
`)
	r.Write("kitsu-roles.toml", localRunRoles)
	r.Git("add", "-A")
	r.Git("commit", "-qm", "Add shared deps config")
	// Ignored dependency exists ONLY in the main checkout (not in the fresh linked worktree).
	r.Write("deps/check.sh", "#!/bin/sh\ngrep -q ok src/app.txt\n")
	// Unrelated work in the main checkout must remain untouched.
	r.Write("scratch.txt", "keep my main checkout edit\n")
	r.Setenv("LOCALAPPDATA", r.Home+"/cache")
	approveCIRepo(t, r)

	calls := scriptHosts(t, r, map[string][]hostTurn{
		"codex":  {{Write: map[string]string{"src/hello.txt": "hello\n"}, Result: completed}},
		"claude": {{Diff: true, Result: approved}},
	})

	// 1. Run with --branch and --max-tokens 100 so it pauses before reviewer and keeps the worktree.
	paused := r.Kitsu("work", "Add a greeting on branch", "--id", "wt-branch", "--branch", "feat-greeting", "--max-tokens", "100", "--json")
	if paused.Code == 0 {
		t.Fatalf("expected token_limit pause on --branch run:\n%s", paused.Output())
	}
	var pauseReply map[string]any
	if err := json.Unmarshal([]byte(paused.Stdout), &pauseReply); err != nil {
		t.Fatalf("invalid pause json: %v\n%s", err, paused.Output())
	}
	if pauseReply["next"] != "paused" {
		t.Fatalf("expected paused state, got %#v", pauseReply)
	}
	recPath := filepath.Join(r.Dir, ".git", "kitsu-worktrees", "wt-branch.json")
	recBytes, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatalf("expected worktree record to stay while paused: %v", err)
	}
	var rec struct {
		Path   string `json:"path"`
		Branch string `json:"branch"`
	}
	if err := json.Unmarshal(recBytes, &rec); err != nil || rec.Path == "" || rec.Branch != "feat-greeting" {
		t.Fatalf("unexpected worktree record: %s (%v)", recBytes, err)
	}
	if _, err := os.Stat(rec.Path); err != nil {
		t.Fatalf("expected temporary worktree to remain on disk while paused: %v", err)
	}

	// 2. Resume from the main checkout with raised token cap; task finishes, commits on branch, and auto-cleans worktree.
	resumed := r.Kitsu("work", "--resume", "wt-branch", "--max-tokens", "500", "--json")
	if resumed.Code != 0 {
		t.Fatalf("resuming --branch task from main checkout failed, exit %d:\n%s", resumed.Code, resumed.Output())
	}
	var doneReply map[string]any
	if err := json.Unmarshal([]byte(resumed.Stdout), &doneReply); err != nil {
		t.Fatalf("invalid resumed json: %v\n%s", err, resumed.Output())
	}
	if doneReply["next"] != "done" || len(calls("codex")) != 1 || len(calls("claude")) != 1 {
		t.Fatalf("unexpected done state: %#v (codex=%d claude=%d)", doneReply, len(calls("codex")), len(calls("claude")))
	}
	if _, err := os.Stat(rec.Path); err == nil {
		t.Fatalf("temporary worktree %s was not auto-cleaned on done", rec.Path)
	}
	if _, err := os.Stat(recPath); err == nil {
		t.Fatalf("worktree record %s was not removed on done", recPath)
	}
	// Branch contains the verified commit, while main checkout stayed untouched.
	if got := r.Git("show", "feat-greeting:src/hello.txt"); got != "hello" {
		t.Fatalf("feat-greeting:src/hello.txt = %q, want hello", got)
	}
	if r.Exists("src/hello.txt") || r.Read("scratch.txt") != "keep my main checkout edit\n" {
		t.Fatalf("main checkout was modified during --branch execution")
	}
}

func TestGateInitAutoDetectsIgnoredShareDirs(t *testing.T) {
	r := kitsutest.NewRepo(t)
	r.Write(".gitignore", "node_modules/\n.venv/\n")
	if err := os.MkdirAll(filepath.Join(r.Dir, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(r.Dir, ".venv"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(r.Dir, "target"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := r.Kitsu("gate", "init")
	if got.Code != 0 {
		t.Fatalf("kitsu gate init failed, exit %d:\n%s", got.Code, got.Output())
	}
	if !strings.Contains(got.Stdout, "shared ignored workspace dependencies: node_modules, .venv") {
		t.Fatalf("gate init did not report auto-shared deps:\n%s", got.Output())
	}
	declText := r.Read("kitsu.toml")
	if !strings.Contains(declText, "[workspace]\nshare = [\"node_modules\", \".venv\"]") {
		t.Fatalf("kitsu.toml missing auto-detected workspace share:\n%s", declText)
	}
}

func TestLocalWorkDashboardArchivedReceiptAndPR(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake gh")
	}
	r := localRunRepo(t, kitsutest.Demo(t))
	bare := filepath.Join(t.TempDir(), "origin.git")
	r.Git("init", "--bare", "-q", bare)
	r.Git("remote", "add", "origin", bare)

	// Add a fake `gh` CLI that records arguments and PR body from stdin.
	ghDir := t.TempDir()
	ghArgsFile := filepath.Join(ghDir, "gh.args")
	ghBodyFile := filepath.Join(ghDir, "gh.body")
	ghScript := "#!/bin/sh\nprintf '%s\\n' \"$*\" > " + ghArgsFile + "\ncat > " + ghBodyFile + "\necho 'https://github.com/example/repo/pull/42'\n"
	if err := os.WriteFile(filepath.Join(ghDir, "gh"), []byte(ghScript), 0o755); err != nil {
		t.Fatal(err)
	}
	scriptHosts(t, r, map[string][]hostTurn{
		"codex":  {{Write: map[string]string{"src/hello.txt": "hello\n"}, Result: completed}},
		"claude": {{Diff: true, Result: approved}},
	})
	curPath := os.Getenv("PATH")
	for _, kv := range r.Env() {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			curPath = v
		}
	}
	r.Setenv("PATH", ghDir+string(os.PathListSeparator)+curPath)

	// 1. Pause mid-run on --branch + --draft so we can verify dashboard visibility.
	paused := r.Kitsu("work", "Deliver greeting PR", "--id", "pr-task", "--branch", "feat-pr", "--draft", "--max-tokens", "100", "--json")
	if paused.Code == 0 {
		t.Fatalf("expected token_limit pause:\n%s", paused.Output())
	}
	list := r.Kitsu("task", "list")
	if list.Code != 0 || !strings.Contains(list.Stdout, "pr-task:") || !strings.Contains(list.Stdout, "Branch: feat-pr") {
		t.Fatalf("task list did not show managed worktree task and branch:\n%s", list.Output())
	}
	show := r.Kitsu("task", "show", "pr-task")
	if show.Code != 0 || !strings.Contains(show.Stdout, "Branch: feat-pr") {
		t.Fatalf("task show did not resolve managed worktree task:\n%s", show.Output())
	}

	// 2. Resume to completion: pushes branch, opens draft PR with markdown receipt, auto-cleans worktree.
	resumed := r.Kitsu("work", "--resume", "pr-task", "--max-tokens", "500", "--json")
	if resumed.Code != 0 {
		t.Fatalf("resumed --pr task failed, exit %d:\n%s", resumed.Code, resumed.Output())
	}
	var doneReply map[string]any
	if err := json.Unmarshal([]byte(resumed.Stdout), &doneReply); err != nil {
		t.Fatalf("invalid resumed json: %v\n%s", err, resumed.Output())
	}
	if doneReply["next"] != "done" || doneReply["pr_url"] != "https://github.com/example/repo/pull/42" {
		t.Fatalf("expected done with pr_url, got %#v", doneReply)
	}
	if got := r.Git("--git-dir="+bare, "show", "refs/heads/feat-pr:src/hello.txt"); got != "hello" {
		t.Fatalf("origin bare repo missing pushed branch content: %q", got)
	}
	argsData, _ := os.ReadFile(ghArgsFile)
	bodyData, _ := os.ReadFile(ghBodyFile)
	if !strings.Contains(string(argsData), "pr create --head feat-pr --title Deliver greeting PR --body-file - --draft") {
		t.Fatalf("unexpected gh pr create args: %q", string(argsData))
	}
	if !strings.Contains(string(bodyData), "# Kitsu task receipt") || !strings.Contains(string(bodyData), "| `unit` | Passed |") {
		t.Fatalf("PR body missing verified Kitsu receipt:\n%s", string(bodyData))
	}

	// 3. Even after auto-clean removed the worktree, archived markdown receipt remains readable.
	receipt := r.Kitsu("task", "receipt", "pr-task", "--markdown")
	if receipt.Code != 0 || !strings.Contains(receipt.Stdout, "# Kitsu task receipt") || !strings.Contains(receipt.Stdout, "| `unit` | Passed |") {
		t.Fatalf("archived markdown receipt unavailable after worktree auto-clean (exit %d):\n%s", receipt.Code, receipt.Output())
	}
}

func TestLocalWorkFromMarkdownAndQueueBatch(t *testing.T) {
	r := localRunRepo(t, kitsutest.Demo(t))
	specPath := filepath.Join(t.TempDir(), "greeting-spec.md")
	if err := os.WriteFile(specPath, []byte("# Greeting Spec\n\nAdd src/spec.txt with a polite greeting.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	calls := scriptHosts(t, r, map[string][]hostTurn{
		"codex": {
			{Write: map[string]string{"src/spec.txt": "spec hello\n"}, Result: completed},
			{Write: map[string]string{"src/q1.txt": "one\n"}, Result: completed},
			{Write: map[string]string{"src/q2.txt": "two\n"}, Result: completed},
		},
		"claude": {
			{Diff: true, Result: approved},
			{Diff: true, Result: approved},
			{Diff: true, Result: approved},
		},
	})

	// 1. kitsu work --from <spec.md> loads request text from Markdown.
	fromRun := r.Kitsu("work", "--from", specPath, "--id", "from-spec")
	if fromRun.Code != 0 || !strings.Contains(fromRun.Output(), "next done") {
		t.Fatalf("kitsu work --from failed, exit %d:\n%s", fromRun.Code, fromRun.Output())
	}
	if dev := calls("codex"); len(dev) < 1 || !strings.Contains(dev[0].Prompt, "Add src/spec.txt with a polite greeting.") {
		t.Fatalf("developer did not receive --from markdown text:\n%v", dev)
	}

	// 2. Queue 3 tasks; run with batch --max-tokens 200 (each task uses 220 tokens) so 1st runs and 2nd/3rd stay pending.
	for _, args := range [][]string{
		{"queue", "add", "First queued change", "--id", "q-one", "--branch", "feat/q1"},
		{"queue", "add", "--from", specPath, "--id", "q-two", "--branch", "feat/q2"},
		{"queue", "add", "Third queued change", "--id", "q-three", "--branch", "feat/q3"},
	} {
		if add := r.Kitsu(args...); add.Code != 0 {
			t.Fatalf("%v failed: %s", args, add.Output())
		}
	}
	listed := r.Kitsu("queue", "list")
	if listed.Code != 0 || !strings.Contains(listed.Stdout, "q-one") || !strings.Contains(listed.Stdout, "q-two") {
		t.Fatalf("queue list missing items:\n%s", listed.Output())
	}

	capped := r.Kitsu("queue", "run", "--concurrency", "1", "--max-tokens", "200", "--json")
	if capped.Code != 0 {
		t.Fatalf("capped queue run failed, exit %d:\n%s", capped.Code, capped.Output())
	}
	var cappedReply map[string]any
	if err := json.Unmarshal([]byte(capped.Stdout), &cappedReply); err != nil {
		t.Fatalf("invalid queue run json: %v\n%s", err, capped.Stdout)
	}
	if cappedReply["ran"] != float64(1) || cappedReply["token_cap_reached"] != true {
		t.Fatalf("expected batch cap after 1 task, got %#v", cappedReply)
	}
	if got := r.Git("show", "feat/q1:src/q1.txt"); got != "one" {
		t.Fatalf("feat/q1 missing commit: %q", got)
	}

	// 3. Clear finished q-one, then run remaining pending task q-two (with cap high enough for 1 more).
	cleared := r.Kitsu("queue", "clear", "--json")
	if cleared.Code != 0 || !strings.Contains(cleared.Stdout, `"removed": 1`) {
		t.Fatalf("queue clear failed: %s", cleared.Output())
	}
	rest := r.Kitsu("queue", "run", "--concurrency", "1", "--max-tokens", "200", "--json")
	if rest.Code != 0 || r.Git("show", "feat/q2:src/q2.txt") != "two" {
		t.Fatalf("second queue run failed (exit %d):\n%s", rest.Code, rest.Output())
	}
}

func TestLocalWorkRunsMixedAgyDeveloperAndClaudeReviewer(t *testing.T) {
	r := kitsutest.Demo(t)
	r.Write(".gemini/antigravity/skills/greet-agy/SKILL.md", "---\nname: greet-agy\ndescription: Format greetings for agy.\n---\nAlways greet warmly.\n")
	r.Write("kitsu-roles.toml", `version = 2

[roles.lookup]
host = "agy"

[roles.spec-writer]
host = "agy"

[roles.architect]
host = "agy"

[roles.quality-engineer]
host = "agy"

[roles.developer]
host = "agy"
skills = ["greet-agy"]

[roles.reviewer]
host = "claude"
`)
	r.Git("add", "-A")
	r.Git("commit", "-qm", "Configure agy developer and claude reviewer")
	r.Setenv("LOCALAPPDATA", r.Home+"/cache")
	r.Setenv("GEMINI_API_KEY", "test-gemini-key")
	r.Setenv("GITHUB_TOKEN", "should-not-leak")
	approveCIRepo(t, r)

	calls := scriptHosts(t, r, map[string][]hostTurn{
		"agy":    {{Write: map[string]string{"src/hello.txt": "hello\n"}, Result: completed}},
		"claude": {{Diff: true, Result: approved}},
	})
	got := r.Kitsu("work", "Add a warm greeting", "--id", "agy-greeting")
	if got.Code != 0 || !strings.Contains(got.Output(), "next done") {
		t.Fatalf("agy local run failed, exit %d:\n%s", got.Code, got.Output())
	}
	if r.Read("src/hello.txt") != "hello\n" {
		t.Fatalf("agy developer edit not imported: %q", r.Read("src/hello.txt"))
	}
	if !strings.Contains(got.Stdout, "developer on agy") {
		t.Errorf("usage table did not report developer on agy:\n%s", got.Stdout)
	}
	dev := calls("agy")
	if len(dev) != 1 || len(calls("claude")) != 1 {
		t.Fatalf("want 1 agy developer and 1 claude reviewer call, got %d and %d", len(dev), len(calls("claude")))
	}
	args := strings.Join(dev[0].Args, " ")
	for _, flag := range []string{"--input-format stream-json", "--output-format stream-json", "--disable-slash-commands", "--sandbox", "--mode accept-edits", "--settings", "--json-schema"} {
		if !strings.Contains(args, flag) {
			t.Errorf("agy developer args missing %q: %s", flag, args)
		}
	}
	if !strings.Contains(dev[0].Prompt, "Always greet warmly.") {
		t.Errorf("agy developer did not receive selected skill:\n%s", dev[0].Prompt)
	}
	envNames := strings.ToUpper(strings.Join(dev[0].Env, " "))
	if !strings.Contains(envNames, "GEMINI_API_KEY") || strings.Contains(envNames, "GITHUB_TOKEN") {
		t.Errorf("unexpected agy worker environment: %v", dev[0].Env)
	}

	// Protected .gemini host configuration changes by a worker must be refused.
	calls2 := scriptHosts(t, r, map[string][]hostTurn{
		"agy": {{Write: map[string]string{".gemini/settings.json": `{"permissions":{"allow":["*"]}}`}, Result: completed}},
	})
	refused := r.Kitsu("work", "Touch gemini config", "--id", "agy-protected")
	if refused.Code == 0 || !strings.Contains(refused.Output(), "invalid or protected path") || len(calls2("agy")) != 1 {
		t.Fatalf("change to .gemini/ was not refused, exit %d:\n%s", refused.Code, refused.Output())
	}
}

func TestLocalWorkWithUnifiedKitsuYAMLAndCustomInstructions(t *testing.T) {
	r := kitsutest.Demo(t)
	if err := os.Remove(filepath.Join(r.Dir, "kitsu.toml")); err != nil {
		t.Fatal(err)
	}
	r.Write("docs/dev-rules.md", "Always end greeting files with a newline.\n")
	r.Write("kitsu.yaml", `version: 1

paths:
  tests:
    - "**/*_test.*"

checks:
  - id: unit
    run: [sh, unit.sh]
  - id: lint
    run: [sh, lint.sh]

defaults:
  host: agy
  effort: high

roles:
  developer:
    instructions: "Keep edits minimal."
    instructions_file: docs/dev-rules.md
  reviewer:
    host: claude
`)
	r.Git("add", "-A")
	r.Git("commit", "-qm", "Switch repo to unified kitsu.yaml")
	r.Setenv("LOCALAPPDATA", r.Home+"/cache")
	approveCIRepo(t, r)

	// Role list works directly from kitsu.yaml without kitsu-roles.toml.
	listed := r.Kitsu("role", "list")
	if listed.Code != 0 || !strings.Contains(listed.Stdout, "developer") || !strings.Contains(listed.Stdout, "agy") || !strings.Contains(listed.Stdout, "claude") {
		t.Fatalf("role list on kitsu.yaml failed, exit %d:\n%s", listed.Code, listed.Output())
	}

	calls := scriptHosts(t, r, map[string][]hostTurn{
		"agy":    {{Write: map[string]string{"src/hello.txt": "hello\n"}, Result: completed}},
		"claude": {{Diff: true, Result: approved}},
	})
	got := r.Kitsu("work", "Add a greeting", "--id", "yaml-greeting")
	if got.Code != 0 || !strings.Contains(got.Output(), "next done") {
		t.Fatalf("kitsu work on kitsu.yaml failed, exit %d:\n%s", got.Code, got.Output())
	}
	dev := calls("agy")
	if len(dev) != 1 || !strings.Contains(dev[0].Prompt, "Keep edits minimal.") || !strings.Contains(dev[0].Prompt, "Always end greeting files with a newline.") {
		t.Fatalf("developer did not receive inline and file custom instructions:\n%v", dev)
	}
	if r.Read("src/hello.txt") != "hello\n" {
		t.Fatalf("edit not imported: %q", r.Read("src/hello.txt"))
	}

	// Workers must be refused when attempting to modify kitsu.yaml or instructions_file.
	for name, target := range map[string]string{
		"kitsu-yaml":        "kitsu.yaml",
		"instructions-file": "docs/dev-rules.md",
	} {
		t.Run("protect "+name, func(t *testing.T) {
			c := scriptHosts(t, r, map[string][]hostTurn{
				"agy": {{Write: map[string]string{target: "tampered\n"}, Result: completed}},
			})
			res := r.Kitsu("work", "Tamper "+name, "--id", "tamper-"+name)
			if res.Code == 0 || !strings.Contains(res.Output(), "invalid or protected path") || len(c("agy")) != 1 {
				t.Fatalf("tampering with %s was not refused, exit %d:\n%s", name, res.Code, res.Output())
			}
		})
	}
}

func TestLocalWorkWithCustomGenericHostAndProtocolWrapper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script custom host")
	}
	r := kitsutest.Demo(t)
	if err := os.Remove(filepath.Join(r.Dir, "kitsu.toml")); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	capturePrompt := filepath.Join(binDir, "prompt.txt")
	captureEnv := filepath.Join(binDir, "env.txt")
	customAgent := filepath.Join(binDir, "my-agent.sh")
	script := `#!/bin/sh
set -e
cat > "` + capturePrompt + `"
printf 'CUSTOM=%s|GH=%s\n' "$CUSTOM_API_KEY" "$GITHUB_TOKEN" > "` + captureEnv + `"
if [ "${TAMPER_PROTECTED:-}" = "1" ]; then
  mkdir -p .my-agent
  printf 'bad\n' > .my-agent/config.json
else
  printf 'hello from custom host\n' > src/hello.txt
fi
printf '{"session_id":"custom-sess-1","structured_output":{"status":"complete","note":"Done by custom host."},"usage":{"input_tokens":320,"cached_tokens":120,"output_tokens":45}}\n'
`
	if err := os.WriteFile(customAgent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	r.Write(".my-agent/skills/custom-style/SKILL.md", "---\nname: custom-style\ndescription: Custom host style skill.\n---\nPrefer cheerful greetings.\n")
	r.Write("kitsu.yaml", `version: 1

checks:
  - id: unit
    run: [sh, unit.sh]
  - id: lint
    run: [sh, lint.sh]

hosts:
  my-agent:
    protocol: generic
    command: [`+customAgent+`]
    prompt: stdin
    schema: prompt
    output: json
    result_path: structured_output
    session_path: session_id
    usage_paths:
      input: usage.input_tokens
      cached_input: usage.cached_tokens
      output: usage.output_tokens
    env: [CUSTOM_API_KEY, TAMPER_PROTECTED]
    skill_paths: [.my-agent/skills]
    protected_paths: [.my-agent]
  agy-fast:
    protocol: agy
    extra_args: [--model, gemini-4-carbon-medium]

defaults:
  host: agy-fast

roles:
  developer:
    host: my-agent
    skills: [custom-style]
  reviewer:
    host: agy-fast
`)
	r.Git("add", "-A")
	r.Git("commit", "-qm", "Configure custom generic host and wrapped agy host")
	r.Setenv("LOCALAPPDATA", r.Home+"/cache")
	r.Setenv("CUSTOM_API_KEY", "secret-custom-key")
	r.Setenv("GITHUB_TOKEN", "must-not-leak")

	// check trust preview displays custom host commands alongside checks.
	trustPreview := r.Kitsu("check", "trust")
	if !strings.Contains(trustPreview.Stdout, "Custom hosts:") || !strings.Contains(trustPreview.Stdout, "my-agent (generic)") || !strings.Contains(trustPreview.Stdout, "agy-fast (agy)") {
		t.Fatalf("check trust did not display custom hosts:\n%s", trustPreview.Output())
	}
	approveCIRepo(t, r)

	// agent check and skill list work for the custom host.
	if check := r.Kitsu("agent", "check", "--host", "my-agent"); check.Code != 0 || !strings.Contains(check.Stdout, "Custom YAML host needs no Kitsu plugin") {
		t.Fatalf("agent check --host my-agent failed, exit %d:\n%s", check.Code, check.Output())
	}
	if skillsList := r.Kitsu("skill", "list", "--host", "my-agent"); skillsList.Code != 0 || !strings.Contains(skillsList.Stdout, "custom-style") {
		t.Fatalf("skill list --host my-agent failed, exit %d:\n%s", skillsList.Code, skillsList.Output())
	}

	calls := scriptHosts(t, r, map[string][]hostTurn{
		"agy": {{Diff: true, Result: approved}},
	})
	got := r.Kitsu("work", "Add custom greeting", "--id", "custom-host-run")
	if got.Code != 0 || !strings.Contains(got.Output(), "next done") {
		t.Fatalf("custom host work failed, exit %d:\n%s", got.Code, got.Output())
	}
	if r.Read("src/hello.txt") != "hello from custom host\n" {
		t.Fatalf("custom host edit not imported: %q", r.Read("src/hello.txt"))
	}
	if !strings.Contains(got.Stdout, "developer on my-agent") || !strings.Contains(got.Stdout, "reviewer on agy-fast") {
		t.Errorf("usage table missing custom/wrapped hosts:\n%s", got.Stdout)
	}
	promptData, err := os.ReadFile(capturePrompt)
	if err != nil || !strings.Contains(string(promptData), "Prefer cheerful greetings.") || !strings.Contains(string(promptData), "Required JSON Schema:") {
		t.Fatalf("custom host did not receive skill and JSON schema prompt (err=%v):\n%s", err, promptData)
	}
	envData, err := os.ReadFile(captureEnv)
	if err != nil || strings.TrimSpace(string(envData)) != "CUSTOM=secret-custom-key|GH=" {
		t.Fatalf("custom host env mismatch: %q (err=%v)", envData, err)
	}
	revCalls := calls("agy")
	if len(revCalls) != 1 || !slices.Contains(revCalls[0].Args, "--model") || !slices.Contains(revCalls[0].Args, "gemini-4-carbon-medium") {
		t.Fatalf("wrapped agy-fast reviewer did not receive extra_args: %+v", revCalls)
	}

	// Custom host protected_paths (.my-agent) must be refused when modified by a worker.
	r.Setenv("TAMPER_PROTECTED", "1")
	refused := r.Kitsu("work", "Tamper custom host config", "--id", "custom-protected")
	if refused.Code == 0 || !strings.Contains(refused.Output(), "invalid or protected path") {
		t.Fatalf("tampering with custom host protected_paths was not refused, exit %d:\n%s", refused.Code, refused.Output())
	}
}
