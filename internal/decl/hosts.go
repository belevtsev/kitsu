package decl

import (
	"cmp"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// HostUsagePaths maps optional dotted JSON paths to Kitsu usage counters.
type HostUsagePaths struct {
	Input       string `json:"input,omitempty"`
	CachedInput string `json:"cached_input,omitempty"`
	Output      string `json:"output,omitempty"`
	Reasoning   string `json:"reasoning,omitempty"`
}

// HostSpec describes one custom CLI host or built-in protocol wrapper in kitsu.yaml.
type HostSpec struct {
	Protocol        string         `json:"protocol,omitempty"`
	Command         []string       `json:"command,omitempty"`
	ReadOnlyCommand []string       `json:"readonly_command,omitempty"`
	ExtraArgs       []string       `json:"extra_args,omitempty"`
	Prompt          string         `json:"prompt,omitempty"`
	PromptFlag      string         `json:"prompt_flag,omitempty"`
	ModelFlag       string         `json:"model_flag,omitempty"`
	EffortFlag      string         `json:"effort_flag,omitempty"`
	Schema          string         `json:"schema,omitempty"`
	SchemaFlag      string         `json:"schema_flag,omitempty"`
	Output          string         `json:"output,omitempty"`
	OutputFlag      string         `json:"output_flag,omitempty"`
	ResultPath      string         `json:"result_path,omitempty"`
	SessionPath     string         `json:"session_path,omitempty"`
	UsagePaths      HostUsagePaths `json:"usage_paths,omitempty"`
	Env             []string       `json:"env,omitempty"`
	SkillPaths      []string       `json:"skill_paths,omitempty"`
	ProtectedPaths  []string       `json:"protected_paths,omitempty"`
	Line            int            `json:"-"`
}

// EffectiveProtocol returns the normalized host protocol ("generic", "claude", "codex", or "agy").
func (s HostSpec) EffectiveProtocol() string { return cmp.Or(s.Protocol, "generic") }

// EffectiveCommand returns the argv slice used to launch this host.
func (s HostSpec) EffectiveCommand(readOnly bool) []string {
	if readOnly && len(s.ReadOnlyCommand) > 0 {
		return s.ReadOnlyCommand
	}
	if len(s.Command) > 0 {
		return s.Command
	}
	if p := s.EffectiveProtocol(); p != "generic" {
		return []string{p}
	}
	return nil
}

// ValidHostName reports whether name is a valid Kitsu host identifier.
func ValidHostName(name string) bool {
	return idPattern.MatchString(name) && !deviceName.MatchString(name)
}

var (
	reservedHostNames = []string{"claude", "codex", "agy", "default", "all"}
	envNamePattern    = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	blockedEnvNames   = []string{"PATH", "IFS", "BASH_ENV", "ENV"}
	dottedPathPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)
)

func (p *yamlParser) parseHosts(node *yaml.Node, line int) {
	if node.Kind != yaml.MappingNode {
		p.fail(line, "`hosts` must be a mapping of host names to configurations")
		return
	}
	p.file.Hosts = map[string]HostSpec{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			p.fail(k.Line, "host names under `hosts` must be strings")
			continue
		}
		name := k.Value
		if _, dup := p.file.Hosts[name]; dup {
			p.fail(k.Line, "duplicate host `%s` under hosts", Plain(name))
			continue
		}
		if !ValidHostName(name) {
			p.fail(k.Line, "host name `%s` must match [a-z0-9][a-z0-9_-]{0,39}", Plain(name))
			continue
		}
		if slices.Contains(reservedHostNames, name) {
			p.fail(k.Line, "host `%s` is reserved; choose a distinct name (use `protocol: %s` to wrap a built-in host)", name, name)
			continue
		}
		if v.Kind != yaml.MappingNode {
			p.fail(k.Line, "`hosts.%s` must be a mapping", name)
			continue
		}
		spec := p.parseHostSpec(name, v, k.Line)
		p.validateHostSpec(name, spec)
		p.file.Hosts[name] = spec
	}
}

func (p *yamlParser) parseHostSpec(name string, node *yaml.Node, line int) HostSpec {
	spec := HostSpec{Line: line}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if seen[k.Value] {
			p.fail(k.Line, "duplicate key `%s` under hosts.%s", Plain(k.Value), name)
			continue
		}
		seen[k.Value] = true
		p.applyHostField(name, &spec, k, v)
	}
	return spec
}

func (p *yamlParser) applyHostField(name string, spec *HostSpec, k, v *yaml.Node) {
	switch k.Value {
	case "protocol", "prompt", "prompt_flag", "model_flag", "effort_flag", "schema", "schema_flag", "output", "output_flag", "result_path", "session_path":
		text, ok := yamlString(v)
		if !ok || strings.ContainsAny(text, "\x00\r\n") {
			p.fail(k.Line, "`%s` under hosts.%s must be a single-line string", k.Value, name)
			return
		}
		setHostStringField(spec, k.Value, strings.TrimSpace(text))
	case "command", "readonly_command", "extra_args", "env", "skill_paths", "protected_paths":
		list, ok := yamlStringList(v)
		if !ok {
			p.fail(k.Line, "`%s` under hosts.%s must be a list of strings", k.Value, name)
			return
		}
		setHostListField(spec, k.Value, list)
	case "usage_paths":
		p.parseHostUsagePaths(name, spec, v, k.Line)
	default:
		p.fail(k.Line, "unknown key `%s` under hosts.%s", Plain(k.Value), name)
	}
}

func setHostStringField(spec *HostSpec, key, value string) {
	switch key {
	case "protocol":
		spec.Protocol = value
	case "prompt":
		spec.Prompt = value
	case "prompt_flag":
		spec.PromptFlag = value
	case "model_flag":
		spec.ModelFlag = value
	case "effort_flag":
		spec.EffortFlag = value
	case "schema":
		spec.Schema = value
	case "schema_flag":
		spec.SchemaFlag = value
	case "output":
		spec.Output = value
	case "output_flag":
		spec.OutputFlag = value
	case "result_path":
		spec.ResultPath = value
	case "session_path":
		spec.SessionPath = value
	}
}

func setHostListField(spec *HostSpec, key string, list []string) {
	switch key {
	case "command":
		spec.Command = list
	case "readonly_command":
		spec.ReadOnlyCommand = list
	case "extra_args":
		spec.ExtraArgs = list
	case "env":
		spec.Env = list
	case "skill_paths":
		spec.SkillPaths = list
	case "protected_paths":
		spec.ProtectedPaths = list
	}
}

func (p *yamlParser) parseHostUsagePaths(name string, spec *HostSpec, node *yaml.Node, line int) {
	if node.Kind != yaml.MappingNode {
		p.fail(line, "`usage_paths` under hosts.%s must be a mapping", name)
		return
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if seen[k.Value] {
			p.fail(k.Line, "duplicate key `%s` under hosts.%s.usage_paths", Plain(k.Value), name)
			continue
		}
		seen[k.Value] = true
		text, ok := yamlString(v)
		if !ok || !dottedPathPattern.MatchString(text) {
			p.fail(k.Line, "`hosts.%s.usage_paths.%s` must be a dotted JSON field path", name, Plain(k.Value))
			continue
		}
		switch k.Value {
		case "input":
			spec.UsagePaths.Input = text
		case "cached_input":
			spec.UsagePaths.CachedInput = text
		case "output":
			spec.UsagePaths.Output = text
		case "reasoning":
			spec.UsagePaths.Reasoning = text
		default:
			p.fail(k.Line, "unknown key `%s` under hosts.%s.usage_paths", Plain(k.Value), name)
		}
	}
}

func (p *yamlParser) validateHostSpec(name string, spec HostSpec) {
	proto := spec.EffectiveProtocol()
	if !slices.Contains([]string{"generic", "claude", "codex", "agy"}, proto) {
		p.fail(spec.Line, "`protocol` under hosts.%s must be generic, claude, codex, or agy", name)
		return
	}
	if len(spec.Command) > 0 {
		p.validateHostCommand(name, "command", spec.Command, spec.Line)
	}
	if len(spec.ReadOnlyCommand) > 0 {
		p.validateHostCommand(name, "readonly_command", spec.ReadOnlyCommand, spec.Line)
	}
	p.validateHostEnvAndPaths(name, spec)
	if proto != "generic" {
		p.validateWrappedHost(name, spec)
		return
	}
	p.validateGenericHost(name, spec)
}

func (p *yamlParser) validateHostCommand(name, field string, argv []string, line int) {
	prog := strings.TrimSpace(argv[0])
	if prog == "" || strings.ContainsAny(prog, "\x00\r\n") {
		p.fail(line, "`%s` under hosts.%s must begin with a non-empty program", field, name)
		return
	}
	if strings.ContainsAny(prog, `/\`) && !filepath.IsAbs(prog) {
		p.fail(line, "`%s` program %q under hosts.%s must be a bare PATH program or an absolute path", field, Plain(prog), name)
	}
}

func (p *yamlParser) validateHostEnvAndPaths(name string, spec HostSpec) {
	for _, env := range spec.Env {
		if !envNamePattern.MatchString(env) || slices.Contains(blockedEnvNames, env) ||
			strings.HasPrefix(env, "GIT_") || strings.HasPrefix(env, "LD_") || strings.HasPrefix(env, "DYLD_") {
			p.fail(spec.Line, "disallowed env variable %q under hosts.%s", Plain(env), name)
		}
	}
	for _, pair := range []struct {
		field string
		list  []string
	}{{"skill_paths", spec.SkillPaths}, {"protected_paths", spec.ProtectedPaths}} {
		for _, item := range pair.list {
			trimmed := strings.TrimSuffix(item, "/")
			if strings.ContainsAny(item, "\\:\x00\r\n") || !cleanRepoPath(trimmed) {
				p.fail(spec.Line, "`%s` entry %q under hosts.%s must be a clean repository-relative path", pair.field, Plain(item), name)
			}
		}
	}
}

func (p *yamlParser) validateWrappedHost(name string, spec HostSpec) {
	hasGenericFields := len(spec.ReadOnlyCommand) > 0 || spec.Prompt != "" || spec.PromptFlag != "" ||
		spec.ModelFlag != "" || spec.EffortFlag != "" || spec.Schema != "" || spec.SchemaFlag != "" ||
		spec.Output != "" || spec.OutputFlag != "" || spec.ResultPath != "" || spec.SessionPath != "" ||
		spec.UsagePaths != (HostUsagePaths{})
	if hasGenericFields {
		p.fail(spec.Line, "hosts.%s with built-in protocol `%s` accepts only command, extra_args, env, skill_paths, and protected_paths", name, spec.Protocol)
	}
}

func (p *yamlParser) validateGenericHost(name string, spec HostSpec) {
	if len(spec.Command) == 0 {
		p.fail(spec.Line, "hosts.%s requires `command`", name)
	}
	switch cmp.Or(spec.Prompt, "stdin") {
	case "stdin", "arg", "file":
	case "flag":
		if spec.PromptFlag == "" {
			p.fail(spec.Line, "hosts.%s with `prompt: flag` requires `prompt_flag`", name)
		}
	default:
		p.fail(spec.Line, "`prompt` under hosts.%s must be stdin, arg, flag, or file", name)
	}
	switch cmp.Or(spec.Schema, "prompt") {
	case "prompt", "none":
	case "flag", "file":
		if spec.SchemaFlag == "" {
			p.fail(spec.Line, "hosts.%s with `schema: %s` requires `schema_flag`", name, spec.Schema)
		}
	default:
		p.fail(spec.Line, "`schema` under hosts.%s must be prompt, flag, file, or none", name)
	}
	switch cmp.Or(spec.Output, "json") {
	case "json", "jsonl":
	case "json-file":
		if spec.OutputFlag == "" {
			p.fail(spec.Line, "hosts.%s with `output: json-file` requires `output_flag`", name)
		}
	default:
		p.fail(spec.Line, "`output` under hosts.%s must be json, jsonl, or json-file", name)
	}
	for _, pathPair := range [][2]string{{"result_path", spec.ResultPath}, {"session_path", spec.SessionPath}} {
		if pathPair[1] != "" && !dottedPathPattern.MatchString(pathPair[1]) {
			p.fail(spec.Line, "`%s` under hosts.%s must be a dotted JSON field path", pathPair[0], name)
		}
	}
}
