package localrunner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/belevtsev/kitsu/v3/internal/workflowrunner"
)

// TestMain lets this test program be the supervisor that the runner starts
// for a job, and a host named codex that never answers.
func TestMain(m *testing.M) {
	switch name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"); {
	case name == "codex":
		os.Exit(silentHost())
	case len(os.Args) == 4 && os.Args[1] == "task" && os.Args[2] == "run-job":
		if err := Supervise(context.Background(), os.Args[3], nil); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// silentHost starts a child of its own, writes both process IDs beside its
// program and waits far longer than any job of these tests may run.
func silentHost() int {
	child := exec.Command("sleep", "120")
	if err := child.Start(); err != nil {
		return 70
	}
	pids := fmt.Sprintf("%d %d", os.Getpid(), child.Process.Pid)
	if err := os.WriteFile(filepath.Join(filepath.Dir(os.Args[0]), "pids"), []byte(pids), 0o644); err != nil {
		return 71
	}
	fmt.Println(`{"type":"thread.started","thread_id":"silent"}`)
	time.Sleep(2 * time.Minute)
	return 0
}

func roleJob(r *Runner, deadline time.Time) workflowrunner.Job {
	return workflowrunner.Job{Attempt: attemptName, Binding: "binding", Profile: Profile, Policy: workflowrunner.Digest(r.Offer().Policy),
		Kind: "implement", Role: "developer", Host: "codex", Prompt: "Change nothing.", Schema: json.RawMessage(`{"type":"object"}`), Deadline: deadline}
}

func TestARoleNeedsItsHostOnPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var got workflowrunner.Receipt
	a := attempt{Job: roleJob(&Runner{}, time.Now().Add(time.Minute))}
	if err := a.work(t.Context(), t.TempDir(), t.TempDir(), nil, &got); err == nil || !strings.Contains(err.Error(), `needs the program "codex"`) {
		t.Fatalf("a role without its host did not say so: %v", err)
	}
}

// The copy lies under the user's cache directory, so the objects of its
// repository can lie deeper than the 260 characters Git for Windows opens by
// default.
func TestThePrivateCopyHoldsARepositoryBelowALongPath(t *testing.T) {
	asUser(t)
	// 215 characters: a new repository still fits, an object of it does not.
	base := t.TempDir()
	tree := filepath.Join(base, strings.Repeat("p", max(1, 209-len(base))), "tree")
	candidate := []workflowrunner.File{{Path: "src/app.txt", Mode: "100644", Data: []byte("ok\n")}}
	if err := materialize(t.Context(), t.TempDir(), tree, candidate); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("git", "status", "--porcelain")
	command.Dir = tree
	if out, err := command.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("the copy at %s (%d characters) is not a clean repository of the candidate: %v\n%s", tree, len(tree), err, out)
	}
}

func TestChangesAreWhatDiffersFromTheCandidateWhateverTheWorkerDidToGit(t *testing.T) {
	asUser(t)
	tree := filepath.Join(t.TempDir(), "tree")
	file := func(name, data string) workflowrunner.File {
		return workflowrunner.File{Path: name, Mode: "100644", Data: []byte(data)}
	}
	candidate := []workflowrunner.File{file(".gitignore", "build/\n"), file("keep.txt", "kept\n"), file("edit.txt", "old\n"), file("gone.txt", "gone\n"), file("run.sh", "true\n")}
	// The project ignores build/ for everyone and *.log for this developer alone.
	project := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		command := exec.Command("git", args...)
		command.Dir = dir
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(project, "init", "-q")
	for name, data := range map[string]string{".gitignore": "build/\n", ".git/info/exclude": "*.log\n"} {
		if err := os.WriteFile(filepath.Join(project, filepath.FromSlash(name)), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := materialize(t.Context(), project, tree, candidate); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"edit.txt": "new\n", "new/file.txt": "added\n", "build/out.bin": "built\n", "test.log": "ran\n"} {
		path := filepath.Join(tree, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(tree, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	want := []string{"edit.txt 100644 new\n", "gone.txt  ", "new/file.txt 100644 added\n"}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Join(tree, "run.sh"), 0o755); err != nil {
			t.Fatal(err)
		}
		want = append(want, "run.sh 100755 true\n")
	}
	// A worker that commits its work hides nothing: the candidate is the measure.
	git(tree, "add", "-A")
	git(tree, "-c", "user.name=W", "-c", "user.email=w@localhost", "commit", "-qm", "Mine")
	differ := func() []string {
		t.Helper()
		got, err := changes(t.Context(), project, tree, candidate)
		if err != nil {
			t.Fatal(err)
		}
		var seen []string
		for _, f := range got {
			seen = append(seen, f.Path+" "+f.Mode+" "+string(f.Data))
		}
		return seen
	}
	if seen := differ(); !slices.Equal(seen, want) {
		t.Errorf("changes are\n%q\nwant\n%q", seen, want)
	}

	// A worker that replaces the repository of its copy by a file makes no
	// other file look deleted. The file itself is a change, which the import refuses.
	if err := os.Rename(filepath.Join(tree, ".git"), filepath.Join(filepath.Dir(tree), "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, ".git"), []byte("gitdir: ../moved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if seen := differ(); !slices.Equal(seen, append([]string{".git 100644 gitdir: ../moved\n"}, want...)) {
		t.Errorf("with a file named .git, changes are\n%q", seen)
	}

	if runtime.GOOS != "windows" {
		if err := os.Symlink("keep.txt", filepath.Join(tree, "link")); err != nil {
			t.Fatal(err)
		}
		if _, err := changes(t.Context(), project, tree, candidate); err == nil || !strings.Contains(err.Error(), `"link"`) {
			t.Errorf("a link that the worker left was not refused: %v", err)
		}
	}
}

func TestCodexAccumulatesUsageAcrossTurns(t *testing.T) {
	said := &answer{}
	events := []string{
		`{"type":"thread.started","thread_id":"thread-1"}`,
		`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":10,"reasoning_output_tokens":3}}`,
		`{"type":"turn.completed","usage":{"input_tokens":250,"cached_input_tokens":200,"output_tokens":25,"reasoning_output_tokens":7}}`,
	}
	for _, line := range events {
		if err := said.codex([]byte(line)); err != nil {
			t.Fatalf("codex(%s): %v", line, err)
		}
	}
	if !said.done || said.session != "thread-1" ||
		said.usage["input_tokens"] != 350 ||
		said.usage["cached_input_tokens"] != 240 ||
		said.usage["output_tokens"] != 35 ||
		said.usage["reasoning_output_tokens"] != 10 {
		t.Fatalf("unexpected accumulated codex usage: done=%v session=%q usage=%v", said.done, said.session, said.usage)
	}
}

func TestClaudeAllowedToolsScopesCheckCommands(t *testing.T) {
	checks := []workflowrunner.Check{
		{ID: "unit", Argv: []string{"go", "test", "./..."}},
		{ID: "lint", Argv: []string{"/usr/local/bin/golangci-lint", "run"}},
	}
	dir, tree := t.TempDir(), t.TempDir()
	devJob := workflowrunner.Job{
		Kind: "implement", Role: "developer", Host: "claude",
		Prompt: "Fix bug", Schema: json.RawMessage(`{"type":"object"}`),
	}
	devArgs, _, _, _, err := launch(devJob, checks, dir, tree, &answer{})
	if err != nil {
		t.Fatalf("launch developer: %v", err)
	}
	i := slices.Index(devArgs, "--allowedTools")
	if i < 0 || i+1 >= len(devArgs) {
		t.Fatalf("developer claude args missing --allowedTools: %v", devArgs)
	}
	wantDev := "Read,Grep,Glob,Edit,Write,Bash(go:*),Bash(/usr/local/bin/golangci-lint:*)"
	if devArgs[i+1] != wantDev {
		t.Errorf("developer --allowedTools = %q, want %q", devArgs[i+1], wantDev)
	}

	revJob := workflowrunner.Job{
		Kind: "review", Role: "reviewer", Host: "claude", ReadOnly: true,
		Prompt: "Review change", Schema: json.RawMessage(`{"type":"object"}`),
	}
	revArgs, _, _, _, err := launch(revJob, checks, dir, tree, &answer{})
	if err != nil {
		t.Fatalf("launch reviewer: %v", err)
	}
	wantRev := "Read,Grep,Glob,Bash(git diff:*),Bash(git show:*),Bash(git log:*),Bash(git status:*)"
	j := slices.Index(revArgs, "--allowedTools")
	if j < 0 || j+1 >= len(revArgs) || revArgs[j+1] != wantRev {
		t.Errorf("reviewer --allowedTools = %v, want %q", revArgs, wantRev)
	}
}

func TestLocalRunnerRetriesTransientHostFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake host")
	}
	origBackoffs := retryBackoffs
	retryBackoffs = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { retryBackoffs = origBackoffs })

	writeFakeHost := func(t *testing.T, body string) (string, string) {
		t.Helper()
		binDir := t.TempDir()
		countFile := filepath.Join(binDir, "count")
		script := filepath.Join(binDir, "codex")
		if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return script, countFile
	}

	// 1. Transient rate-limit error on first attempt succeeds on second attempt.
	transientScript, countFile := writeFakeHost(t, `
count=0
[ -f "`+filepath.ToSlash(filepath.Join(t.TempDir(), "unused"))+`" ] || true
dir=$(dirname "$0")
if [ -f "$dir/count" ]; then count=$(cat "$dir/count"); fi
count=$((count + 1))
echo "$count" > "$dir/count"
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--output-last-message" ]; then out="$2"; shift 2; continue; fi
  shift
done
if [ "$count" -eq 1 ]; then
  echo "HTTP 429 rate limit exceeded" >&2
  exit 1
fi
printf '{"status":"complete","note":"ok"}' > "$out"
echo '{"type":"thread.started","thread_id":"t-retry"}'
echo '{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}'
`)
	_ = countFile
	a := attempt{Job: roleJob(&Runner{}, time.Now().Add(time.Minute))}
	said, err := a.runWorkerWithRetries(t.Context(), transientScript, t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("transient error did not recover on retry: %v", err)
	}
	if said.session != "t-retry" {
		t.Fatalf("unexpected session after retry: %q", said.session)
	}
	gotCount, _ := os.ReadFile(filepath.Join(filepath.Dir(transientScript), "count"))
	if strings.TrimSpace(string(gotCount)) != "2" {
		t.Fatalf("want 2 attempts for transient error, got %q", strings.TrimSpace(string(gotCount)))
	}

	// 2. Authentication error is NOT retried.
	authScript, _ := writeFakeHost(t, `
dir=$(dirname "$0")
count=0
if [ -f "$dir/count" ]; then count=$(cat "$dir/count"); fi
count=$((count + 1))
echo "$count" > "$dir/count"
echo "authentication failed: unauthorized" >&2
exit 1
`)
	if _, err := a.runWorkerWithRetries(t.Context(), authScript, t.TempDir(), t.TempDir()); err == nil {
		t.Fatal("auth error unexpectedly succeeded")
	}
	authCount, _ := os.ReadFile(filepath.Join(filepath.Dir(authScript), "count"))
	if strings.TrimSpace(string(authCount)) != "1" {
		t.Fatalf("auth error should not be retried, got %q attempts", strings.TrimSpace(string(authCount)))
	}
}

func TestAgyLaunchArgsAndScopedSettings(t *testing.T) {
	checks := []workflowrunner.Check{
		{ID: "unit", Argv: []string{"go", "test", "./..."}},
		{ID: "lint", Argv: []string{"/usr/local/bin/golangci-lint", "run"}},
	}
	dir, tree := t.TempDir(), t.TempDir()
	devJob := workflowrunner.Job{
		Kind: "implement", Role: "developer", Host: "agy",
		Model: "gemini-4-neon-high", Effort: "high",
		Prompt: "Fix bug", Schema: json.RawMessage(`{"type":"object"}`),
	}
	devArgs, devStdin, _, _, err := launch(devJob, checks, dir, tree, &answer{})
	if err != nil {
		t.Fatalf("launch agy developer: %v", err)
	}
	for _, want := range []string{"--input-format", "stream-json", "--output-format", "--disable-slash-commands", "--sandbox", "--mode", "accept-edits", "--model", "gemini-4-neon-high", "--effort", "high", "--settings", "--json-schema"} {
		if !slices.Contains(devArgs, want) {
			t.Errorf("developer agy args missing %q: %v", want, devArgs)
		}
	}
	stdinBytes, err := io.ReadAll(devStdin)
	if err != nil {
		t.Fatal(err)
	}
	var stdinMsg struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(stdinBytes, &stdinMsg); err != nil || stdinMsg.Event != "user" || stdinMsg.Message.Content != "Fix bug" {
		t.Fatalf("unexpected agy stdin message: %q (err=%v)", string(stdinBytes), err)
	}
	settingsIdx := slices.Index(devArgs, "--settings")
	rawDevSettings, err := os.ReadFile(devArgs[settingsIdx+1])
	if err != nil {
		t.Fatal(err)
	}
	var devSettings struct {
		ToolPermission    string   `json:"toolPermission"`
		TrustedWorkspaces []string `json:"trustedWorkspaces"`
		Permissions       struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(rawDevSettings, &devSettings); err != nil {
		t.Fatal(err)
	}
	if devSettings.ToolPermission != "proceed-in-sandbox" || len(devSettings.TrustedWorkspaces) == 0 ||
		!slices.Contains(devSettings.Permissions.Allow, "command(go)") ||
		!slices.Contains(devSettings.Permissions.Allow, "command(/usr/local/bin/golangci-lint)") ||
		!slices.Contains(devSettings.Permissions.Allow, "write_file("+filepath.ToSlash(filepath.Clean(tree))+")") ||
		len(devSettings.Permissions.Deny) != 0 {
		t.Errorf("developer agy settings = %+v", devSettings)
	}

	revDir := t.TempDir()
	revJob := workflowrunner.Job{
		Kind: "review", Role: "reviewer", Host: "agy", ReadOnly: true,
		Effort: "high", Prompt: "Review change", Schema: json.RawMessage(`{"type":"object"}`),
	}
	revArgs, _, _, _, err := launch(revJob, checks, revDir, tree, &answer{})
	if err != nil {
		t.Fatalf("launch agy reviewer: %v", err)
	}
	if slices.Contains(revArgs, "--mode") || slices.Contains(revArgs, "--model") {
		t.Errorf("read-only agy reviewer with default model should omit --mode and --model: %v", revArgs)
	}
	revSettingsIdx := slices.Index(revArgs, "--settings")
	rawRevSettings, err := os.ReadFile(revArgs[revSettingsIdx+1])
	if err != nil {
		t.Fatal(err)
	}
	var revSettings struct {
		ToolPermission string `json:"toolPermission"`
		Permissions    struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(rawRevSettings, &revSettings); err != nil {
		t.Fatal(err)
	}
	if revSettings.ToolPermission != "request-review" || !slices.Contains(revSettings.Permissions.Allow, "command(git diff)") || !slices.Contains(revSettings.Permissions.Deny, "write_file(*)") {
		t.Errorf("reviewer agy settings missing read-only rules: %+v", revSettings)
	}
}

func TestAgyStreamParserCapturesSessionModelOutputAndUsage(t *testing.T) {
	said := &answer{}
	events := []string{
		`{"event":"init","conversation_id":"a6a583e9-6fd8-4709-9bcb-379692a19d9a","init":{"model":"gemini-4-neon-high"}}`,
		`{"event":"step_update","step":{"index":0}}`,
		`{"event":"result","result":{"conversation_id":"a6a583e9-6fd8-4709-9bcb-379692a19d9a","status":"SUCCESS","structured_output":{"status":"complete","note":"Done."},"usage":{"input_tokens":1000,"cache_read_tokens":250,"output_tokens":120,"thinking_tokens":80}}}`,
	}
	for _, line := range events {
		if err := said.agy([]byte(line)); err != nil {
			t.Fatalf("agy(%s): %v", line, err)
		}
	}
	if !said.done || said.session != "a6a583e9-6fd8-4709-9bcb-379692a19d9a" || said.model != "gemini-4-neon-high" ||
		string(said.result) != `{"status":"complete","note":"Done."}` ||
		said.usage["input_tokens"] != 1250 ||
		said.usage["cached_input_tokens"] != 250 ||
		said.usage["output_tokens"] != 120 ||
		said.usage["reasoning_output_tokens"] != 80 {
		t.Fatalf("unexpected agy answer: done=%v session=%q model=%q result=%s usage=%v", said.done, said.session, said.model, said.result, said.usage)
	}

	deniedSaid := &answer{}
	if err := deniedSaid.agy([]byte(`{"event":"result","result":{"conversation_id":"c-deny","status":"SUCCESS","response":"","denied_actions":[{"action":"write_file"}]}}`)); err == nil || !strings.Contains(err.Error(), "permissions blocked the assignment (write_file)") {
		t.Fatalf("expected denied_actions error, got %v", err)
	}

	errSaid := &answer{}
	if err := errSaid.agy([]byte(`{"event":"result","result":{"conversation_id":"c-err","status":"FAILED","error":{"message":"quota exceeded"}}}`)); err == nil || !strings.Contains(err.Error(), "a limit of the host was reached") {
		t.Fatalf("expected diagnosed quota error, got %v", err)
	}
	modelErrSaid := &answer{}
	if err := modelErrSaid.agy([]byte(`{"event":"result","result":{"conversation_id":"c-model","status":"FAILED","error":"invalid model selection"}}`)); err == nil || !strings.Contains(err.Error(), "not supported by the host") {
		t.Fatalf("expected diagnosed invalid model error, got %v", err)
	}
}
