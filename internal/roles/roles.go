// Package roles holds the seven roles of the workflow: what each does, the
// model it runs on, what it may write, and its text.
package roles

import (
	"errors"
	"fmt"
	"strings"

	"github.com/belevtsev/kitsu/v3/internal/decl"
	"github.com/belevtsev/kitsu/v3/internal/gitx"
)

// Hosts are the built-in agent hosts a role has default models on.
var Hosts = []string{"claude", "codex", "agy"}

// ValidHostName reports whether name is a valid built-in or custom host identifier.
func ValidHostName(name string) bool { return decl.ValidHostName(name) }

// Model is the model and the effort a role runs with on one host.
type Model struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

// Role is one of the seven roles.
type Role struct {
	ID     string
	Job    string // one line
	Writes string // what it may change, for a reader
	Models map[string]Model
	// Tools are the tools its Claude Code file allows. None of the roles
	// has the tool that starts another role.
	Tools []string
}

var (
	substantive  = map[string]Model{"claude": {"opus", "high"}, "codex": {"gpt-6.1-sol", "high"}, "agy": {"", "high"}}
	testWriting  = map[string]Model{"claude": {"sonnet", "high"}, "codex": {"gpt-6.1-sol", "high"}, "agy": {"", "high"}}
	implementing = map[string]Model{"claude": {"sonnet", "high"}, "codex": {"gpt-6.1-terra", "high"}, "agy": {"", "high"}}
	// deciding is for the design and for its review: a review never runs at
	// a lower effort than the work it reviews.
	deciding = map[string]Model{"claude": {"opus", "max"}, "codex": {"gpt-6.1-sol", "max"}, "agy": {"", "high"}}
	// dailyReview is the reviewer of a daily task. It reads one diff against
	// one request on every task that requires a review, so it starts cheaper
	// than the review of a design. Its effect on what a review finds is not
	// measured yet.
	dailyReview = map[string]Model{"claude": {"sonnet", "high"}, "codex": {"gpt-6.1-sol", "high"}, "agy": {"", "high"}}
	writing     = []string{"Read", "Grep", "Glob", "Edit", "Write", "Skill"}
	building    = []string{"Read", "Grep", "Glob", "Edit", "Write", "Bash", "Skill"}
)

// defaults lists the roles in the order a task meets them.
var defaults = []Role{
	{
		ID: "lookup", Job: "Finds files, facts and existing specifications, and reports where they are.",
		Writes: "nothing",
		Models: map[string]Model{"claude": {"haiku", "medium"}, "codex": {"gpt-6-luna", "medium"}, "agy": {"", "medium"}},
		Tools:  []string{"Read", "Grep", "Glob", "WebFetch", "WebSearch", "Skill"},
	},
	{
		ID: "spec-writer", Job: "Writes the requirements and their scenarios from the request and its sources.",
		Writes: "proposal.md and specs/ of the task's change folder",
		Models: substantive, Tools: writing,
	},
	{
		ID: "architect", Job: "Designs the building blocks, their dependencies and the tasks.",
		Writes: "design.md and tasks.md of the task's change folder",
		Models: deciding, Tools: writing,
	},
	{
		ID: "quality-engineer", Job: "Writes the tests of the scenarios before the code exists.",
		Writes: "test paths, and tests.md of the task's change folder",
		Models: testWriting, Tools: building,
	},
	{
		ID: "developer", Job: "Writes the code that makes the tests pass, within the design.",
		Writes: "outside kitsu.toml, kitsu.yaml, kitsu-roles.toml, kitsu-advisers.toml and openspec/; tests: add only",
		Models: implementing, Tools: building,
	},
	{
		ID: "reviewer", Job: "Reviews a specification, a design or code that another role wrote, and reports findings.",
		Writes: "nothing",
		Models: deciding, Tools: []string{"Read", "Grep", "Glob", "Bash", "Skill"},
	},
	{
		ID: "git", Job: "Runs the checks and makes the commit through the gate.",
		Writes: "nothing",
		Models: map[string]Model{"claude": {"haiku", "low"}, "codex": {"gpt-6-luna", "low"}, "agy": {"", "low"}},
		Tools:  []string{"Read", "Grep", "Glob", "Bash", "Skill"},
	},
}

// IDs lists the ids of the seven roles.
func IDs() []string {
	ids := make([]string, len(defaults))
	for i, r := range defaults {
		ids[i] = r.ID
	}
	return ids
}

// Known says whether id names a role.
func Known(id string) bool {
	for _, r := range defaults {
		if r.ID == id {
			return true
		}
	}
	return false
}

// All lists the roles with the models the configuration gives them. Version 2
// lists only assigned roles and hosts. A nil configuration gives the defaults.
func All(cfg *Config) []Role {
	out := make([]Role, 0, len(defaults))
	for _, role := range defaults {
		hosts := Hosts
		if cfg != nil && cfg.Version == WorkflowConfigVersion {
			host := cfg.ConfiguredHost(role.ID)
			if host == "" {
				continue
			}
			hosts = []string{host}
		}
		models := make(map[string]Model, len(hosts))
		for _, host := range hosts {
			models[host] = cfg.roleModel(role, host)
		}
		role.Models = models
		out = append(out, role)
	}
	return out
}

func (c *Config) roleModel(role Role, host string) Model {
	model := role.Models[host]
	if c == nil {
		return model
	}
	selected := c.Models[host][role.ID]
	if selected.Model != "" {
		model.Model = selected.Model
	}
	if c.Version == WorkflowConfigVersion || selected.Effort != "" {
		model.Effort = selected.Effort
	}
	return model
}

// daily gives the reviewer of a daily task its own default. A model or an
// effort that the repository or the developer set still applies.
func (c *Config) daily(id string, s *SpecialistSettings) *SpecialistSettings {
	if s != nil && id == "reviewer" {
		s.Model = c.roleModel(Role{ID: id, Models: dailyReview}, s.Host)
	}
	return s
}

// Reasons a limit cannot be checked.
var (
	ErrNeedsTests = errors.New(FileName + " must name the test paths under [paths], as tests = [...]: the limits of `developer` and `quality-engineer` depend on them")
	ErrNeedsTask  = errors.New("this role writes into the change folder of a task; name the task with --task")
)

// Violation is a path a role changed outside its limit.
type Violation struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	Why  string `json:"why"`
}

// ChangeFolder is the folder of a task, with a final slash.
func ChangeFolder(task string) string { return "openspec/changes/" + task + "/" }

// Check compares what changed with what the role may change. tests are the
// test path patterns of kitsu-roles.toml; task may be empty.
func Check(role string, changes []gitx.Change, tests []string, task string) ([]Violation, error) {
	return CheckWithProtected(role, changes, tests, task, nil)
}

// CheckWithProtected also treats repository-relative paths in extraProtected
// (such as role instructions files or custom host config paths) as protected.
func CheckWithProtected(role string, changes []gitx.Change, tests []string, task string, extraProtected []string) ([]Violation, error) {
	allowed, err := limit(role, tests, task)
	if err != nil {
		return nil, err
	}
	return check(changes, allowed, extraProtected), nil
}

func check(changes []gitx.Change, allowed func(gitx.Change) string, extraProtected []string) []Violation {
	var out []Violation
	for _, change := range changes {
		why := allowed(change)
		if ProtectedWorkflowPath(change.Path) || matchesExtraProtected(change.Path, extraProtected) {
			why = "workers may not change workflow, host, or Git control files"
		}
		if why != "" {
			out = append(out, Violation{Path: change.Path, Kind: change.Kind, Why: why})
		}
	}
	return out
}

func matchesExtraProtected(path string, extra []string) bool {
	lower := strings.ToLower(path)
	for _, p := range extra {
		p = strings.ToLower(strings.TrimSuffix(p, "/"))
		if p != "" && (lower == p || strings.HasPrefix(lower, p+"/")) {
			return true
		}
	}
	return false
}

// CheckFinalization checks only writes to the current specifications of
// capabilities present in the task's starting tree. Entries must come from
// that tree, so a role cannot expand its scope by adding a capability.
func CheckFinalization(changes []gitx.Change, task string, entries []string) ([]Violation, error) {
	allowed := map[string]bool{}
	prefix := ChangeFolder(task) + "specs/"
	for _, entry := range entries {
		rest, found := strings.CutPrefix(entry, prefix)
		capability, file, _ := strings.Cut(rest, "/")
		if found && capability != "" && file == "spec.md" {
			allowed["openspec/specs/"+capability+"/spec.md"] = true
		}
	}
	if len(allowed) == 0 {
		return nil, fmt.Errorf("%s has no capability specification in the starting tree", prefix)
	}
	return check(changes, func(c gitx.Change) string {
		if allowed[c.Path] {
			return ""
		}
		return "`spec-writer` finalization may change only openspec/specs/<capability>/spec.md for capabilities of the task in the starting tree"
	}, nil), nil
}

// limit gives the rule of one role: a function that returns why a change is
// outside the limit, or nothing.
func limit(role string, tests []string, task string) (func(gitx.Change) string, error) {
	folder := ChangeFolder(task)
	within := func(ok bool, what string) string {
		if ok {
			return ""
		}
		return fmt.Sprintf("`%s` may change only %s", role, what)
	}
	switch role {
	case "lookup", "reviewer", "git":
		return func(gitx.Change) string { return fmt.Sprintf("`%s` may change nothing", role) }, nil
	case "spec-writer":
		if task == "" {
			return nil, ErrNeedsTask
		}
		return func(c gitx.Change) string {
			return within(c.Path == folder+"proposal.md" || strings.HasPrefix(c.Path, folder+"specs/"), folder+"proposal.md and "+folder+"specs/")
		}, nil
	case "architect":
		if task == "" {
			return nil, ErrNeedsTask
		}
		return func(c gitx.Change) string {
			return within(c.Path == folder+"design.md" || c.Path == folder+"tasks.md", folder+"design.md and "+folder+"tasks.md")
		}, nil
	case "quality-engineer":
		if tests == nil {
			return nil, ErrNeedsTests
		}
		return func(c gitx.Change) string {
			record := task != "" && c.Path == folder+"tests.md"
			return within(record || decl.MatchAny(tests, c.Path), "the test paths and tests.md of the task's change folder")
		}, nil
	case "developer":
		if tests == nil {
			return nil, ErrNeedsTests
		}
		return func(c gitx.Change) string { return developerLimit(c, tests) }, nil
	}
	return nil, fmt.Errorf("unknown role %q; the roles are %s", role, strings.Join(IDs(), ", "))
}

func developerLimit(c gitx.Change, tests []string) string {
	switch {
	case c.Path == decl.FileName, c.Path == decl.YAMLFileName, c.Path == decl.YMLFileName, c.Path == FileName, c.Path == "kitsu-advisers.toml", strings.HasPrefix(c.Path, "openspec/"):
		return "`developer` may not change kitsu.toml, kitsu.yaml, kitsu-roles.toml, kitsu-advisers.toml or anything under openspec/"
	case decl.MatchAny(tests, c.Path) && c.Kind != "added":
		return "`developer` may add a test and may not change or remove one"
	}
	return ""
}
