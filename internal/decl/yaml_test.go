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
