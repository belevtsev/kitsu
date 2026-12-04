package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"text/tabwriter"

	"github.com/belevtsev/kitsu/v3/internal/gate"
	"github.com/belevtsev/kitsu/v3/internal/gitx"
	"github.com/belevtsev/kitsu/v3/internal/roles"
)

// taskName is the form of a task's name: lower-case words joined by hyphens.
var taskName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// runRoles prints the roles or runs a role command.
func runRoles(ctx context.Context, cfg Config, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "set", "reset":
			return runRolesEdit(ctx, cfg, args[1:], args[0] == "reset")
		case "check":
			return runRolesCheck(ctx, cfg, args[1:])
		case "text":
			return runRolesText(cfg, args[1:])
		}
	}
	flags := newFlags("roles")
	asJSON := flags.Bool("json", false, "")
	host, task := flags.String("host", "", ""), flags.String("task", "", "")
	p, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	if len(p.pos) > 0 || p.dash || (*host != "" && !roles.ValidHostName(*host)) || (*task != "" && !taskName.MatchString(*task)) {
		return usagef("usage: kitsu roles [--host claude|codex|agy] [--task <task>] [--json]; use `kitsu roles --help` for set, reset, check and text")
	}
	config, err := rolesConfig(ctx)
	if err != nil {
		return err
	}
	if *host != "" && !config.KnownHost(*host) {
		return usagef("usage: kitsu roles [--host claude|codex|agy] [--task <task>] [--json]; use `kitsu roles --help` for set, reset, check and text")
	}
	all := roles.All(config)
	if config.Version == roles.WorkflowConfigVersion {
		return printConfiguredRoles(cfg, all, config, *host, *asJSON)
	}
	return printLegacyRoles(cfg, all, config, *host, *asJSON)
}

func printLegacyRoles(cfg Config, all []roles.Role, config *roles.Config, host string, asJSON bool) error {
	if host != "" {
		return printHostRoles(cfg, all, config, host, asJSON)
	}
	if asJSON {
		return printRolesJSON(cfg, all, config)
	}
	var table strings.Builder
	w := tabwriter.NewWriter(&table, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ROLE\tCLAUDE CODE\tCODEX\tAGY\tTEXT")
	for _, r := range all {
		fmt.Fprintf(w, "%s\t%s, %s\t%s, %s\t%s, %s\t%d\n", r.ID,
			roleModelText(r.Models["claude"].Model), r.Models["claude"].Effort,
			roleModelText(r.Models["codex"].Model), r.Models["codex"].Effort,
			roleModelText(r.Models["agy"].Model), r.Models["agy"].Effort, roles.TextSize(r.ID))
	}
	if err := w.Flush(); err != nil {
		return failf("%v", err)
	}
	// The job and the paths go below the row of a role, so that the table
	// fits a terminal (U15).
	rows := strings.Split(table.String(), "\n")
	writeRoleLine(cfg.Out, rows[0])
	for i, r := range all {
		writeRoleLine(cfg.Out, fmt.Sprintf("%s\n    %s\n    May write: %s.", rows[i+1], r.Job, r.Writes))
		printRoleSkillLists(cfg, config, r.ID, "    Skills")
	}
	printRoleSkillLists(cfg, config, roles.Coordinator, "Coordinator skills")
	fmt.Fprintf(cfg.Out, "\nTEXT is the size of the role's text in characters; the coordinator's instructions have %d.\n", roles.TextSize(roles.Coordinator))
	fmt.Fprintf(cfg.Out, "Use `kitsu roles set <role> --host claude|codex|agy --model <model> --reasoning <effort>`.\nOverrides and test paths live in %s.\n", roles.FileName)
	return nil
}

func printHostRoles(cfg Config, all []roles.Role, config *roles.Config, host string, asJSON bool) error {
	type entry struct {
		ID        string      `json:"id"`
		Job       string      `json:"job"`
		Writes    string      `json:"writes"`
		TextChars int         `json:"text_chars"`
		Model     roles.Model `json:"model"`
		Skills    []string    `json:"skills"`
	}
	if asJSON {
		out := struct {
			Host              string   `json:"host"`
			Roles             []entry  `json:"roles"`
			CoordinatorChars  int      `json:"coordinator_text_chars"`
			CoordinatorSkills []string `json:"coordinator_skills"`
		}{Host: host, CoordinatorChars: roles.TextSize(roles.Coordinator), CoordinatorSkills: selectedSkills(config, host, roles.Coordinator)}
		for _, r := range all {
			out.Roles = append(out.Roles, entry{ID: r.ID, Job: r.Job, Writes: r.Writes, TextChars: roles.TextSize(r.ID), Model: r.Models[host], Skills: selectedSkills(config, host, r.ID)})
		}
		return printJSON(cfg, out)
	}
	var table strings.Builder
	w := tabwriter.NewWriter(&table, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "ROLE\t%s\tTEXT\n", strings.ToUpper(host))
	for _, r := range all {
		fmt.Fprintf(w, "%s\t%s, %s\t%d\n", r.ID, roleModelText(r.Models[host].Model), r.Models[host].Effort, roles.TextSize(r.ID))
	}
	if err := w.Flush(); err != nil {
		return failf("%v", err)
	}
	rows := strings.Split(table.String(), "\n")
	writeRoleLine(cfg.Out, rows[0])
	for i, r := range all {
		writeRoleLine(cfg.Out, fmt.Sprintf("%s\n    %s\n    May write: %s.", rows[i+1], r.Job, r.Writes))
		writeRoleLine(cfg.Out, "    Skills: "+skillListText(selectedSkills(config, host, r.ID)))
	}
	writeRoleLine(cfg.Out, "Coordinator skills: "+skillListText(selectedSkills(config, host, roles.Coordinator)))
	return nil
}

type configuredRoleView struct {
	Role   string `json:"role"`
	Host   string `json:"host"`
	Job    string `json:"job"`
	Writes string `json:"writes"`
	roles.Model
	Skills []string `json:"skills"`
}

func viewConfiguredRole(config *roles.Config, role roles.Role) configuredRoleView {
	host := config.ConfiguredHost(role.ID)
	return configuredRoleView{
		Role: role.ID, Host: host, Job: role.Job, Writes: role.Writes, Model: role.Models[host],
		Skills: selectedSkills(config, host, role.ID),
	}
}

func printConfiguredRoles(cfg Config, all []roles.Role, config *roles.Config, host string, asJSON bool) error {
	rows := make([]configuredRoleView, 0, len(all))
	for _, role := range all {
		if host == "" || config.ConfiguredHost(role.ID) == host {
			rows = append(rows, viewConfiguredRole(config, role))
		}
	}
	if asJSON {
		return printJSON(cfg, struct {
			Version int                  `json:"version"`
			Roles   []configuredRoleView `json:"roles"`
		}{Version: config.Version, Roles: rows})
	}
	var table strings.Builder
	w := tabwriter.NewWriter(&table, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ROLE\tHOST\tMODEL\tREASONING")
	for _, row := range rows {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", row.Role, row.Host, roleModelText(row.Model.Model), roleEffortText(row.Effort))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	lines := strings.Split(table.String(), "\n")
	writeRoleLine(cfg.Out, lines[0])
	for i, row := range rows {
		writeRoleLine(cfg.Out, lines[i+1])
		writeRoleLine(cfg.Out, "    Skills: "+skillListText(row.Skills))
	}
	return nil
}

func roleModelText(model string) string {
	if model == "" {
		return "host default"
	}
	return model
}

func roleEffortText(effort string) string {
	if effort == "" {
		return "host default"
	}
	return effort
}

// rolesConfig reads kitsu-roles.toml of the repository the command runs in.
// Outside a repository the roles have their defaults.
func rolesConfig(ctx context.Context) (*roles.Config, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, failf("%v", err)
	}
	repo, err := gitx.Open(ctx, dir)
	if err != nil || repo.Root == "" {
		config, err := roles.LoadPersonal()
		if err != nil {
			return nil, failf("%v", err)
		}
		return config, nil
	}
	config, err := roles.Load(repo.Root)
	if err != nil {
		return nil, failf("%v", err)
	}
	return config, nil
}

// The legacy CLI host preference cannot select a version 2 repository role.
func uxUsesConfiguredRoleHost(ctx context.Context, command string, args []string) bool {
	switch command {
	case "role list", "role show", "role set", "role reset", "skill resolve", "skill attach", "skill detach", "skill clear", "skill reset":
	default:
		return false
	}
	flags := newFlags(command)
	global := flags.Bool("global", false, "")
	role := flags.String("role", "", "")
	for _, name := range []string{"host", "model", "reasoning", "skills", "root", "task", "workflow"} {
		flags.String(name, "", "")
	}
	flags.Bool("json", false, "")
	p, err := parseArgs(flags, args)
	if err != nil || *global {
		return false
	}
	roleOperand := strings.HasPrefix(command, "role ") || command == "skill resolve"
	if roleOperand && len(p.pos) > 0 {
		*role = p.pos[0]
	}
	if *role == roles.Coordinator && command != "role list" {
		return false
	}
	config, err := rolesConfig(ctx)
	return err != nil || config.Version == roles.WorkflowConfigVersion
}

func printRolesJSON(cfg Config, all []roles.Role, config *roles.Config) error {
	type entry struct {
		ID        string                 `json:"id"`
		Job       string                 `json:"job"`
		Writes    string                 `json:"writes"`
		TextChars int                    `json:"text_chars"`
		Models    map[string]roles.Model `json:"models"`
		Skills    map[string][]string    `json:"skills"`
	}
	out := struct {
		Roles             []entry             `json:"roles"`
		CoordinatorChars  int                 `json:"coordinator_text_chars"`
		CoordinatorSkills map[string][]string `json:"coordinator_skills"`
	}{CoordinatorChars: roles.TextSize(roles.Coordinator), CoordinatorSkills: roleSkills(config, roles.Coordinator)}
	for _, r := range all {
		out.Roles = append(out.Roles, entry{ID: r.ID, Job: r.Job, Writes: r.Writes, TextChars: roles.TextSize(r.ID), Models: r.Models, Skills: roleSkills(config, r.ID)})
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return failf("%v", err)
	}
	fmt.Fprintln(cfg.Out, string(data))
	return nil
}

// runRolesText prints the one text of a role, for a host that has no role
// files of its own.
func runRolesText(cfg Config, args []string) error {
	p, err := parseArgs(newFlags("roles text"), args)
	if err != nil {
		return err
	}
	if len(p.pos) != 1 || p.dash {
		return usagef("usage: kitsu roles text <role>; the roles are %s, and %s", strings.Join(roles.IDs(), ", "), roles.Coordinator)
	}
	text, err := roles.Text(p.pos[0])
	if err != nil {
		return usagef("%v", err)
	}
	fmt.Fprint(cfg.Out, text)
	return nil
}

// runRolesCheck compares what the working tree holds with a tree from
// before a role started, and says which paths the role changed outside its
// limit. It checks afterwards because no host can limit a shell to paths.
func runRolesCheck(ctx context.Context, cfg Config, args []string) error {
	flags := newFlags("roles check")
	from := flags.String("from", "", "")
	task := flags.String("task", "", "")
	finalize := flags.Bool("finalize", false, "")
	p, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	const usage = "usage: kitsu roles check <role> --from <tree> [--task <task>] [--finalize]"
	switch {
	case len(p.pos) != 1 || p.dash || *from == "":
		return usagef("%s", usage)
	case !roles.Known(p.pos[0]):
		return usagef("unknown role %q; the roles are %s", p.pos[0], strings.Join(roles.IDs(), ", "))
	case *task != "" && !taskName.MatchString(*task):
		return usagef("%q is not the name of a task: lower-case words joined by hyphens", *task)
	case *finalize && (p.pos[0] != "spec-writer" || *task == ""):
		return usagef("--finalize requires spec-writer and --task <task>; %s", usage)
	}
	role := p.pos[0]
	s, err := open(ctx, cfg, true)
	if err != nil {
		return err
	}
	config, err := roles.Load(s.repo.Root)
	if err != nil {
		return failf("%v", err)
	}
	changes, before, err := s.changedSince(ctx, *from)
	if err != nil {
		return failf("%v", err)
	}
	var outside []roles.Violation
	if *finalize {
		outside, err = s.checkFinalization(ctx, changes, before, *task)
	} else {
		outside, err = roles.CheckWithProtected(role, changes, config.Tests, *task, config.ExtraProtectedPaths())
	}
	switch {
	case errors.Is(err, roles.ErrNeedsTask):
		return usagef("%v; %s", err, usage)
	case err != nil:
		return failf("%v", err)
	}
	if gate.State(ctx, s.repo) != gate.Installed {
		s.warn([]string{hooksAdvice(ctx, s.repo)})
	}
	return printRoleCheck(cfg, role, *from, len(changes), outside)
}

func printRoleCheck(cfg Config, role, from string, changed int, outside []roles.Violation) error {
	if len(outside) == 0 {
		fmt.Fprintf(cfg.Out, "`%s` stayed within its limit: %s from %s\n", role, plural(changed, "path differs", "paths differ"), from)
		return nil
	}
	fmt.Fprintf(cfg.Out, "`%s` changed %d of %d paths outside its limit:\n", role, len(outside), changed)
	for _, v := range outside {
		fmt.Fprintf(cfg.Out, "  %s (%s): %s\n", v.Path, v.Kind, v.Why)
	}
	advice := "start `%s` again with these paths; do not accept the work and do not repair it yourself\n"
	for _, r := range roles.All(nil) {
		if r.ID == role && r.Writes == "nothing" {
			advice = "`%s` writes nothing: ask the developer to remove these paths, or remove them after their yes; do not accept the work\n"
		}
	}
	fmt.Fprintf(cfg.Out, advice, role)
	return exit(ExitNotVerified)
}

// changedSince lists the paths of the working tree, as it is on disk, that
// differ from a tree, and returns that starting tree's resolved id.
func (s *session) changedSince(ctx context.Context, from string) ([]gitx.Change, string, error) {
	before, found, err := s.repo.TreeOf(ctx, from)
	if err != nil {
		return nil, "", err
	}
	if !found {
		return nil, "", fmt.Errorf("`%s` names no tree of this repository", from)
	}
	snapshot, err := s.repo.Snapshot(ctx, s.store.Tmp())
	if err != nil {
		return nil, "", err
	}
	changes, err := s.repo.Diff(ctx, before, snapshot)
	return changes, before, err
}

func (s *session) checkFinalization(ctx context.Context, changes []gitx.Change, before, task string) ([]roles.Violation, error) {
	var entries []string
	err := s.repo.Entries(ctx, before, func(_ []byte, path string) {
		if strings.HasPrefix(path, roles.ChangeFolder(task)+"specs/") {
			entries = append(entries, path)
		}
	})
	if err != nil {
		return nil, err
	}
	return roles.CheckFinalization(changes, task, entries)
}

func alignedHelp(rows ...[2]string) string {
	width := 0
	for _, row := range rows {
		width = max(width, len(row[0]))
	}
	var b strings.Builder
	b.WriteByte('\n')
	for _, row := range rows {
		fmt.Fprintf(&b, "  %-*s  %s\n", width, row[0], row[1])
	}
	return b.String()
}

func roleTableHelp() string {
	return alignedHelp(
		[2]string{"--host claude|codex|agy", "select a host; required with set and reset"},
		[2]string{"--json", "print the roles as one JSON object"},
		[2]string{"set <role>", "save model, reasoning, and/or skill overrides in kitsu-roles.toml"},
		[2]string{"--model <model>", "with set: change only this role's model for the selected host"},
		[2]string{"--reasoning <effort>", "with set: change reasoning effort; omit either option to keep its current setting"},
		[2]string{"--skills <references>", "with set: comma-separated skill IDs or unique names; an empty value clears selections"},
		[2]string{"--root <directory>", "with set and --skills: add an explicit skill root; repeat for more roots"},
		[2]string{"--global", "save or reset personal skills in the user config directory's kitsu/roles.toml; skills only"},
		[2]string{"reset <role>", "remove role overrides in the selected scope; repository skills then inherit personal choices"},
		[2]string{"--task <task>", "with check: set the task write scope"},
		[2]string{"check <role> --from <tree>", "exit 5 when writes since this tree exceed the role's scope"},
		[2]string{"--finalize", "with spec-writer and --task: allow current specs for capabilities in --from"},
		[2]string{"text <role>", "print one role's instructions, or coordinator"},
	)
}
