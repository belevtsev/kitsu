package roles

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/belevtsev/kitsu/v3/internal/decl"
	"go.yaml.in/yaml/v4"
)

// ParseAuto reads either a unified YAML configuration or a TOML roles file.
func ParseAuto(name string, data []byte) (*Config, error) {
	if decl.IsYAMLFile(name) {
		return ParseYAML(name, data)
	}
	return Parse(data)
}

// ParseYAML extracts role configuration, test paths, and optional custom
// instructions from a unified kitsu.yaml / kitsu.yml declaration.
func ParseYAML(name string, data []byte) (*Config, error) {
	name = cmp.Or(name, decl.YAMLFileName)
	file, err := decl.ParseYAML(name, data)
	if err != nil {
		return nil, err
	}
	cfg := &Config{
		Format:       decl.FormatYAML,
		SourceName:   name,
		Tests:        file.Paths.Tests,
		Models:       map[string]map[string]Model{},
		Skills:       map[string]map[string][]string{},
		Instructions: map[string]RoleInstructions{},
		Hosts:        file.Hosts,
	}
	if file.Defaults.Host == "" && len(file.Roles) == 0 {
		return cfg, nil
	}
	cfg.Version = WorkflowConfigVersion
	cfg.assignments = map[string]string{}
	var problems []Problem
	if file.Defaults.Host != "" && !cfg.KnownHost(file.Defaults.Host) {
		problems = append(problems, Problem{Text: fmt.Sprintf("`defaults.host` must be one of %s", strings.Join(cfg.AllHosts(), ", "))})
	}
	for _, role := range sortedKeys(file.Roles) {
		if !Known(role) {
			problems = append(problems, Problem{Line: file.Roles[role].Line, Text: fmt.Sprintf("unknown specialist `%s`; the roles are %s", role, strings.Join(IDs(), ", "))})
		}
	}
	for _, id := range IDs() {
		if prob := applyYAMLRole(cfg, file, id); prob != nil {
			problems = append(problems, *prob)
		}
	}
	if len(problems) > 0 {
		return nil, &Error{SourceName: name, Problems: problems}
	}
	return cfg, nil
}

func applyYAMLRole(cfg *Config, file *decl.File, id string) *Problem {
	entry, hasEntry := file.Roles[id]
	if id == "git" && !hasEntry {
		return nil
	}
	host := cmp.Or(entry.Host, file.Defaults.Host)
	if host == "" {
		return &Problem{Line: entry.Line, Text: fmt.Sprintf("roles.%s requires `host` (or set `defaults.host`)", id)}
	}
	if !cfg.KnownHost(host) {
		return &Problem{Line: entry.Line, Text: fmt.Sprintf("`host` under roles.%s must be one of %s", id, strings.Join(cfg.AllHosts(), ", "))}
	}
	cfg.assignments[id] = host
	if cfg.Models[host] == nil {
		cfg.Models[host] = map[string]Model{}
		cfg.Skills[host] = map[string][]string{}
	}
	m := Model{Model: entry.Model, Effort: cmp.Or(entry.Effort, file.Defaults.Effort)}
	if m.Model == "" && entry.Host == "" && file.Defaults.Model != "" {
		m.Model = file.Defaults.Model
	}
	cfg.Models[host][id] = m
	if entry.Skills != nil {
		cfg.Skills[host][id] = slices.Clone(entry.Skills)
	}
	if entry.Instructions != "" || entry.InstructionsFile != "" {
		cfg.Instructions[id] = RoleInstructions{Text: entry.Instructions, File: entry.InstructionsFile}
	}
	return nil
}

// YAMLWorkflowTemplate creates a starter unified kitsu.yaml assigning roles via
// defaults.host and optionally sharing ignored workspace dependencies.
func YAMLWorkflowTemplate(host string, shared []string) []byte {
	var b strings.Builder
	b.WriteString("# Unified Kitsu configuration: checks, workspace, and role assignments.\n")
	b.WriteString("version: 1\n")
	if len(shared) > 0 {
		b.WriteString("\nworkspace:\n  share:\n")
		for _, dir := range shared {
			fmt.Fprintf(&b, "    - %s\n", dir)
		}
	}
	if host != "" {
		fmt.Fprintf(&b, "\ndefaults:\n  host: %s\n", host)
	}
	return []byte(b.String())
}

// EditSelectionAuto edits either a YAML declaration or a TOML roles file.
func EditSelectionAuto(name string, data []byte, host, role string, model Model, refs []string, reset, personal bool) ([]byte, error) {
	if !personal && decl.IsYAMLFile(name) {
		return EditYAMLSelection(name, data, host, role, model, refs, reset)
	}
	return EditSelection(data, host, role, model, refs, reset, personal)
}

// ResetConfiguredEffortAuto removes an explicit effort override in YAML or TOML.
func ResetConfiguredEffortAuto(name string, data []byte, host, role string) ([]byte, error) {
	if decl.IsYAMLFile(name) {
		return ResetYAMLConfiguredEffort(name, data, host, role)
	}
	return ResetConfiguredEffort(data, host, role)
}

// EditYAMLSelection updates one role entry inside kitsu.yaml / kitsu.yml while
// preserving checks, workspace, defaults, and surrounding comments.
func EditYAMLSelection(name string, data []byte, host, role string, model Model, refs []string, reset bool) ([]byte, error) {
	if !Known(role) {
		return nil, fmt.Errorf("configure coordinator skills in the personal roles file")
	}
	cfg, err := ParseYAML(name, data)
	if err != nil {
		return nil, err
	}
	if reset || host == "" {
		if cfg.Version == WorkflowConfigVersion {
			host, err = cfg.SpecialistHost(host, role)
			if err != nil {
				return nil, err
			}
		}
	}
	if !cfg.KnownHost(host) {
		return nil, fmt.Errorf("%s host must be one of %s", role, strings.Join(cfg.AllHosts(), ", "))
	}
	doc, root, err := unmarshalYAMLRoot(data)
	if err != nil {
		return nil, err
	}
	if cfg.Version != WorkflowConfigVersion {
		defaultsNode := ensureYAMLMap(root, "defaults")
		if yamlGet(defaultsNode, "host") == nil {
			yamlSet(defaultsNode, "host", yamlStr(host))
		}
	}
	rolesNode := ensureYAMLMap(root, "roles")
	roleNode := ensureYAMLMap(rolesNode, role)
	hostChanged := cfg.ConfiguredHost(role) != "" && cfg.ConfiguredHost(role) != host
	if hostChanged || cfg.ConfiguredHost(role) == "" || yamlGet(roleNode, "host") != nil {
		yamlSet(roleNode, "host", yamlStr(host))
	}
	applyYAMLRoleEdits(roleNode, model, refs, reset, hostChanged)
	return dumpValidatedYAML(name, doc)
}

// ResetYAMLConfiguredEffort clears effort/reasoning on a role inside kitsu.yaml.
func ResetYAMLConfiguredEffort(name string, data []byte, host, role string) ([]byte, error) {
	cfg, err := ParseYAML(name, data)
	if err != nil {
		return nil, err
	}
	if cfg.Version != WorkflowConfigVersion {
		return nil, fmt.Errorf("native effort inheritance requires configured roles in %s", name)
	}
	if _, err := cfg.SpecialistHost(host, role); err != nil {
		return nil, err
	}
	doc, root, err := unmarshalYAMLRoot(data)
	if err != nil {
		return nil, err
	}
	if rolesNode := yamlGet(root, "roles"); rolesNode != nil && rolesNode.Kind == yaml.MappingNode {
		if roleNode := yamlGet(rolesNode, role); roleNode != nil && roleNode.Kind == yaml.MappingNode {
			yamlDelete(roleNode, "effort")
			yamlDelete(roleNode, "reasoning")
		}
	}
	return dumpValidatedYAML(name, doc)
}

func applyYAMLRoleEdits(roleNode *yaml.Node, model Model, refs []string, reset, hostChanged bool) {
	if reset || hostChanged && model.Model == "" {
		yamlDelete(roleNode, "model")
	} else if model.Model != "" {
		yamlSet(roleNode, "model", yamlStr(model.Model))
	}
	if reset || hostChanged && model.Effort == "" {
		yamlDelete(roleNode, "effort")
		yamlDelete(roleNode, "reasoning")
	} else if model.Effort != "" {
		yamlDelete(roleNode, "reasoning")
		yamlSet(roleNode, "effort", yamlStr(model.Effort))
	}
	if reset || hostChanged && refs == nil {
		yamlDelete(roleNode, "skills")
	} else if refs != nil {
		seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle}
		for _, ref := range refs {
			seq.Content = append(seq.Content, yamlStr(ref))
		}
		yamlSet(roleNode, "skills", seq)
	}
}

func unmarshalYAMLRoot(data []byte) (*yaml.Node, *yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("YAML declaration must be a mapping")
	}
	return &doc, doc.Content[0], nil
}

func dumpValidatedYAML(name string, doc *yaml.Node) ([]byte, error) {
	out, err := yaml.Dump(doc, yaml.WithIndent(2))
	if err != nil {
		return nil, err
	}
	if _, err := ParseYAML(name, out); err != nil {
		return nil, err
	}
	return out, nil
}

func ensureYAMLMap(m *yaml.Node, key string) *yaml.Node {
	if existing := yamlGet(m, key); existing != nil && existing.Kind == yaml.MappingNode {
		return existing
	}
	child := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	yamlSet(m, key, child)
	return child
}

func yamlGet(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func yamlSet(m *yaml.Node, key string, val *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = val
			return
		}
	}
	m.Content = append(m.Content, yamlStr(key), val)
}

func yamlDelete(m *yaml.Node, key string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}

func yamlStr(s string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
}
