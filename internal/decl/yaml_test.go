package decl_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/belevtsev/kitsu/v3/internal/decl"
)

func TestParseYAMLUnifiedDeclaration(t *testing.T) {
	input := `version: 1
require_review: true

workspace:
  share:
    - node_modules
    - .venv/

paths:
  tests:
    - "**/*_test.go"
    - "tests/**"

checks:
  - id: unit
    run: [go, test, ./... ]
    paths: ["**/*.go", "go.mod"]
    when: ["internal/**"]
    expect: "All Go unit tests pass"
    verify: true
    timeout: 5m

defaults:
  host: agy
  effort: high

roles:
  architect:
    host: codex
    model: gpt-6.1-sol
    reasoning: max
    instructions: "Keep designs small."
  developer:
    skills: [go-style]
    instructions_file: docs/dev.md
`
	f, err := decl.ParseYAML("kitsu.yaml", []byte(input))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	if f.Format != decl.FormatYAML || f.SourceName != "kitsu.yaml" || !f.RequireReview {
		t.Fatalf("unexpected header metadata: %+v", f)
	}
	if !slices.Equal(f.Workspace.Share, []string{"node_modules", ".venv"}) {
		t.Errorf("workspace.share = %v", f.Workspace.Share)
	}
	if !slices.Equal(f.Paths.Tests, []string{"**/*_test.go", "tests/**"}) {
		t.Errorf("paths.tests = %v", f.Paths.Tests)
	}
	if len(f.Checks) != 1 || f.Checks[0].ID != "unit" || f.Checks[0].Timeout != 5*time.Minute || !f.Checks[0].Verify {
		t.Fatalf("unexpected checks: %+v", f.Checks)
	}
	if f.Defaults.Host != "agy" || f.Defaults.Effort != "high" {
		t.Errorf("defaults = %+v", f.Defaults)
	}
	arch := f.Roles["architect"]
	if arch.Host != "codex" || arch.Model != "gpt-6.1-sol" || arch.Effort != "max" || arch.Instructions != "Keep designs small." {
		t.Errorf("architect = %+v", arch)
	}
	dev := f.Roles["developer"]
	if !slices.Equal(dev.Skills, []string{"go-style"}) || dev.InstructionsFile != "docs/dev.md" {
		t.Errorf("developer = %+v", dev)
	}
}

func TestParseYAMLRejectsInvalidFieldsAndConflicts(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"missing version", "checks: []\n", "`version` must be 1"},
		{"unknown top-level key", "version: 1\nfoo: bar\n", "unknown key `foo`"},
		{"effort and reasoning conflict", "version: 1\ndefaults:\n  host: agy\n  effort: high\n  reasoning: low\n", "cannot set both `effort` and `reasoning`"},
		{"escaping instructions_file", "version: 1\nroles:\n  developer:\n    host: agy\n    instructions_file: ../secret.md\n", "clean repository-relative path"},
		{"kitsu.yaml in workspace share", "version: 1\nworkspace:\n  share: [kitsu.yaml]\n", "clean repository-relative path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decl.ParseYAML("kitsu.yaml", []byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestLocateRootFailsClosedOnMixedFormats(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"yaml and yml":        {"kitsu.yaml": "version: 1\n", "kitsu.yml": "version: 1\n"},
		"yaml and kitsu.toml": {"kitsu.yaml": "version: 1\n", "kitsu.toml": "version = 1\n"},
		"yml and roles toml":  {"kitsu.yml": "version: 1\n", "kitsu-roles.toml": "version = 2\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for k, v := range files {
				if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := decl.LocateRoot(dir); err == nil || !strings.Contains(err.Error(), "conflicting") {
				t.Fatalf("expected conflict error for %s, got %v", name, err)
			}
		})
	}
}

func TestAppendYAMLPreservesSectionsAndComments(t *testing.T) {
	orig := `# Repo config
version: 1
defaults:
  host: agy
`
	updated, err := decl.AppendYAML([]byte(orig), "unit", []string{"go", "test", "./..."}, []string{"**/*.go"}, "5m")
	if err != nil {
		t.Fatalf("AppendYAML: %v", err)
	}
	text := string(updated)
	if !strings.Contains(text, "# Repo config") || !strings.Contains(text, "host: agy") {
		t.Fatalf("AppendYAML lost comments or defaults:\n%s", text)
	}
	parsed, err := decl.ParseYAML("kitsu.yaml", updated)
	if err != nil || len(parsed.Checks) != 1 || parsed.Checks[0].ID != "unit" {
		t.Fatalf("re-parse appended YAML: %+v, err=%v", parsed, err)
	}
}

func TestParseYAMLCustomHostsAndValidation(t *testing.T) {
	valid := `version: 1
hosts:
  opencode:
    protocol: generic
    command: [opencode, run, --format, json]
    readonly_command: [opencode, run, --format, json, --readonly]
    prompt: stdin
    model_flag: --model
    effort_flag: --effort
    schema: file
    schema_flag: --schema
    output: json
    result_path: data.result
    session_path: session_id
    usage_paths:
      input: usage.input_tokens
      cached_input: usage.cached_tokens
      output: usage.output_tokens
    env: [OPENAI_API_KEY, MY_TOKEN]
    skill_paths: [.agents/skills]
    protected_paths: [.opencode]
  agy-fast:
    protocol: agy
    command: [agy]
    extra_args: [--model, gemini-4-carbon-medium]
    env: [GEMINI_API_KEY]
`
	f, err := decl.ParseYAML("kitsu.yaml", []byte(valid))
	if err != nil {
		t.Fatalf("ParseYAML valid hosts: %v", err)
	}
	oc := f.Hosts["opencode"]
	if oc.EffectiveProtocol() != "generic" || oc.ResultPath != "data.result" || oc.UsagePaths.Input != "usage.input_tokens" || !slices.Equal(oc.ProtectedPaths, []string{".opencode"}) {
		t.Fatalf("unexpected opencode host: %+v", oc)
	}
	af := f.Hosts["agy-fast"]
	if af.EffectiveProtocol() != "agy" || !slices.Equal(af.ExtraArgs, []string{"--model", "gemini-4-carbon-medium"}) {
		t.Fatalf("unexpected agy-fast host: %+v", af)
	}

	invalidCases := []struct {
		name, yaml, want string
	}{
		{"shadow built-in", "version: 1\nhosts:\n  claude:\n    command: [claude]\n", "reserved"},
		{"relative binary", "version: 1\nhosts:\n  my-cli:\n    command: [./agent.sh]\n", "bare PATH program or an absolute path"},
		{"disallowed env GIT", "version: 1\nhosts:\n  my-cli:\n    command: [mycli]\n    env: [GIT_DIR]\n", "disallowed env variable"},
		{"disallowed env LD", "version: 1\nhosts:\n  my-cli:\n    command: [mycli]\n    env: [LD_PRELOAD]\n", "disallowed env variable"},
		{"wrapped with generic field", "version: 1\nhosts:\n  my-agy:\n    protocol: agy\n    output: json\n", "accepts only command, extra_args"},
		{"missing prompt_flag", "version: 1\nhosts:\n  my-cli:\n    command: [mycli]\n    prompt: flag\n", "requires `prompt_flag`"},
		{"missing schema_flag", "version: 1\nhosts:\n  my-cli:\n    command: [mycli]\n    schema: file\n", "requires `schema_flag`"},
		{"missing output_flag", "version: 1\nhosts:\n  my-cli:\n    command: [mycli]\n    output: json-file\n", "requires `output_flag`"},
		{"bad dotted path", "version: 1\nhosts:\n  my-cli:\n    command: [mycli]\n    result_path: bad..path\n", "dotted JSON field path"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decl.ParseYAML("kitsu.yaml", []byte(tc.yaml)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}
}
