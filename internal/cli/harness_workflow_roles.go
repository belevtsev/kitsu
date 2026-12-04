package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/belevtsev/kitsu/v3/internal/harness"
	"github.com/belevtsev/kitsu/v3/internal/localrunner"
	"github.com/belevtsev/kitsu/v3/internal/roles"
	"github.com/belevtsev/kitsu/v3/internal/skills"
	"github.com/belevtsev/kitsu/v3/internal/store"
)

type workflowReturn struct {
	Status    string                     `json:"status"`
	Note      string                     `json:"note"`
	Plan      *harness.WorkflowPlan      `json:"plan,omitempty"`
	Assertion *harness.WorkflowAssertion `json:"assertion,omitempty"`
}

func workflowSchema(role string) json.RawMessage {
	if role == "reviewer" {
		return json.RawMessage(`{"type":"object","properties":{"decision":{"type":"string","enum":["approve","findings"]},"note":{"type":"string"},"findings":{"type":"array","items":{"type":"string"}}},"required":["decision","note","findings"],"additionalProperties":false}`)
	}
	properties := `"status":{"type":"string","enum":["complete","blocked","test_defect"]},"note":{"type":"string"}`
	required := `"status","note"`
	switch role {
	case "architect":
		properties += `,"plan":{"type":"object","properties":{
			"code_paths":{"type":"array","items":{"type":"string"}},
			"test_paths":{"type":"array","items":{"type":"string"}},
			"baseline":{"type":"string","enum":["pass","fail"]},
			"shared":{"type":"array","items":{"type":"object","properties":{"path":{"type":"string"},"first":{"type":"string"},"last":{"type":"string"}},"required":["path","first","last"],"additionalProperties":false}}
		},"required":["code_paths","test_paths","baseline","shared"],"additionalProperties":false}`
		required += `,"plan"`
	case "quality-engineer":
		properties += `,"assertion":{"type":"object","properties":{"argv":{"type":"array","items":{"type":"string"}},"expect":{"type":"string"},"test_id":{"type":"string"}},"required":["argv","expect","test_id"],"additionalProperties":false}`
		required += `,"assertion"`
	}
	return json.RawMessage(`{"type":"object","properties":{` + properties + `},"required":[` + required + `],"additionalProperties":false}`)
}

func validateWorkflowSkills(settings roles.SpecialistSettings) error {
	for _, ref := range settings.Skills {
		current, err := skills.ReadCustomMetadata(ref.Path, settings.Host)
		if err != nil || current.SHA256 != ref.SHA256 {
			return failf("saved skill %s changed or is unavailable; restore the selected skill before resuming", ref.ID)
		}
	}
	return nil
}

func loadWorkflowInstructions(root string, settings roles.SpecialistSettings) (string, error) {
	var parts []string
	if text := strings.TrimSpace(settings.Instructions); text != "" {
		parts = append(parts, text)
	}
	if settings.InstructionsFile != "" {
		data, err := roles.ReadBoundedRepoFile(root, settings.InstructionsFile, roles.MaxRoleText)
		if err != nil {
			return "", failf("saved instructions_file %s is unavailable: %v", settings.InstructionsFile, err)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != settings.InstructionsHash {
			return "", failf("saved instructions_file %s changed since intake; restore it before resuming", settings.InstructionsFile)
		}
		if text := strings.TrimSpace(string(data)); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func workflowAssignment(ctx context.Context, s *session, task *harness.Task, v harnessView) (string, error) {
	w, a := task.Workflow, task.Workflow.Active
	instructions := workflowRoleInstructions(a.Role)
	input := map[string]any{
		"task": task.ID, "attempt": a.ID, "candidate": a.Candidate, "request": task.Request,
		"scope": task.Scope, "plan": w.Plan, "intake_assertion": w.Intake, "assertion": w.Test,
		"reviewed_checks": s.workflowRunner.Offer().Policy.Checks, "test_paths": w.TestPolicy,
		"code_paths": s.workflowRunner.Offer().Policy.CodePaths,
	}
	if plan := task.Latest("plan"); plan != nil {
		input["design"] = plan.Note
	}
	if review := task.Latest("review"); review != nil && len(review.Findings) > 0 {
		input["findings"] = review.Findings
	}
	if failed := task.Proof; failed != nil && (failed.FailedAssertion() != nil || failed.FailedCheck != "") {
		input["failed_assertion"] = failed
		if logs := workflowFailureLogs(s, failed); len(logs) > 0 {
			input["failed_logs"] = logs
		}
	}
	if len(w.Baselines) > 0 {
		input["last_baseline"] = w.Baselines[len(w.Baselines)-1]
	}
	if a.Role == "reviewer" {
		input["verification"] = w.Verification
		if _, err := reservedReviewComparison(ctx, s, task.Scope, nil, v.Candidate, input); err != nil {
			return "", err
		}
		if diff := workflowReviewDiffText(ctx, s, input); diff != "" {
			input["review_diff_text"] = diff
		}
	}
	skillNote, err := attachWorkflowSkills(w, a.Role, input)
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	customInstructions, err := loadWorkflowInstructions(s.repo.Root, w.Roles[a.Role])
	if err != nil {
		return "", err
	}
	suffix := "\nUse only your assigned role."
	if skillNote != "" {
		suffix += " " + skillNote
	}
	instructions = directAssignment(task, instructions)
	if customInstructions != "" {
		instructions += "\n\nRepository instructions for " + a.Role + ":\n" + customInstructions
	}
	instructions += suffix + "\n"
	return fmt.Sprintf("%s\nContext: %s\nReturn only the structured role result.", instructions, payload), nil
}

func workflowRoleInstructions(role string) string {
	switch role {
	case "architect":
		return "Inspect the current repository and design the requested change. Write no files or index entries. Return the design and acceptance criteria in note. Choose explicit repository-relative code_paths and test_paths from actual project conventions. Use fail baseline for a demonstrated defect or missing behavior, pass for a refactor or test-only work. For a path shared by tests and production, record its exact, unique first and last test boundary lines. Report blocked if a scope decision is required."
	case "quality-engineer":
		return "Write or select tests for the saved acceptance criteria. Change only allowed test paths and regions. Leave HEAD and the index untouched. Return a direct executable and arguments in assertion.argv, an observable assertion.expect, and the reviewed test ID in assertion.test_id for a failing baseline (otherwise empty). Kitsu runs and records the checks."
	case "reviewer":
		return "Review the candidate read-only. Check the requested behavior and affected callers. Return approve or findings. Prefix each finding with test:, code:, or design: and include the relevant location."
	case "developer":
		return "Implement or repair within the saved code paths. Preserve all tests, pre-existing unrelated work, HEAD, and the index. If a test needs correction, return test_defect with evidence before making changes. Kitsu runs verification and performs any authorized commit."
	}
	return ""
}

func attachWorkflowSkills(w *harness.Workflow, role string, input map[string]any) (string, error) {
	if w.Profile != localrunner.Profile {
		return "The runner supplies the approved profile and selected skills.", nil
	}
	selected, err := workflowLocalSkills(w.Roles[role])
	if err != nil {
		return "", err
	}
	if len(selected) == 0 {
		return "", nil
	}
	input["selected_skills"] = selected
	return "Apply the verified skills in selected_skills.", nil
}

const (
	workflowFailureLogLimit = 8 << 10
	workflowReviewDiffLimit = 32 << 10
	workflowLocalSkillLimit = 32 << 10
)

type workflowLocalSkill struct {
	ID      string `json:"id"`
	SHA256  string `json:"sha256"`
	Content string `json:"content"`
}

func workflowFailureLogs(s *session, failed *harness.Proof) map[string]string {
	logs := map[string]string{}
	add := func(label, runID string) {
		if runID == "" || strings.ContainsAny(runID, `/\`) || runID == "." || runID == ".." {
			return
		}
		if text := readTailLog(s.store.LogPath(runID), workflowFailureLogLimit); text != "" {
			logs[label] = text
		}
	}
	if failed.Outcome != store.Passed {
		add(cmp.Or(failed.CheckID, "assertion"), failed.Run)
	}
	if failed.GateFailure != nil {
		add(cmp.Or(failed.GateFailure.CheckID, failed.FailedCheck, "repository_check"), failed.GateFailure.ID)
	}
	return logs
}

func readTailLog(path string, limit int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return ""
	}
	truncated := info.Size() > int64(limit)
	if truncated {
		if _, err := f.Seek(info.Size()-int64(limit), io.SeekStart); err != nil {
			return ""
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)))
	text := strings.TrimSpace(strings.ToValidUTF8(string(data), "\uFFFD"))
	if err != nil || text == "" {
		return ""
	}
	if truncated {
		return "... (truncated)\n" + text
	}
	return text
}

func workflowReviewDiffText(ctx context.Context, s *session, input map[string]any) string {
	args, ok := input["review_diff"].([]string)
	if !ok || len(args) != 8 {
		return ""
	}
	diff, truncated, err := s.repo.ReviewDiff(ctx, args[5], args[6], workflowReviewDiffLimit)
	if err != nil || diff == "" {
		return ""
	}
	diff = strings.ToValidUTF8(diff, "\uFFFD")
	if truncated {
		diff += "\n... (diff truncated; run review_diff for the full diff)\n"
	}
	return diff
}

func workflowLocalSkills(settings roles.SpecialistSettings) ([]workflowLocalSkill, error) {
	if len(settings.Skills) == 0 {
		return nil, nil
	}
	loaded, total := make([]workflowLocalSkill, 0, len(settings.Skills)), 0
	for _, ref := range settings.Skills {
		data, err := readBoundedFile(ref.Path, workflowLocalSkillLimit-total)
		if err != nil {
			return nil, failf("saved skill %s changed, is unavailable, or exceeds the 32 KiB local runner prompt limit", ref.ID)
		}
		if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != ref.SHA256 {
			return nil, failf("saved skill %s changed or is unavailable; restore the selected skill before resuming", ref.ID)
		}
		total += len(data)
		loaded = append(loaded, workflowLocalSkill{ID: ref.ID, SHA256: ref.SHA256, Content: strings.ToValidUTF8(string(data), "\uFFFD")})
	}
	return loaded, nil
}

func readBoundedFile(path string, limit int) ([]byte, error) {
	if limit <= 0 {
		return nil, errors.New("limit exceeded")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > int64(limit) {
		return nil, errors.New("not a bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, errors.New("file exceeds limit")
	}
	return data, nil
}

func workflowUsedSession(task *harness.Task, id string) bool {
	return task.UsedSession(id) || slices.ContainsFunc(task.Workflow.Attempts, func(attempt harness.WorkflowAttempt) bool {
		return attempt.Session == id
	})
}

func routeWorkflowFindings(task *harness.Task, findings []string) error {
	if len(findings) == 0 || task.Scope.Until == "review" {
		return nil
	}
	if (task.Scope.Entry == "verify" || task.Scope.Entry == "review") && !task.Scope.Repair {
		return failf("review found defects. Authorize repair with kitsu task extend %s --repair before retrying.", task.ID)
	}
	var actions []string
	for _, finding := range findings {
		kind, _, _ := strings.Cut(finding, ":")
		switch kind {
		case "test":
			actions = append(actions, "tests")
		case "code":
			if task.Scope.Entry == "tests" {
				return failf("review found a production defect outside the test-only scope")
			}
			actions = append(actions, "repair")
		case "design":
			actions = append(actions, "plan", "tests")
			if task.Scope.Entry != "tests" {
				actions = append(actions, "repair")
			}
		default:
			return failf("review finding needs an explicit test, code, or design classification")
		}
	}
	task.Workflow.Pending = workflowCorrections(task.Workflow.Pending, directCorrections(task, actions)...)
	return nil
}

func workflowCorrections(prior []string, add ...string) []string {
	var result []string
	for _, action := range []string{"plan", "tests", "repair"} {
		if slices.Contains(prior, action) || slices.Contains(add, action) {
			result = append(result, action)
		}
	}
	return result
}

func workflowEvent(a *harness.WorkflowAttempt, c harness.Snapshot, note string) harness.Event {
	return harness.Event{Action: a.Action, Actor: a.Session, Ticket: a.Ticket, Note: note, Candidate: c, At: time.Now().UTC()}
}

func completeWorkflowFailure(l *stageLedger, task *harness.Task, problem string) error {
	task.Workflow.Problem = problem
	finishWorkflowAttempt(task, "failed")
	return errors.Join(l.write(harnessFile(task.ID), task), failf("%s", problem))
}

func decodeWorkflowJSON(data []byte, into any) error {
	if len(data) > 64<<10 {
		return errors.New("workflow result exceeds its size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("workflow result must be one JSON object")
	}
	return nil
}
