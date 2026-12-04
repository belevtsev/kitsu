package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/belevtsev/kitsu/v3/internal/decl"
	"github.com/belevtsev/kitsu/v3/internal/fslock"
	"github.com/belevtsev/kitsu/v3/internal/store"
	"github.com/belevtsev/kitsu/v3/internal/tickets"
)

const (
	queueFileName = "kitsu-queue.json"
	queueLockName = "kitsu-queue.lock"
)

type queueItem struct {
	ID        string    `json:"id"`
	Request   string    `json:"request"`
	From      string    `json:"from,omitempty"`
	Branch    string    `json:"branch"`
	PR        bool      `json:"pr,omitempty"`
	Draft     bool      `json:"draft,omitempty"`
	MaxTokens int64     `json:"max_tokens,omitempty"`
	Status    string    `json:"status"` // pending, running, done, paused, failed
	Tokens    int64     `json:"tokens,omitempty"`
	PRURL     string    `json:"pr_url,omitempty"`
	Message   string    `json:"message,omitempty"`
	Created   time.Time `json:"created_at"`
	Updated   time.Time `json:"updated_at"`
}

func queueCommands() []uxCommand {
	return []uxCommand{
		{
			path: "queue add", args: "[<request>]",
			summary:  "Add a local unattended task to the repository execution queue",
			operands: [][2]string{{"request", "one complete developer request (omit when using --from)"}},
			flags: []uxFlag{
				uxOption("from", "source", "load the task request from a Markdown file or public ticket URL"),
				uxOption("id", "task", "save the queued task under this ID"),
				uxOption("branch", "name", "isolated Git branch name (defaults to kitsu/<id>)"),
				uxOption("pr", "", "push the verified branch and open a pull request on completion"),
				uxOption("draft", "", "open the pull request as a draft (implies --pr)"),
				uxOption("max-tokens", "count", "per-task cumulative token cap"),
				uxOption("json", "", "print machine-readable JSON"),
			},
			examples: []string{
				`kitsu queue add "Add CSV export" --branch feat/csv --pr`,
				`kitsu queue add --from ./specs/retry.md --draft`,
			},
			run: runQueueAdd,
		},
		{
			path: "queue list", summary: "List queued, running, and completed batch tasks",
			flags:    []uxFlag{uxOption("json", "", "print machine-readable JSON")},
			examples: []string{"kitsu queue list", "kitsu queue list --json"},
			run:      runQueueList,
		},
		{
			path: "queue run", summary: "Execute pending queued tasks in isolated worktrees and print a summary",
			flags: []uxFlag{
				uxOption("concurrency", "count", "maximum concurrent worktree tasks (1-8; default 1)"),
				uxOption("max-tokens", "count", "stop starting new queued tasks once batch tokens reach this cap"),
				uxOption("json", "", "print machine-readable JSON summary"),
			},
			examples: []string{"kitsu queue run --concurrency 2 --max-tokens 500000"},
			run:      runQueueRun,
		},
		{
			path: "queue clear", summary: "Remove finished tasks (or all non-running tasks with --all) from the queue",
			flags: []uxFlag{
				uxOption("all", "", "remove pending, paused, and failed items as well"),
				uxOption("json", "", "print machine-readable JSON"),
			},
			examples: []string{"kitsu queue clear", "kitsu queue clear --all"},
			run:      runQueueClear,
		},
	}
}

func resolveWorkflowRequestFromSource(ctx context.Context, from string) (string, error) {
	source, err := tickets.Location(from, false)
	if err != nil {
		return "", usagef("%v", err)
	}
	source, text, err := tickets.Read(ctx, from, source, nil)
	if err != nil {
		return "", failf("read --from %s: %v", from, err)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", failf("--from %s contained no readable request text", from)
	}
	if source.Title != "" && !strings.Contains(text, source.Title) {
		return source.Title + "\n\n" + text, nil
	}
	return text, nil
}

func withQueueLock(ctx context.Context, commonDir string, fn func([]queueItem) ([]queueItem, error)) error {
	lock, err := fslock.Acquire(ctx, filepath.Join(commonDir, queueLockName), fslock.Options{Wait: 10 * time.Second})
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	items, err := readQueueFile(commonDir)
	if err != nil {
		return err
	}
	updated, err := fn(items)
	if err != nil {
		return err
	}
	if updated == nil {
		return nil
	}
	data, err := json.MarshalIndent(updated, "", "  ")
	if err != nil {
		return err
	}
	return store.WriteFile(filepath.Join(commonDir, queueFileName), append(data, '\n'), 0o600)
}

func readQueueFile(commonDir string) ([]queueItem, error) {
	data, err := os.ReadFile(filepath.Join(commonDir, queueFileName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []queueItem
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func runQueueAdd(ctx context.Context, cfg Config, args []string) error {
	f := newFlags("queue add")
	from := f.String("from", "", "")
	id := f.String("id", "", "")
	branch := f.String("branch", "", "")
	pr := f.Bool("pr", false, "")
	draft := f.Bool("draft", false, "")
	maxTokens := f.Int64("max-tokens", 0, "")
	asJSON := f.Bool("json", false, "")
	p, err := parseArgs(f, args)
	if err != nil {
		return err
	}
	if p.dash || *maxTokens < 0 || (*from != "" && len(p.pos) > 0) || (*from == "" && (len(p.pos) != 1 || strings.TrimSpace(p.pos[0]) == "")) {
		return usagef("queue add requires one request or --from <source>")
	}
	s, err := open(ctx, cfg, true)
	if err != nil {
		return err
	}
	reqText := ""
	if *from != "" {
		reqText, err = resolveWorkflowRequestFromSource(ctx, *from)
		if err != nil {
			return err
		}
	} else {
		reqText = p.pos[0]
	}
	taskID := cmp.Or(*id, "task-"+strings.ToLower(rand.Text()[:10]))
	if !validHarnessID(taskID) {
		return usagef("invalid task ID")
	}
	br := cmp.Or(*branch, "kitsu/"+taskID)
	if err := s.repo.ValidateBranchName(ctx, br); err != nil {
		return usagef("%v", err)
	}
	now := time.Now().UTC()
	item := queueItem{
		ID: taskID, Request: reqText, From: *from, Branch: br,
		PR: *pr || *draft, Draft: *draft, MaxTokens: *maxTokens,
		Status: "pending", Created: now, Updated: now,
	}
	err = withQueueLock(ctx, s.repo.CommonDir, func(items []queueItem) ([]queueItem, error) {
		for _, existing := range items {
			if existing.ID == item.ID {
				return nil, failf("queued task %s already exists", item.ID)
			}
		}
		return append(items, item), nil
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(cfg, item)
	}
	fmt.Fprintf(cfg.Out, "Queued %s on branch %s: %s\n", item.ID, item.Branch, boundedSummary(strings.Join(strings.Fields(item.Request), " "), 72))
	return nil
}

func runQueueList(ctx context.Context, cfg Config, args []string) error {
	f := newFlags("queue list")
	asJSON := f.Bool("json", false, "")
	p, err := parseArgs(f, args)
	if err != nil {
		return err
	}
	if len(p.pos) != 0 || p.dash {
		return usagef("queue list accepts no arguments")
	}
	s, err := open(ctx, cfg, true)
	if err != nil {
		return err
	}
	items, err := readQueueFile(s.repo.CommonDir)
	if err != nil {
		return failf("read queue: %v", err)
	}
	if *asJSON {
		return printJSON(cfg, map[string]any{"items": items})
	}
	if len(items) == 0 {
		fmt.Fprintln(cfg.Out, "Queue is empty.")
		return nil
	}
	for _, it := range items {
		summary := boundedSummary(strings.Join(strings.Fields(it.Request), " "), 64)
		fmt.Fprintf(cfg.Out, "%s  %-8s  branch:%s  %s\n", it.ID, it.Status, decl.Plain(it.Branch), decl.Plain(summary))
		if it.PRURL != "" {
			fmt.Fprintf(cfg.Out, "  PR: %s\n", it.PRURL)
		}
		if it.Message != "" {
			fmt.Fprintf(cfg.Out, "  %s\n", decl.Plain(it.Message))
		}
	}
	return nil
}

func runQueueClear(ctx context.Context, cfg Config, args []string) error {
	f := newFlags("queue clear")
	all := f.Bool("all", false, "")
	asJSON := f.Bool("json", false, "")
	p, err := parseArgs(f, args)
	if err != nil {
		return err
	}
	if len(p.pos) != 0 || p.dash {
		return usagef("queue clear accepts no arguments")
	}
	s, err := open(ctx, cfg, true)
	if err != nil {
		return err
	}
	removed := 0
	err = withQueueLock(ctx, s.repo.CommonDir, func(items []queueItem) ([]queueItem, error) {
		kept := make([]queueItem, 0, len(items))
		for _, it := range items {
			if it.Status == "running" || (!*all && it.Status != "done") {
				kept = append(kept, it)
				continue
			}
			removed++
		}
		return kept, nil
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(cfg, map[string]any{"removed": removed})
	}
	fmt.Fprintf(cfg.Out, "Removed %d queued item(s).\n", removed)
	return nil
}

func runQueueRun(ctx context.Context, cfg Config, args []string) error {
	f := newFlags("queue run")
	concurrency := f.Int("concurrency", 1, "")
	batchMaxTokens := f.Int64("max-tokens", 0, "")
	asJSON := f.Bool("json", false, "")
	p, err := parseArgs(f, args)
	if err != nil {
		return err
	}
	if len(p.pos) != 0 || p.dash || *concurrency < 1 || *concurrency > 8 || *batchMaxTokens < 0 {
		return usagef("queue run accepts --concurrency 1..8 and non-negative --max-tokens")
	}
	s, err := open(ctx, cfg, true)
	if err != nil {
		return err
	}
	items, err := readQueueFile(s.repo.CommonDir)
	if err != nil {
		return failf("read queue: %v", err)
	}
	var pending []queueItem
	for _, it := range items {
		if it.Status == "pending" {
			pending = append(pending, it)
		}
	}
	if len(pending) == 0 {
		if *asJSON {
			return printJSON(cfg, map[string]any{"ran": 0, "items": items})
		}
		fmt.Fprintln(cfg.Out, "No pending items in queue.")
		return nil
	}
	results, totalTokens, capHit := executeQueueBatch(ctx, cfg, s.repo.CommonDir, pending, *concurrency, *batchMaxTokens)
	if *asJSON {
		return printJSON(cfg, map[string]any{"ran": len(results), "tokens": totalTokens, "token_cap_reached": capHit, "results": results})
	}
	printQueueSummary(cfg, results, totalTokens, capHit)
	for _, r := range results {
		if r.Status == "failed" || r.Status == "paused" {
			return exit(ExitNotVerified)
		}
	}
	return nil
}

func executeQueueBatch(ctx context.Context, cfg Config, commonDir string, pending []queueItem, concurrency int, batchMaxTokens int64) ([]queueItem, int64, bool) {
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var results []queueItem
	var totalTokens int64
	capHit := false

	for _, item := range pending {
		sem <- struct{}{}
		mu.Lock()
		stop := ctx.Err() != nil || (batchMaxTokens > 0 && totalTokens >= batchMaxTokens)
		if batchMaxTokens > 0 && totalTokens >= batchMaxTokens {
			capHit = true
		}
		mu.Unlock()
		if stop {
			<-sem
			break
		}
		wg.Add(1)
		go func(it queueItem) {
			defer wg.Done()
			defer func() { <-sem }()
			done := runOneQueuedItem(ctx, cfg, commonDir, it)
			mu.Lock()
			totalTokens += done.Tokens
			results = append(results, done)
			mu.Unlock()
		}(item)
	}
	wg.Wait()
	return results, totalTokens, capHit
}

func runOneQueuedItem(ctx context.Context, cfg Config, commonDir string, it queueItem) queueItem {
	updateQueueItem(commonDir, it.ID, func(q *queueItem) {
		q.Status = "running"
		q.Message = ""
		q.Updated = time.Now().UTC()
	})
	args := []string{"--local", "--id", it.ID, "--branch", it.Branch, "--json"}
	if it.PR {
		args = append(args, "--pr")
	}
	if it.Draft {
		args = append(args, "--draft")
	}
	if it.MaxTokens > 0 {
		args = append(args, "--max-tokens", fmt.Sprintf("%d", it.MaxTokens))
	}
	args = append(args, it.Request)

	var out, errBuf bytes.Buffer
	itemCfg := cfg
	itemCfg.Out, itemCfg.Err = &out, &errBuf
	runErr := runConfiguredWorkflow(ctx, itemCfg, args)

	var reply struct {
		Next       string `json:"next"`
		Tokens     int64  `json:"tokens"`
		PRURL      string `json:"pr_url"`
		Diagnostic string `json:"diagnostic"`
	}
	_ = json.Unmarshal(out.Bytes(), &reply)
	it.Tokens = reply.Tokens
	it.PRURL = reply.PRURL
	switch {
	case runErr == nil && reply.Next == "done":
		it.Status = "done"
	case reply.Next == "paused":
		it.Status = "paused"
		it.Message = cmp.Or(reply.Diagnostic, "paused")
	default:
		it.Status = "failed"
		it.Message = cmp.Or(reply.Diagnostic, strings.TrimSpace(errBuf.String()), errString(runErr))
	}
	it.Updated = time.Now().UTC()
	updateQueueItem(commonDir, it.ID, func(q *queueItem) { *q = it })
	return it
}

func updateQueueItem(commonDir, id string, mutate func(*queueItem)) {
	_ = withQueueLock(context.Background(), commonDir, func(items []queueItem) ([]queueItem, error) {
		for i := range items {
			if items[i].ID == id {
				mutate(&items[i])
				return items, nil
			}
		}
		return items, nil
	})
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func printQueueSummary(cfg Config, results []queueItem, totalTokens int64, capHit bool) {
	fmt.Fprintf(cfg.Out, "Queue batch complete (%d task(s), %s tokens):\n", len(results), commas(totalTokens))
	for _, r := range results {
		line := fmt.Sprintf("  %-18s %-7s branch:%s", r.ID, r.Status, r.Branch)
		if r.PRURL != "" {
			line += " pr:" + r.PRURL
		}
		if r.Message != "" {
			line += " (" + boundedSummary(r.Message, 80) + ")"
		}
		fmt.Fprintln(cfg.Out, line)
	}
	if capHit {
		fmt.Fprintln(cfg.Out, "Batch token cap reached; remaining pending items stay queued.")
	}
}
