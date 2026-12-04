package localrunner

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/belevtsev/kitsu/v3/internal/workflowrunner"
)

// launch builds the command line and stdin payload of the worker's host.
// parse reads one event of the host's output into said, and finish reads any
// result file left behind. A worker that may write edits files of the private
// copy without asking and gets no wider permission; one that may not runs in
// read-only mode.
func launch(job workflowrunner.Job, checks []workflowrunner.Check, dir, tree string, said *answer) (args []string, stdin io.Reader, parse func([]byte) error, finish func() error, err error) {
	switch job.Host {
	case "claude":
		mode := "acceptEdits"
		allowed := claudeAllowedTools(job.ReadOnly, checks)
		if job.ReadOnly {
			mode = "plan"
		}
		var schema bytes.Buffer
		_ = json.Compact(&schema, job.Schema)
		args = []string{"--print", "--input-format", "text", "--output-format", "stream-json", "--verbose",
			"--permission-prompts", "none", "--strict-mcp-config", "--no-chrome", "--setting-sources", "user",
			"--permission-mode", mode, "--allowedTools", strings.Join(allowed, ","), "--json-schema", schema.String()}
		args = append(append(args, option("--model", job.Model)...), option("--effort", job.Effort)...)
		return append(args, "--", "Complete the Kitsu assignment from standard input."), strings.NewReader(job.Prompt), said.claude, func() error { return nil }, nil
	case "agy":
		return launchAgy(job, checks, dir, tree, said)
	}
	schema, result := filepath.Join(dir, "schema.json"), filepath.Join(dir, "answer.json")
	if err := os.WriteFile(schema, job.Schema, 0o600); err != nil {
		return nil, nil, nil, nil, err
	}
	_ = os.Remove(result) // A supervisor that replaces a dead one must not read the old answer.
	sandbox := "workspace-write"
	if job.ReadOnly {
		sandbox = "read-only"
	}
	args = append([]string{"exec", "--cd", tree, "--sandbox", sandbox, "--json", "--color", "never",
		"--output-schema", schema, "--output-last-message", result}, option("--model", job.Model)...)
	if job.Effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(job.Effort))
	}
	return append(args, "-"), strings.NewReader(job.Prompt), said.codex, func() error {
		data, err := os.ReadFile(result)
		said.result = bytes.TrimSpace(data)
		return err
	}, nil
}

func launchAgy(job workflowrunner.Job, checks []workflowrunner.Check, dir, tree string, said *answer) ([]string, io.Reader, func([]byte) error, func() error, error) {
	schemaPath := filepath.Join(dir, "schema.json")
	if err := os.WriteFile(schemaPath, job.Schema, 0o600); err != nil {
		return nil, nil, nil, nil, err
	}
	settingsData, err := json.Marshal(agySettings(job.ReadOnly, tree, checks))
	if err != nil {
		return nil, nil, nil, nil, err
	}
	settingsPath := filepath.Join(dir, "agy-settings.json")
	if err := os.WriteFile(settingsPath, settingsData, 0o600); err != nil {
		return nil, nil, nil, nil, err
	}
	inputLine, err := json.Marshal(map[string]any{
		"event":   "user",
		"message": map[string]string{"content": job.Prompt},
	})
	if err != nil {
		return nil, nil, nil, nil, err
	}
	inputLine = append(inputLine, '\n')
	args := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--disable-slash-commands",
		"--sandbox",
		"--settings", settingsPath,
		"--json-schema", schemaPath,
	}
	if !job.ReadOnly {
		args = append(args, "--mode", "accept-edits")
	}
	args = append(append(args, option("--model", job.Model)...), option("--effort", job.Effort)...)
	return args, bytes.NewReader(inputLine), said.agy, func() error { return nil }, nil
}

func agyWorkspacePaths(tree string) []string {
	clean := filepath.ToSlash(filepath.Clean(tree))
	paths := []string{clean}
	if resolved, err := filepath.EvalSymlinks(tree); err == nil {
		if slash := filepath.ToSlash(filepath.Clean(resolved)); slash != clean {
			paths = append(paths, slash)
		}
	}
	return paths
}

func agySettings(readOnly bool, tree string, checks []workflowrunner.Check) map[string]any {
	workspaces := agyWorkspacePaths(tree)
	if readOnly {
		allow := make([]string, 0, len(workspaces)+11)
		for _, ws := range workspaces {
			allow = append(allow, "read_file("+ws+")")
		}
		allow = append(allow,
			"command(git diff)", "command(git show)", "command(git log)", "command(git status)",
			"command(ls)", "command(cat)", "command(head)", "command(tail)", "command(grep)", "command(rg)", "command(find)",
		)
		return map[string]any{
			"toolPermission":    "request-review",
			"trustedWorkspaces": workspaces,
			"permissions": map[string]any{
				"allow": allow,
				"deny":  []string{"write_file(*)"},
			},
		}
	}
	allow := make([]string, 0, len(workspaces)+len(checks))
	for _, ws := range workspaces {
		allow = append(allow, "write_file("+ws+")")
	}
	seen := map[string]bool{}
	for _, check := range checks {
		if len(check.Argv) == 0 {
			continue
		}
		prog := strings.TrimSpace(check.Argv[0])
		if prog == "" || strings.ContainsAny(prog, ",() \t\r\n") || seen[prog] {
			continue
		}
		seen[prog] = true
		allow = append(allow, "command("+prog+")")
	}
	return map[string]any{
		"toolPermission":    "proceed-in-sandbox",
		"trustedWorkspaces": workspaces,
		"permissions":       map[string]any{"allow": allow},
	}
}

func option(name, value string) []string {
	if value == "" {
		return nil
	}
	return []string{name, value}
}

func claudeAllowedTools(readOnly bool, checks []workflowrunner.Check) []string {
	if readOnly {
		return []string{"Read", "Grep", "Glob", "Bash(git diff:*)", "Bash(git show:*)", "Bash(git log:*)", "Bash(git status:*)"}
	}
	allowed := []string{"Read", "Grep", "Glob", "Edit", "Write"}
	seen := map[string]bool{}
	for _, check := range checks {
		if len(check.Argv) == 0 {
			continue
		}
		prog := strings.TrimSpace(check.Argv[0])
		if prog == "" || strings.ContainsAny(prog, ",() \t\r\n") || seen[prog] {
			continue
		}
		seen[prog] = true
		allowed = append(allowed, "Bash("+prog+":*)")
	}
	return allowed
}

var errEvent = errors.New("an event of the host is not a JSON object")

// claude reads one event of `claude --print --output-format stream-json`.
func (said *answer) claude(data []byte) error {
	var event struct {
		Type, Subtype, Model, Result string
		Session                      string          `json:"session_id"`
		Failed                       bool            `json:"is_error"`
		Output                       json.RawMessage `json:"structured_output"`
		Usage                        struct {
			Input   int64 `json:"input_tokens"`
			Output  int64 `json:"output_tokens"`
			Cached  int64 `json:"cache_read_input_tokens"`
			Created int64 `json:"cache_creation_input_tokens"`
		}
	}
	if json.Unmarshal(data, &event) != nil {
		return errEvent
	}
	switch {
	case event.Type == "system" && event.Subtype == "init":
		if said.session != "" && said.session != event.Session {
			return errors.New("the host started a second session")
		}
		said.session, said.model = event.Session, event.Model
	case event.Type == "result" && (event.Failed || event.Subtype != "success"):
		return errors.New(diagnose(event.Result))
	case event.Type == "result":
		if event.Session != said.session || said.done {
			return errors.New("the result names another session, or is the second one")
		}
		u := event.Usage
		said.result, said.done = event.Output, true
		said.usage = map[string]int64{"input_tokens": u.Input + u.Cached + u.Created, "cached_input_tokens": u.Cached, "output_tokens": u.Output}
	}
	return nil
}

// codex reads one event of `codex exec --json`. Codex reports a warning about
// the user's configuration as an item of type error, and a retry as an error
// event: neither ends the turn.
func (said *answer) codex(data []byte) error {
	var event struct {
		Type    string
		Session string `json:"thread_id"`
		Error   struct{ Message string }
		Item    struct{ Type, Message string }
		Usage   struct {
			Input     int64 `json:"input_tokens"`
			Cached    int64 `json:"cached_input_tokens"`
			Output    int64 `json:"output_tokens"`
			Reasoning int64 `json:"reasoning_output_tokens"`
		}
	}
	if json.Unmarshal(data, &event) != nil {
		return errEvent
	}
	switch event.Type {
	case "thread.started":
		if said.session != "" {
			return errors.New("the host started a second session")
		}
		said.session = event.Session
	case "turn.completed":
		u := event.Usage
		said.done = true
		if said.usage == nil {
			said.usage = map[string]int64{}
		}
		said.usage["input_tokens"] += u.Input
		said.usage["cached_input_tokens"] += u.Cached
		said.usage["output_tokens"] += u.Output
		said.usage["reasoning_output_tokens"] += u.Reasoning
	case "turn.failed":
		return errors.New(diagnose(event.Error.Message))
	case "item.completed":
		if event.Item.Type == "error" && strings.HasPrefix(event.Item.Message, "model rerouted:") {
			return errors.New("the host used another model than the assigned one")
		}
	}
	return nil
}

// agy reads one NDJSON event of `agy --output-format stream-json`.
func (said *answer) agy(data []byte) error {
	var event struct {
		Event          string `json:"event"`
		ConversationID string `json:"conversation_id"`
		Init           *struct {
			Model string `json:"model"`
		} `json:"init"`
		Result *struct {
			ConversationID   string          `json:"conversation_id"`
			Status           string          `json:"status"`
			Response         string          `json:"response"`
			Error            json.RawMessage `json:"error"`
			StructuredOutput json.RawMessage `json:"structured_output"`
			DeniedActions    []struct {
				Action string `json:"action"`
			} `json:"denied_actions"`
			Usage struct {
				Input     int64 `json:"input_tokens"`
				Output    int64 `json:"output_tokens"`
				Thinking  int64 `json:"thinking_tokens"`
				CacheRead int64 `json:"cache_read_tokens"`
			} `json:"usage"`
		} `json:"result"`
	}
	if json.Unmarshal(data, &event) != nil {
		return errEvent
	}
	switch event.Event {
	case "init":
		if said.session != "" && said.session != event.ConversationID {
			return errors.New("the host started a second session")
		}
		said.session = event.ConversationID
		if event.Init != nil && event.Init.Model != "" {
			said.model = event.Init.Model
		}
	case "result":
		if event.Result == nil {
			return errors.New("the host returned an empty result event")
		}
		r := event.Result
		if errText := agyErrorText(r.Error); r.Status != "SUCCESS" || errText != "" {
			return errors.New(diagnose(cmp.Or(errText, r.Status)))
		}
		if r.ConversationID != "" && said.session != "" && r.ConversationID != said.session || said.done {
			return errors.New("the result names another session, or is the second one")
		}
		if said.session == "" {
			said.session = r.ConversationID
		}
		out := bytes.TrimSpace(r.StructuredOutput)
		if len(out) == 0 {
			out = bytes.TrimSpace([]byte(r.Response))
		}
		if len(out) == 0 && len(r.DeniedActions) > 0 {
			return errors.New("the host's permissions blocked the assignment (" + r.DeniedActions[0].Action + ")")
		}
		u := r.Usage
		said.result, said.done = out, true
		said.usage = map[string]int64{
			"input_tokens":            u.Input + u.CacheRead,
			"cached_input_tokens":     u.CacheRead,
			"output_tokens":           u.Output,
			"reasoning_output_tokens": u.Thinking,
		}
	}
	return nil
}

func agyErrorText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Message != "" {
		return obj.Message
	}
	return string(raw)
}
