package localrunner

import (
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/belevtsev/kitsu/v3/internal/decl"
	"github.com/belevtsev/kitsu/v3/internal/workflowrunner"
)

func TestGenericHostLaunchModesAndOutputParsers(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"status":{"type":"string"}},"required":["status"]}`)
	job := workflowrunner.Job{
		Attempt: "ATTEMPT1234567890",
		Kind:    "implement",
		Role:    "developer",
		Host:    "opencode",
		Model:   "my-model",
		Effort:  "high",
		Prompt:  "Fix bug",
		Schema:  schema,
	}

	t.Run("stdin prompt with nested json result and usage", func(t *testing.T) {
		dir, tree := t.TempDir(), t.TempDir()
		spec := &decl.HostSpec{
			Protocol:    "generic",
			Command:     []string{"opencode", "run"},
			ModelFlag:   "--model",
			EffortFlag:  "--effort",
			Schema:      "prompt",
			Output:      "json",
			ResultPath:  "data.answer",
			SessionPath: "meta.session",
			UsagePaths:  decl.HostUsagePaths{Input: "usage.in", CachedInput: "usage.cached", Output: "usage.out"},
		}
		said := &answer{}
		args, stdin, parse, finish, err := launchWithSpec(job, spec, nil, dir, tree, said)
		if err != nil {
			t.Fatalf("launchWithSpec: %v", err)
		}
		if !slices.Equal(args, []string{"run", "--model", "my-model", "--effort", "high"}) {
			t.Fatalf("unexpected args: %v", args)
		}
		inBytes, _ := io.ReadAll(stdin)
		if !strings.Contains(string(inBytes), "Fix bug") || !strings.Contains(string(inBytes), "Required JSON Schema") {
			t.Fatalf("unexpected stdin prompt: %q", inBytes)
		}
		// Multi-line pretty JSON with fenced preamble.
		lines := []string{
			"Here is the output:",
			"```json",
			`{"meta":{"session":"sess-42"},"data":{"answer":{"status":"complete","note":"ok"}},"usage":{"in":500,"cached":100,"out":40}}`,
			"```",
		}
		for _, l := range lines {
			if err := parse([]byte(l)); err != nil {
				t.Fatal(err)
			}
		}
		if err := finish(); err != nil {
			t.Fatalf("finish: %v", err)
		}
		if !said.done || said.session != "sess-42" || string(said.result) != `{"status":"complete","note":"ok"}` ||
			said.usage["input_tokens"] != 500 || said.usage["cached_input_tokens"] != 100 || said.usage["output_tokens"] != 40 {
			t.Fatalf("unexpected answer: %+v", said)
		}
	})

	t.Run("readonly command, file prompt, file schema, json-file output, fallback session", func(t *testing.T) {
		dir, tree := t.TempDir(), t.TempDir()
		roJob := job
		roJob.ReadOnly = true
		spec := &decl.HostSpec{
			Command:         []string{"mycli", "edit"},
			ReadOnlyCommand: []string{"mycli", "review"},
			Prompt:          "file",
			PromptFlag:      "--prompt-file",
			Schema:          "file",
			SchemaFlag:      "--schema-file",
			Output:          "json-file",
			OutputFlag:      "--out",
		}
		said := &answer{}
		args, stdin, _, finish, err := launchWithSpec(roJob, spec, nil, dir, tree, said)
		if err != nil {
			t.Fatalf("launchWithSpec: %v", err)
		}
		if stdin != nil || args[0] != "review" || !slices.Contains(args, "--prompt-file") || !slices.Contains(args, "--schema-file") || !slices.Contains(args, "--out") {
			t.Fatalf("unexpected readonly args/stdin: %v %v", args, stdin)
		}
		outIdx := slices.Index(args, "--out")
		if err := os.WriteFile(args[outIdx+1], []byte(`{"decision":"approve","note":"clean","findings":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := finish(); err != nil {
			t.Fatalf("finish: %v", err)
		}
		if !said.done || said.session != "local-"+job.Attempt || !strings.Contains(string(said.result), `"approve"`) {
			t.Fatalf("unexpected json-file answer: %+v", said)
		}
	})

	t.Run("jsonl output picks matching result_path line", func(t *testing.T) {
		dir, tree := t.TempDir(), t.TempDir()
		spec := &decl.HostSpec{
			Command:    []string{"mycli"},
			Output:     "jsonl",
			ResultPath: "structured",
		}
		said := &answer{}
		_, _, parse, finish, err := launchWithSpec(job, spec, nil, dir, tree, said)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range []string{
			`{"event":"log","msg":"starting"}`,
			`{"event":"done","structured":"{\"status\":\"complete\",\"note\":\"via jsonl\"}"}`,
			`{"event":"telemetry","ms":123}`,
		} {
			if err := parse([]byte(line)); err != nil {
				t.Fatal(err)
			}
		}
		if err := finish(); err != nil {
			t.Fatalf("finish: %v", err)
		}
		if !said.done || string(said.result) != `{"status":"complete","note":"via jsonl"}` {
			t.Fatalf("unexpected jsonl answer: %+v", said)
		}
	})
}

func TestWrappedBuiltInHostLaunchPreservesProtocol(t *testing.T) {
	tree := t.TempDir()
	job := workflowrunner.Job{
		Kind: "review", Role: "reviewer", Host: "my-wrap", ReadOnly: true,
		Prompt: "Review it", Schema: json.RawMessage(`{"type":"object"}`),
	}
	for _, tc := range []struct {
		proto string
		check func(t *testing.T, args []string)
	}{
		{
			proto: "claude",
			check: func(t *testing.T, args []string) {
				dash := slices.Index(args, "--")
				extra := slices.Index(args, "--verbose-extra")
				if dash < 0 || extra < 0 || extra > dash {
					t.Errorf("claude extra_args should precede --: %v", args)
				}
			},
		},
		{
			proto: "codex",
			check: func(t *testing.T, args []string) {
				if args[len(args)-1] != "-" || !slices.Contains(args, "--verbose-extra") {
					t.Errorf("codex extra_args should precede trailing -: %v", args)
				}
			},
		},
		{
			proto: "agy",
			check: func(t *testing.T, args []string) {
				if !slices.Contains(args, "--sandbox") || !slices.Contains(args, "--verbose-extra") {
					t.Errorf("agy wrapped args missing flags: %v", args)
				}
			},
		},
	} {
		t.Run(tc.proto, func(t *testing.T) {
			spec := &decl.HostSpec{
				Protocol:  tc.proto,
				ExtraArgs: []string{"--verbose-extra"},
			}
			args, _, _, _, err := launchWithSpec(job, spec, nil, t.TempDir(), tree, &answer{})
			if err != nil {
				t.Fatalf("launchWithSpec(%s): %v", tc.proto, err)
			}
			tc.check(t, args)
		})
	}
}
