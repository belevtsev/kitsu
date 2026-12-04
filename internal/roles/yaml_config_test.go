package roles_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/belevtsev/kitsu/v3/internal/gitx"
	"github.com/belevtsev/kitsu/v3/internal/roles"
)

func TestLoadUnifiedYAMLDefaultsAndRoleOverrides(t *testing.T) {
	home := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(k, home)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "dev.md"), []byte("Always keep commits focused.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	yamlCfg := `version: 1
paths:
  tests: ["**/*_test.go"]
defaults:
  host: agy
  model: gemini-4-neon-high
  effort: high
roles:
  developer:
    instructions: "Follow Go idioms."
    instructions_file: docs/dev.md
  reviewer:
    host: claude
    model: sonnet
`
	if err := os.WriteFile(filepath.Join(root, "kitsu.yaml"), []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := roles.Load(root)
	if err != nil {
		t.Fatalf("roles.Load: %v", err)
	}
	if cfg.Version != roles.WorkflowConfigVersion || cfg.ConfiguredHost("developer") != "agy" || cfg.ConfiguredHost("reviewer") != "claude" {
		t.Fatalf("unexpected hosts: version=%d dev=%q rev=%q", cfg.Version, cfg.ConfiguredHost("developer"), cfg.ConfiguredHost("reviewer"))
	}
	if !slices.Equal(cfg.ExtraProtectedPaths(), []string{"docs/dev.md"}) {
		t.Errorf("ExtraProtectedPaths = %v", cfg.ExtraProtectedPaths())
	}

	resolved, err := cfg.ResolveWorkflow(root)
	if err != nil {
		t.Fatalf("ResolveWorkflow: %v", err)
	}
	dev := resolved["developer"]
	if dev.Host != "agy" || dev.Model.Model != "gemini-4-neon-high" || dev.Model.Effort != "high" ||
		dev.Instructions != "Follow Go idioms." || dev.InstructionsFile != "docs/dev.md" || len(dev.InstructionsHash) != 64 {
		t.Fatalf("unexpected resolved developer: %+v", dev)
	}
	rev := resolved["reviewer"]
	if rev.Host != "claude" || rev.Model.Model != "sonnet" || rev.Model.Effort != "high" {
		t.Fatalf("unexpected resolved reviewer: %+v", rev)
	}
}

func TestProtectedPathsIncludeYAMLAndInstructionsFile(t *testing.T) {
	for _, p := range []string{"kitsu.yaml", "kitsu.yml"} {
		if !roles.ProtectedWorkflowPath(p) {
			t.Errorf("expected %s to be protected", p)
		}
	}
	violations, err := roles.CheckWithProtected("developer", []gitx.Change{{Path: "docs/dev.md", Kind: "modified"}}, []string{"**/*_test.go"}, "", []string{"docs/dev.md"})
	if err != nil || len(violations) != 1 {
		t.Fatalf("expected extra protected instructions_file violation, got %v (err=%v)", violations, err)
	}
}

func TestEditYAMLSelectionRoundTripsPreservingChecks(t *testing.T) {
	orig := `# Unified config
version: 1
checks:
  - id: unit
    run: [go, test, ./... ]
defaults:
  host: agy
`
	updated, err := roles.EditYAMLSelection("kitsu.yaml", []byte(orig), "claude", "reviewer", roles.Model{Model: "opus", Effort: "high"}, nil, false)
	if err != nil {
		t.Fatalf("EditYAMLSelection: %v", err)
	}
	if !strings.Contains(string(updated), "# Unified config") || !strings.Contains(string(updated), "id: unit") {
		t.Fatalf("EditYAMLSelection dropped checks or comments:\n%s", updated)
	}
	cfg, err := roles.ParseYAML("kitsu.yaml", updated)
	if err != nil {
		t.Fatalf("ParseYAML after edit: %v", err)
	}
	if cfg.ConfiguredHost("reviewer") != "claude" || cfg.Models["claude"]["reviewer"].Model != "opus" || cfg.Models["claude"]["reviewer"].Effort != "high" {
		t.Fatalf("unexpected edited reviewer: host=%q model=%+v", cfg.ConfiguredHost("reviewer"), cfg.Models["claude"]["reviewer"])
	}
	cleared, err := roles.ResetYAMLConfiguredEffort("kitsu.yaml", updated, "claude", "reviewer")
	if err != nil {
		t.Fatalf("ResetYAMLConfiguredEffort: %v", err)
	}
	cfg2, err := roles.ParseYAML("kitsu.yaml", cleared)
	if err != nil || cfg2.Models["claude"]["reviewer"].Effort != "" {
		t.Fatalf("effort was not cleared: %+v (err=%v)", cfg2, err)
	}
}
