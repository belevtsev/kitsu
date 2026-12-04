package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/belevtsev/kitsu/v3/internal/decl"
	"github.com/belevtsev/kitsu/v3/internal/gitx"
	"github.com/belevtsev/kitsu/v3/internal/roles"
	"github.com/belevtsev/kitsu/v3/internal/shellwords"
)

// toolCall is what an agent host tells a hook before it runs a tool. Claude
// Code and Codex use the same field names. The input holds a shell command,
// the path of a file edit, or a Codex patch as the command.
type toolCall struct {
	Tool    string `json:"tool_name"`
	Dir     string `json:"cwd"`
	Session string `json:"session_id"`
	Input   struct {
		Command     any    `json:"command"`
		Path        string `json:"file_path"`
		Model       string `json:"model"`
		Effort      string `json:"effort"`
		Reasoning   string `json:"reasoning_effort"`
		ForkContext *bool  `json:"fork_context"`
		ForkTurns   string `json:"fork_turns"`
	} `json:"tool_input"`
}

// runGuard responds to the host before a tool call. It checks approval for
// declared commands and warns about changes to the local workflow and gate.
func runGuard(ctx context.Context, cfg Config, args []string) error {
	flags := newFlags("guard")
	host := flags.String("host", "claude", "")
	p, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	if len(p.pos) > 0 || p.dash || (*host != "claude" && *host != "codex") {
		return usagef("usage: kitsu guard [--host claude|codex], with the host's notice on standard input")
	}
	var call toolCall
	if json.NewDecoder(cfg.In).Decode(&call) != nil {
		return nil // a notice the guard cannot read is one it does not act on
	}
	reason, developerOnly := guardReason(ctx, call)
	if reason == "" {
		return nil
	}
	decision := "ask"
	if developerOnly {
		decision = "deny"
	} else if *host == "codex" {
		// Codex reads "ask" and does not support it yet, so the call would
		// go through unasked.
		decision = "deny"
		reason += " This host cannot ask from a hook, so the call is refused. Ask the user; they can run it themselves."
	}
	out, err := json.Marshal(map[string]any{"hookSpecificOutput": map[string]string{
		"hookEventName":            "PreToolUse",
		"permissionDecision":       decision,
		"permissionDecisionReason": reason,
	}})
	if err != nil {
		return failf("%v", err)
	}
	fmt.Fprintln(cfg.Out, string(out))
	return nil
}

// guardReason explains the decision and whether it requires the developer to
// act in a terminal instead of responding to a host permission prompt.
func guardReason(ctx context.Context, call toolCall) (string, bool) {
	dir := call.Dir
	if dir == "" {
		dir, _ = os.Getwd()
	}
	repo, err := gitx.Open(ctx, dir)
	if err != nil || repo.Root == "" {
		return "", false
	}
	// A host gives a command as one text; a list of words is read as one
	// line and, for a word that is itself a command line, word by word.
	command, _ := call.Input.Command.(string)
	if words, ok := call.Input.Command.([]any); ok {
		command = fmt.Sprintln(words...)
		for _, word := range words {
			command += fmt.Sprintln(word)
		}
	}
	var paths []string
	switch call.Tool {
	case "Bash", "PowerShell":
		if shellwords.ChangesCommands(command, []shellwords.CommandRule{
			{Path: []string{"task", "run"}, Flag: "approve-assertion", Reason: "protected"},
			{Path: []string{"task", "run"}, Flag: "release", Reason: "protected"},
		}) != "" && guardRepository(repo) {
			return "Configured assertions and recovery require reviewed runner policy and independent runner evidence.", true
		}
		if why := guardCheckTrust(ctx, repo, command); why != "" {
			return why, true
		}
		if localRunnerKeyRef.MatchString(command) {
			return localRunnerGuardReason, true
		}
		if writesPrivateStore(command) {
			return "Only Kitsu and the developer change the task ledger and the local approvals. Read task state with kitsu task show.", true
		}
		if guardRepository(repo) {
			if how := uxChangesPolicy(command); how != "" && !uxRepositoryRoleCommand(repo.Root, command) {
				return "This command " + how + ".", false
			}
			if how := shellwords.SkipsHooks(command); how != "" {
				return "This command " + how + ", which skips the commit gate: the git hooks of kitsu would not deny the commit or the push.", false
			}
		}
		paths = patchPaths(command)
	case "Edit", "Write", "MultiEdit":
		paths = []string{call.Input.Path}
	case "apply_patch":
		paths = patchPaths(command)
	}
	reason := editReason(ctx, repo, dir, paths)
	return reason, reason == checkTrustEditReason || reason == localRunnerGuardReason
}

// privateStore matches a path in the task ledger, the local approvals, or the
// local runner's job cache. A saved review, approval, or local receipt is a
// plain file, so a redirect could forge one.
var privateStore = regexp.MustCompile(`[/\\]kitsu-stages\b|\bkitsu-stages[/\\]|\bkitsu[/\\]check-trust\b|\bkitsu[/\\]local-runner\b`)

// localRunnerKeyRef matches any shell mention of the local runner's private
// signing key. Unlike the task ledger, an agent has no reason to read it.
var localRunnerKeyRef = regexp.MustCompile(`(?i)\blocal-runner\.key\b`)

// writesPrivateStore says whether a shell command names such a path and does
// more than read it. Reads stay possible: a bug ticket lives in the ledger.
func writesPrivateStore(command string) bool {
	cmds, ok := shellwords.Split(command)
	for _, words := range cmds {
		reads := slices.Contains([]string{"cat", "head", "tail", "less", "more", "grep", "rg", "ls", "wc", "jq", "stat", "diff", "cmp"}, filepath.Base(words[0]))
		ok = ok && reads && !strings.ContainsAny(strings.Join(words, " "), "<>")
	}
	return !ok && privateStore.MatchString(command)
}

// Local check approvals apply even when this checkout has no workflow policy.
func guardRepository(repo *gitx.Repo) bool {
	if src, err := decl.LocateRoot(repo.Root); err != nil || src.Format != decl.FormatNone {
		return true
	}
	_, rolesErr := os.Stat(filepath.Join(repo.Root, roles.FileName))
	return rolesErr == nil || hasLocalHarnessTasks(repo)
}

const (
	checkTrustEditReason   = "The developer manages local check approvals in their own terminal."
	localRunnerGuardReason = "Only Kitsu manages the local runner signing key and job records."
)

// editReason says why an edit of paths, relative to dir or absolute, needs
// the user. A path is compared as the file system sees it, with each folder
// above it, so another spelling of a name, a link or a file that does not
// exist yet is judged like the place it leads to.
func editReason(ctx context.Context, repo *gitx.Repo, dir string, paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	protected := guardRepository(repo)
	guarded := guardedEditPaths(ctx, repo, protected)
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		if reason := matchGuardedPath(path, guarded); reason != "" {
			return reason
		}
		// Keep the specific diagnostic for aliases of a known guarded path.
		if rel, err := filepath.Rel(repo.Root, path); protected && err == nil && filepath.IsLocal(rel) &&
			!strings.HasPrefix(filepath.ToSlash(rel), ".git/") && roles.ProtectedWorkflowPath(filepath.ToSlash(rel)) {
			return "This edit changes a protected host, workflow, or Git control path."
		}
	}
	return ""
}

func guardedEditPaths(ctx context.Context, repo *gitx.Repo, protected bool) [][2]string {
	var guarded [][2]string
	if configDir, err := os.UserConfigDir(); err == nil {
		guarded = append(guarded,
			[2]string{filepath.Join(configDir, "kitsu", "check-trust"), checkTrustEditReason},
			[2]string{filepath.Join(configDir, "kitsu", "local-runner.key"), localRunnerGuardReason},
		)
	}
	if cacheDir, err := os.UserCacheDir(); err == nil {
		guarded = append(guarded, [2]string{filepath.Join(cacheDir, "kitsu", "local-runner"), localRunnerGuardReason})
	}
	if !protected {
		return guarded
	}
	hooks, _, _ := repo.HooksDir(ctx)
	const hook = "This edit changes a git hook of this clone, and the git hooks of kitsu judge each commit and push."
	return append(guarded, [][2]string{
		{filepath.Join(repo.Root, decl.FileName), "This edit changes kitsu.toml, and with it the checks this repository requires before a commit or a push."},
		{filepath.Join(repo.Root, decl.YAMLFileName), "This edit changes kitsu.yaml, and with it the checks, roles or host configuration of this repository."},
		{filepath.Join(repo.Root, decl.YMLFileName), "This edit changes kitsu.yml, and with it the checks, roles or host configuration of this repository."},
		{filepath.Join(repo.Root, "kitsu-advisers.toml"), "This edit changes adviser commands, model selections, role access or required consultations."},
		{filepath.Join(repo.Root, "kitsu-roles.toml"), "This edit changes role models, reasoning effort or write limits."},
		{filepath.Join(repo.GitDir, uxCheckoutConfigFile), "This edit changes this checkout's CLI host preference."},
		{filepath.Join(repo.CommonDir, "hooks"), hook},
		{hooks, hook},
		{filepath.Join(repo.CommonDir, "config"), "This edit changes the git configuration of this clone, which names the hooks git runs."},
		{filepath.Join(repo.GitDir, "kitsu-stages"), "This edit changes the private Kitsu task ledger."},
		{filepath.Join(repo.CommonDir, "info", "exclude"), "This edit changes Git's local ignore policy."},
		{filepath.Join(repo.GitDir, "info", "exclude"), "This edit changes Git's local ignore policy."},
		{filepath.Join(repo.CommonDir, "kitsu"), "This edit changes the records of kitsu, which hold the passing runs that the commit gate reads."},
	}...)
}

func matchGuardedPath(path string, guarded [][2]string) string {
	// Configuration creation must be guarded before a target inode exists.
	for _, g := range guarded {
		if g[0] == "" {
			continue
		}
		if rel, err := filepath.Rel(g[0], path); err == nil && filepath.IsLocal(rel) {
			return g[1]
		}
	}
	for at, above := filepath.Clean(path), ""; at != above; at, above = filepath.Dir(at), at {
		info, err := os.Stat(at)
		for _, g := range guarded {
			if target, targetErr := os.Stat(g[0]); err == nil && targetErr == nil && os.SameFile(info, target) {
				return g[1]
			}
		}
	}
	return ""
}

// patchPaths lists the files a Codex patch touches.
func patchPaths(patch string) []string {
	var paths []string
	for _, line := range strings.Split(patch, "\n") {
		line = strings.TrimSpace(line)
		for _, head := range []string{"*** Update File:", "*** Add File:", "*** Delete File:", "*** Move to:"} {
			if rest, ok := strings.CutPrefix(line, head); ok {
				paths = append(paths, strings.TrimSpace(rest))
			}
		}
	}
	return paths
}
