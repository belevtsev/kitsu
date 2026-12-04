package decl

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v4"
)

const maxInlineInstructions = 8000

// ParseYAML reads a unified kitsu.yaml / kitsu.yml declaration. Every error it
// returns is an *Error.
func ParseYAML(name string, data []byte) (*File, error) {
	name = cmp.Or(name, YAMLFileName)
	if !utf8.Valid(data) {
		return nil, &Error{SourceName: name, Problems: []Problem{{Text: "declaration must be valid UTF-8"}}}
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, &Error{SourceName: name, Problems: []Problem{{Text: "not valid YAML: " + Plain(err.Error())}}}
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, &Error{SourceName: name, Problems: []Problem{{Line: 1, Text: "YAML declaration must be a mapping with `version: 1`"}}}
	}
	p := yamlParser{file: &File{Format: FormatYAML, SourceName: name}}
	p.parseRoot(doc.Content[0])
	if len(p.problems) > 0 {
		return nil, &Error{SourceName: name, Problems: p.problems}
	}
	return p.file, nil
}

type yamlParser struct {
	file     *File
	problems []Problem
}

func (p *yamlParser) fail(line int, format string, args ...any) {
	p.problems = append(p.problems, Problem{Line: line, Text: fmt.Sprintf(format, args...)})
}

func (p *yamlParser) parseRoot(root *yaml.Node) {
	seen := map[string]bool{}
	hasVersion := false
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			p.fail(k.Line, "top-level keys must be plain strings")
			continue
		}
		if seen[k.Value] {
			p.fail(k.Line, "duplicate key `%s`", Plain(k.Value))
			continue
		}
		seen[k.Value] = true
		switch k.Value {
		case "version":
			hasVersion = true
			if v.Kind != yaml.ScalarNode || v.Tag != "!!int" || v.Value != "1" {
				p.fail(k.Line, "`version` must be 1")
			}
		case "require_review":
			b, ok := yamlBool(v)
			if !ok {
				p.fail(k.Line, "`require_review` must be true or false")
				continue
			}
			p.file.RequireReview = b
		case "workspace":
			p.parseWorkspace(v, k.Line)
		case "checks":
			p.parseChecks(v, k.Line)
		case "paths":
			p.parsePaths(v, k.Line)
		case "defaults":
			p.parseDefaults(v, k.Line)
		case "roles":
			p.parseRoles(v, k.Line)
		case "hosts":
			p.parseHosts(v, k.Line)
		default:
			p.fail(k.Line, "unknown key `%s`", Plain(k.Value))
		}
	}
	if !hasVersion {
		p.fail(1, "`version` must be 1")
	}
}

func (p *yamlParser) parseWorkspace(node *yaml.Node, line int) {
	if node.Kind != yaml.MappingNode {
		p.fail(line, "`workspace` must be a mapping")
		return
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if seen[k.Value] {
			p.fail(k.Line, "duplicate key `%s` under workspace", Plain(k.Value))
			continue
		}
		seen[k.Value] = true
		if k.Value != "share" {
			p.fail(k.Line, "unknown key `%s` under workspace", Plain(k.Value))
			continue
		}
		items, ok := yamlAnyList(v)
		if !ok {
			p.fail(k.Line, "`workspace.share` must be a list of relative directory paths")
			continue
		}
		ws, probs := validateWorkspaceShare(items, k.Line)
		p.file.Workspace = ws
		p.problems = append(p.problems, probs...)
	}
}

func (p *yamlParser) parsePaths(node *yaml.Node, line int) {
	if node.Kind != yaml.MappingNode {
		p.fail(line, "`paths` must be a mapping")
		return
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if seen[k.Value] {
			p.fail(k.Line, "duplicate key `%s` under paths", Plain(k.Value))
			continue
		}
		seen[k.Value] = true
		if k.Value != "tests" {
			p.fail(k.Line, "unknown key `%s` under paths; it holds `tests`", Plain(k.Value))
			continue
		}
		list, ok := yamlStringList(v)
		if !ok {
			p.fail(k.Line, "`paths.tests` must be a list of path patterns")
			continue
		}
		p.file.Paths.Tests = []string{}
		for _, pattern := range list {
			if err := ValidPattern(pattern); err != nil {
				p.fail(k.Line, "pattern %q: %v", pattern, err)
				continue
			}
			p.file.Paths.Tests = append(p.file.Paths.Tests, pattern)
		}
	}
}

func (p *yamlParser) parseChecks(node *yaml.Node, line int) {
	if node.Kind != yaml.SequenceNode {
		p.fail(line, "`checks` must be a list of check objects")
		return
	}
	seenIDs := map[string]int{}
	for _, item := range node.Content {
		if item.Kind != yaml.MappingNode {
			p.fail(item.Line, "each entry under `checks` must be a mapping")
			continue
		}
		check := p.parseOneCheck(item)
		if first, dup := seenIDs[check.ID]; dup && check.ID != "" {
			p.fail(check.Line, "the id `%s` is declared twice, at lines %d and %d", check.ID, first, check.Line)
		} else if check.ID != "" {
			seenIDs[check.ID] = check.Line
		}
		p.file.Checks = append(p.file.Checks, check)
	}
}

func (p *yamlParser) parseOneCheck(node *yaml.Node) Check {
	var rc rawCheck
	lines := map[string]int{"": node.Line}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if seen[k.Value] {
			p.fail(k.Line, "duplicate key `%s` in check", Plain(k.Value))
			continue
		}
		seen[k.Value] = true
		lines[k.Value] = k.Line
		val := yamlAnyValue(v)
		switch k.Value {
		case "id":
			rc.ID = val
		case "run":
			rc.Run = val
		case "paths":
			rc.Paths = val
		case "when":
			rc.When = val
		case "expect":
			rc.Expect = val
		case "verify":
			rc.Verify = val
		case "timeout":
			rc.Timeout = val
		default:
			p.fail(k.Line, "unknown key `%s`", Plain(k.Value))
		}
	}
	check := Check{Line: node.Line, Timeout: DefaultTimeout}
	fail := func(key, format string, args ...any) {
		ln := lines[key]
		if ln == 0 {
			ln = node.Line
		}
		p.fail(ln, format, args...)
	}
	validateRawCheck(rc, &check, fail)
	return check
}

func validateRawCheck(rc rawCheck, check *Check, fail func(string, string, ...any)) {
	switch id, ok := rc.ID.(string); {
	case rc.ID == nil:
		fail("", "a check needs an `id`")
	case !ok || !idPattern.MatchString(id):
		fail("id", "`id` must match [a-z0-9][a-z0-9_-]{0,39}")
	case deviceName.MatchString(id):
		fail("id", "`id` must not be `%s`, which Windows reads as the name of a device", id)
	default:
		check.ID = id
	}
	run, ok := stringList(rc.Run)
	switch {
	case rc.Run == nil:
		fail("", "a check needs `run`, an array of the program and its arguments")
	case !ok || len(run) == 0 || run[0] == "":
		fail("run", "`run` must be an array of strings that begins with a program, such as [\"go\", \"test\", \"./...\"]")
	default:
		check.Run = run
	}
	if rc.Paths != nil {
		paths, ok := stringList(rc.Paths)
		if !ok || len(paths) == 0 {
			fail("paths", "`paths` must be an array of one or more patterns")
		}
		for _, pat := range paths {
			if err := ValidPattern(pat); err != nil {
				fail("paths", "%v", err)
			}
		}
		check.Paths = paths
	}
	if rc.Timeout != nil {
		text, _ := rc.Timeout.(string)
		d, err := ParseTimeout(text)
		if err != nil {
			fail("timeout", "%v", err)
		}
		check.Timeout = d
	}
	rc.metadata(check, fail)
}

func (p *yamlParser) parseDefaults(node *yaml.Node, line int) {
	if node.Kind != yaml.MappingNode {
		p.fail(line, "`defaults` must be a mapping")
		return
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if seen[k.Value] {
			p.fail(k.Line, "duplicate key `%s` under defaults", Plain(k.Value))
			continue
		}
		seen[k.Value] = true
		text, ok := yamlString(v)
		switch k.Value {
		case "host":
			if !ok || strings.TrimSpace(text) == "" {
				p.fail(k.Line, "`defaults.host` must be a non-empty string")
				continue
			}
			p.file.Defaults.Host = text
		case "model":
			if !ok {
				p.fail(k.Line, "`defaults.model` must be a string")
				continue
			}
			p.file.Defaults.Model = strings.TrimSpace(text)
		case "effort", "reasoning":
			if !ok {
				p.fail(k.Line, "`defaults.%s` must be a string", k.Value)
				continue
			}
			p.file.Defaults.Effort = strings.TrimSpace(text)
		default:
			p.fail(k.Line, "unknown key `%s` under defaults", Plain(k.Value))
		}
	}
	if seen["effort"] && seen["reasoning"] {
		p.fail(line, "`defaults` cannot set both `effort` and `reasoning`")
	}
}

func (p *yamlParser) parseRoles(node *yaml.Node, line int) {
	if node.Kind != yaml.MappingNode {
		p.fail(line, "`roles` must be a mapping of role names to settings")
		return
	}
	p.file.Roles = map[string]RoleEntry{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			p.fail(k.Line, "role names under `roles` must be strings")
			continue
		}
		if _, dup := p.file.Roles[k.Value]; dup {
			p.fail(k.Line, "duplicate role `%s` under roles", Plain(k.Value))
			continue
		}
		if v.Kind != yaml.MappingNode {
			p.fail(k.Line, "`roles.%s` must be a mapping", Plain(k.Value))
			continue
		}
		p.file.Roles[k.Value] = p.parseRoleEntry(k.Value, v, k.Line)
	}
}

func (p *yamlParser) parseRoleEntry(role string, node *yaml.Node, line int) RoleEntry {
	entry := RoleEntry{Line: line}
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if seen[k.Value] {
			p.fail(k.Line, "duplicate key `%s` under roles.%s", Plain(k.Value), role)
			continue
		}
		seen[k.Value] = true
		p.applyRoleField(role, &entry, k, v)
	}
	if seen["effort"] && seen["reasoning"] {
		p.fail(line, "`roles.%s` cannot set both `effort` and `reasoning`", role)
	}
	return entry
}

func (p *yamlParser) applyRoleField(role string, entry *RoleEntry, k, v *yaml.Node) {
	switch k.Value {
	case "host", "model", "effort", "reasoning":
		text, ok := yamlString(v)
		if !ok || strings.TrimSpace(text) == "" {
			p.fail(k.Line, "`%s` under roles.%s must be non-empty text", k.Value, role)
			return
		}
		switch k.Value {
		case "host":
			entry.Host = text
		case "model":
			entry.Model = text
		default:
			entry.Effort = text
		}
	case "skills":
		list, ok := yamlStringList(v)
		if !ok {
			p.fail(k.Line, "`skills` under roles.%s must be a list of non-empty skill references", role)
			return
		}
		for _, ref := range list {
			if strings.TrimSpace(ref) == "" || strings.ContainsAny(ref, "\r\n\x00") {
				p.fail(k.Line, "`skills` under roles.%s must contain non-empty single-line references", role)
				return
			}
		}
		entry.Skills = list
	case "instructions":
		text, ok := yamlString(v)
		if !ok || strings.TrimSpace(text) == "" || strings.ContainsRune(text, 0) {
			p.fail(k.Line, "`instructions` under roles.%s must be non-empty UTF-8 text", role)
			return
		}
		if utf8.RuneCountInString(text) > maxInlineInstructions {
			p.fail(k.Line, "`instructions` under roles.%s exceeds %d characters", role, maxInlineInstructions)
			return
		}
		entry.Instructions = text
	case "instructions_file":
		text, ok := yamlString(v)
		trimmed := strings.TrimSuffix(text, "/")
		if !ok || strings.ContainsAny(text, "\\:\x00\r\n") || !cleanRepoPath(trimmed) {
			p.fail(k.Line, "`instructions_file` under roles.%s must be a clean repository-relative path", role)
			return
		}
		entry.InstructionsFile = trimmed
	default:
		p.fail(k.Line, "unknown key `%s` under roles.%s", Plain(k.Value), role)
	}
}

// AppendYAML appends one check to an existing YAML declaration, preserving other
// top-level keys and surrounding comments.
func AppendYAML(old []byte, id string, run, paths []string, timeout string, metadata ...Metadata) ([]byte, error) {
	if len(metadata) > 1 {
		return nil, &Error{SourceName: YAMLFileName, Problems: []Problem{{Text: "only one check metadata value may be appended"}}}
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(old, &doc); err != nil {
		return nil, &Error{SourceName: YAMLFileName, Problems: []Problem{{Text: "not valid YAML: " + Plain(err.Error())}}}
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, &Error{SourceName: YAMLFileName, Problems: []Problem{{Line: 1, Text: "YAML declaration must be a mapping"}}}
	}
	root := doc.Content[0]
	checksNode := yamlMapGet(root, "checks")
	if checksNode == nil {
		checksNode = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "checks"},
			checksNode,
		)
	} else if checksNode.Kind != yaml.SequenceNode {
		return nil, &Error{SourceName: YAMLFileName, Problems: []Problem{{Line: checksNode.Line, Text: "`checks` must be a list"}}}
	}
	item := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	yamlMapSet(item, "id", yamlScalarStr(id))
	yamlMapSet(item, "run", yamlFlowStrings(run))
	if len(paths) > 0 {
		yamlMapSet(item, "paths", yamlFlowStrings(paths))
	}
	if timeout != "" {
		yamlMapSet(item, "timeout", yamlScalarStr(timeout))
	}
	if len(metadata) == 1 {
		m := metadata[0]
		if m.When != nil {
			yamlMapSet(item, "when", yamlFlowStrings(m.When))
		}
		if m.Expect != "" {
			yamlMapSet(item, "expect", yamlScalarStr(m.Expect))
		}
		if m.Verify {
			yamlMapSet(item, "verify", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"})
		}
	}
	checksNode.Content = append(checksNode.Content, item)
	out, err := yaml.Dump(&doc, yaml.WithIndent(2))
	if err != nil {
		return nil, &Error{SourceName: YAMLFileName, Problems: []Problem{{Text: err.Error()}}}
	}
	if _, err := ParseYAML(YAMLFileName, out); err != nil {
		return nil, err
	}
	return out, nil
}

func yamlMapGet(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func yamlMapSet(m *yaml.Node, key string, val *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = val
			return
		}
	}
	m.Content = append(m.Content, yamlScalarStr(key), val)
}

func yamlScalarStr(s string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}
}

func yamlFlowStrings(items []string) *yaml.Node {
	n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle}
	for _, s := range items {
		n.Content = append(n.Content, yamlScalarStr(s))
	}
	return n
}

func yamlString(n *yaml.Node) (string, bool) {
	return n.Value, n.Kind == yaml.ScalarNode && n.Tag == "!!str"
}

func yamlBool(n *yaml.Node) (bool, bool) {
	if n.Kind != yaml.ScalarNode || n.Tag != "!!bool" {
		return false, false
	}
	b, err := strconv.ParseBool(n.Value)
	return b, err == nil
}

func yamlStringList(n *yaml.Node) ([]string, bool) {
	if n.Kind != yaml.SequenceNode {
		return nil, false
	}
	out := make([]string, len(n.Content))
	for i, item := range n.Content {
		s, ok := yamlString(item)
		if !ok {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

func yamlAnyList(n *yaml.Node) ([]any, bool) {
	if n.Kind != yaml.SequenceNode {
		return nil, false
	}
	out := make([]any, len(n.Content))
	for i, item := range n.Content {
		out[i] = yamlAnyValue(item)
	}
	return out, true
}

func yamlAnyValue(n *yaml.Node) any {
	switch n.Kind {
	case yaml.ScalarNode:
		switch n.Tag {
		case "!!str":
			return n.Value
		case "!!bool":
			b, _ := strconv.ParseBool(n.Value)
			return b
		case "!!int":
			v, _ := strconv.ParseInt(n.Value, 10, 64)
			return v
		case "!!null":
			return nil
		default:
			return n.Value
		}
	case yaml.SequenceNode:
		out := make([]any, len(n.Content))
		for i, item := range n.Content {
			out[i] = yamlAnyValue(item)
		}
		return out
	default:
		return n
	}
}
