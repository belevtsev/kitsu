package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/belevtsev/kitsu/v3/internal/decl"
	"github.com/belevtsev/kitsu/v3/internal/gate"
	"github.com/belevtsev/kitsu/v3/internal/gitx"
	"github.com/belevtsev/kitsu/v3/internal/store"
)

// MaxContext is the most characters `kitsu context` prints. Every session
// carries this text on every turn, so the limit only goes down.
const MaxContext = 620

// runContext introduces the workflow and reports the supporting gate's state.
// Outside a repository it prints nothing and exits 0. For a host it reads the host's notice from
// standard input, which says where the session works; that is not always the
// directory the host starts a hook in.
func runContext(ctx context.Context, cfg Config, args []string) error {
	flags := newFlags("context")
	host := flags.String("host", "", "")
	if p, err := parseArgs(flags, args); err != nil || len(p.pos) > 0 || p.dash || (*host != "" && *host != "claude" && *host != "codex") {
		return usagef("usage: kitsu context [--host claude|codex], with the host's notice on standard input when a host is named")
	}
	dir, err := os.Getwd()
	var notice struct {
		Dir     string `json:"cwd"`
		Session string `json:"session_id"`
	}
	if *host != "" && json.NewDecoder(cfg.In).Decode(&notice) == nil && notice.Dir != "" {
		dir, err = notice.Dir, nil
	}
	if err != nil {
		return nil
	}
	repo, err := gitx.Open(ctx, dir)
	if err != nil || repo.Root == "" {
		return nil
	}
	fmt.Fprint(cfg.Out, workflowContext(*host))
	if nativeSessionID.MatchString(notice.Session) {
		fmt.Fprintf(cfg.Out, "Kitsu session ID for --actor: %s\n", notice.Session)
	}
	if src, err := decl.LocateRoot(repo.Root); err != nil {
		fmt.Fprintln(cfg.Out, "The repository's kitsu.toml declaration could not be inspected; gate readiness is unknown.")
		return nil
	} else if src.Format == decl.FormatNone {
		fmt.Fprintln(cfg.Out, "This repository has no kitsu.toml declaration. Ask before declaring checks; passing check evidence has not been established.")
		return nil
	}
	mode, _ := store.Open(repo.CommonDir).Mode()
	_, configured, _ := repo.HooksDir(ctx)
	fmt.Fprint(cfg.Out, contextText(gate.State(ctx, repo), mode, configured))
	return nil
}

func workflowContext(host string) string {
	invocation := "select Kitsu's task skill in your host"
	if host == "claude" {
		invocation = "use /kitsu:task"
	} else if host == "codex" {
		invocation = "select the task skill from the Kitsu plugin"
	}
	if host == "" {
		host = "<host>"
	}
	return "Kitsu verifies coding tasks: " + invocation + ". Setup: `kitsu agent check --host " + host + "`.\n\n"
}

// contextText is the text for one state of the gate. configured says that
// core.hooksPath is set, so that kitsu writes no hook in this clone. Where the
// hooks do not run, the text says so before it says what the gate does.
func contextText(hooks, mode string, configured bool) string {
	intro, state := "This repository is gated by kitsu. git", "The hooks are installed.\n"
	switch {
	case hooks != gate.Installed && configured:
		intro, state = "This repository declares checks for kitsu, but the hooks git runs in this clone (core.hooksPath) do not all call kitsu, so nothing is gated here yet; `kitsu init` prints the line to add to each. Once they call kitsu, git", ""
	case hooks != gate.Installed:
		intro, state = "This repository declares checks for kitsu, but the hooks are not installed in this clone, so nothing is gated here yet; `kitsu init` installs them. Once they are installed, git", ""
	case mode == store.Observe:
		state = "The hooks are installed. The gate only observes here: it records what it would deny and allows the operation.\n"
	}
	return intro + " allows a commit or a push only when every kitsu.toml check has a passing run on exactly that content.\n" +
		"- `kitsu run` records missing checks and `kitsu status` lists them. Approval is the developer's: `kitsu check trust`.\n" +
		"- Never bypass a denied commit or push.\n" + state
}
