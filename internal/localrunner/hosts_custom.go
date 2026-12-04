package localrunner

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/belevtsev/kitsu/v3/internal/decl"
	"github.com/belevtsev/kitsu/v3/internal/onboarding"
	"github.com/belevtsev/kitsu/v3/internal/roles"
	"github.com/belevtsev/kitsu/v3/internal/workflowrunner"
)

func resolveWorkerProgram(job workflowrunner.Job, spec *decl.HostSpec) (string, error) {
	if spec != nil {
		argv := spec.EffectiveCommand(job.ReadOnly)
		if len(argv) == 0 {
			return "", fmt.Errorf("custom host %q has no command", job.Host)
		}
		program, native := onboarding.ResolveExecutable(argv[0])
		if !native {
			return "", fmt.Errorf("the role %s needs custom host program %q on an absolute PATH entry or valid absolute path", job.Role, argv[0])
		}
		return program, nil
	}
	program, native := onboarding.HostExecutable(job.Host)
	if !slices.Contains(roles.Hosts, job.Host) || !native {
		return "", fmt.Errorf("the role %s needs the program %q on an absolute PATH entry", job.Role, job.Host)
	}
	return program, nil
}

func launchWithSpec(job workflowrunner.Job, spec *decl.HostSpec, checks []workflowrunner.Check, dir, tree string, said *answer) ([]string, io.Reader, func([]byte) error, func() error, error) {
	if spec == nil {
		return launch(job, checks, dir, tree, said)
	}
	if proto := spec.EffectiveProtocol(); proto != "generic" {
		return launchWrappedHost(job, *spec, proto, checks, dir, tree, said)
	}
	return launchGenericHost(job, *spec, dir, said)
}

func launchWrappedHost(job workflowrunner.Job, spec decl.HostSpec, proto string, checks []workflowrunner.Check, dir, tree string, said *answer) ([]string, io.Reader, func([]byte) error, func() error, error) {
	wrapped := job
	wrapped.Host = proto
	args, stdin, parse, finish, err := launch(wrapped, checks, dir, tree, said)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if len(spec.Command) > 1 {
		args = append(slices.Clone(spec.Command[1:]), args...)
	}
	if len(spec.ExtraArgs) > 0 {
		args = insertWrappedExtraArgs(proto, args, spec.ExtraArgs)
	}
	return args, stdin, parse, finish, nil
}

func insertWrappedExtraArgs(proto string, args, extra []string) []string {
	switch proto {
	case "claude":
		if i := slices.Index(args, "--"); i >= 0 {
			out := make([]string, 0, len(args)+len(extra))
			out = append(out, args[:i]...)
			out = append(out, extra...)
			return append(out, args[i:]...)
		}
	case "codex":
		if len(args) > 0 && args[len(args)-1] == "-" {
			out := make([]string, 0, len(args)+len(extra))
			out = append(out, args[:len(args)-1]...)
			out = append(out, extra...)
			return append(out, "-")
		}
	}
	return append(args, extra...)
}

func launchGenericHost(job workflowrunner.Job, spec decl.HostSpec, dir string, said *answer) ([]string, io.Reader, func([]byte) error, func() error, error) {
	argv := spec.EffectiveCommand(job.ReadOnly)
	if len(argv) == 0 {
		return nil, nil, nil, nil, fmt.Errorf("custom host %q has no command", job.Host)
	}
	args := append(slices.Clone(argv[1:]), spec.ExtraArgs...)
	args = append(args, option(spec.ModelFlag, job.Model)...)
	args = append(args, option(spec.EffortFlag, job.Effort)...)

	prompt := job.Prompt
	schemaMode := cmp.Or(spec.Schema, "prompt")
	var err error
	args, prompt, err = applyGenericSchema(args, prompt, schemaMode, spec.SchemaFlag, job.Schema, dir)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	outputMode := cmp.Or(spec.Output, "json")
	answerPath := filepath.Join(dir, "answer.json")
	if outputMode == "json-file" {
		_ = os.Remove(answerPath)
		args = append(args, spec.OutputFlag, answerPath)
	}
	var stdin io.Reader
	args, stdin, err = applyGenericPrompt(args, prompt, cmp.Or(spec.Prompt, "stdin"), spec.PromptFlag, dir)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	parse, finish := buildGenericOutputReader(outputMode, answerPath, spec, job.Attempt, said)
	return args, stdin, parse, finish, nil
}

func applyGenericSchema(args []string, prompt, mode, flagName string, schema json.RawMessage, dir string) ([]string, string, error) {
	var compact bytes.Buffer
	_ = json.Compact(&compact, schema)
	switch mode {
	case "prompt":
		prompt += "\n\nRequired JSON Schema:\n" + compact.String() + "\nReturn ONLY a single JSON object matching this schema."
	case "flag":
		args = append(args, flagName, compact.String())
	case "file":
		path := filepath.Join(dir, "schema.json")
		if err := os.WriteFile(path, schema, 0o600); err != nil {
			return nil, "", err
		}
		args = append(args, flagName, path)
	case "none":
	}
	return args, prompt, nil
}

func applyGenericPrompt(args []string, prompt, mode, flagName, dir string) ([]string, io.Reader, error) {
	switch mode {
	case "stdin":
		return args, strings.NewReader(prompt), nil
	case "arg":
		return append(args, prompt), nil, nil
	case "flag":
		return append(args, flagName, prompt), nil, nil
	case "file":
		path := filepath.Join(dir, "prompt.txt")
		if err := os.WriteFile(path, []byte(prompt), 0o600); err != nil {
			return nil, nil, err
		}
		if flagName != "" {
			args = append(args, flagName, path)
		} else {
			args = append(args, path)
		}
		return args, nil, nil
	default:
		return nil, nil, fmt.Errorf("unsupported prompt mode %q", mode)
	}
}

func buildGenericOutputReader(mode, answerPath string, spec decl.HostSpec, attemptID string, said *answer) (func([]byte) error, func() error) {
	switch mode {
	case "json-file":
		return func([]byte) error { return nil }, func() error {
			data, err := os.ReadFile(answerPath)
			if err != nil {
				return err
			}
			return populateGenericAnswer(data, spec, attemptID, said)
		}
	case "jsonl":
		var last, matched []byte
		return func(line []byte) error {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
					return nil
				}
				copyLine := slices.Clone(trimmed)
				last = copyLine
				if spec.ResultPath != "" {
					if _, ok := lookupJSONPath(copyLine, spec.ResultPath); ok {
						matched = copyLine
					}
				}
				return nil
			}, func() error {
				chosen := matched
				if len(chosen) == 0 {
					chosen = last
				}
				if len(chosen) == 0 {
					return errors.New("the custom host emitted no JSON object on stdout")
				}
				return populateGenericAnswer(chosen, spec, attemptID, said)
			}
	default:
		var buf bytes.Buffer
		return func(line []byte) error {
				if buf.Len()+len(line)+1 > eventLimit {
					return errors.New("custom host output exceeded 4 MiB")
				}
				buf.Write(line)
				buf.WriteByte('\n')
				return nil
			}, func() error {
				return populateGenericAnswer(buf.Bytes(), spec, attemptID, said)
			}
	}
}

func populateGenericAnswer(raw []byte, spec decl.HostSpec, attemptID string, said *answer) error {
	obj, ok := extractJSONObject(raw)
	if !ok {
		return errors.New("the custom host did not return a valid JSON object")
	}
	result := obj
	if spec.ResultPath != "" {
		extracted, found := lookupJSONPath(obj, spec.ResultPath)
		if !found {
			return fmt.Errorf("custom host output missing result_path %q", spec.ResultPath)
		}
		var nestedString string
		if json.Unmarshal(extracted, &nestedString) == nil {
			nestedObj, nestedOK := extractJSONObject([]byte(nestedString))
			if !nestedOK {
				return fmt.Errorf("result_path %q string is not a JSON object", spec.ResultPath)
			}
			result = nestedObj
		} else if object(extracted) {
			result = bytes.TrimSpace(extracted)
		} else {
			return fmt.Errorf("result_path %q is not a JSON object", spec.ResultPath)
		}
	}
	if !object(result) {
		return errors.New("the custom host result is not a JSON object")
	}
	session := "local-" + attemptID
	if spec.SessionPath != "" {
		if rawSession, found := lookupJSONPath(obj, spec.SessionPath); found {
			var s string
			if json.Unmarshal(rawSession, &s) == nil && sessionID.MatchString(s) {
				session = s
			}
		}
	}
	if usage := extractGenericUsage(obj, spec.UsagePaths); len(usage) > 0 {
		said.usage = usage
	}
	said.session, said.result, said.done = session, result, true
	return nil
}

func extractGenericUsage(obj []byte, paths decl.HostUsagePaths) map[string]int64 {
	usage := map[string]int64{}
	for key, dotted := range map[string]string{
		"input_tokens":            paths.Input,
		"cached_input_tokens":     paths.CachedInput,
		"output_tokens":           paths.Output,
		"reasoning_output_tokens": paths.Reasoning,
	} {
		if dotted == "" {
			continue
		}
		raw, ok := lookupJSONPath(obj, dotted)
		if !ok {
			continue
		}
		var n int64
		if json.Unmarshal(raw, &n) == nil && n >= 0 {
			usage[key] = n
		}
	}
	return usage
}

func extractJSONObject(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if object(trimmed) {
		return trimmed, true
	}
	text := string(trimmed)
	for _, fence := range []string{"```json", "```"} {
		if _, after, ok := strings.Cut(text, fence); ok {
			if body, _, closed := strings.Cut(after, "```"); closed {
				if cand := bytes.TrimSpace([]byte(body)); object(cand) {
					return cand, true
				}
			}
		}
	}
	start, end := bytes.IndexByte(trimmed, '{'), bytes.LastIndexByte(trimmed, '}')
	if start >= 0 && end > start {
		if cand := bytes.TrimSpace(trimmed[start : end+1]); object(cand) {
			return cand, true
		}
	}
	return nil, false
}

func lookupJSONPath(raw []byte, dotted string) (json.RawMessage, bool) {
	cur := raw
	for segment := range strings.SplitSeq(dotted, ".") {
		var obj map[string]json.RawMessage
		if json.Unmarshal(cur, &obj) != nil {
			return nil, false
		}
		next, ok := obj[segment]
		if !ok {
			return nil, false
		}
		cur = next
	}
	return bytes.TrimSpace(cur), true
}
