package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/belevtsev/kitsu/v3/internal/decl"
	"github.com/belevtsev/kitsu/v3/internal/gate"
	"github.com/belevtsev/kitsu/v3/internal/gitx"
	"github.com/belevtsev/kitsu/v3/internal/store"
)

const newDeclaration = `# The checks this repository requires before a commit or a push.
# Add one with:  kitsu add <id> -- <program> [<argument>...]
version = 1
`

func runInit(ctx context.Context, cfg Config, args []string) error {
	flags := newFlags("init")
	observe := flags.Bool("observe", false, "")
	p, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	if len(p.pos) > 0 || p.dash {
		return usagef("init takes no arguments; usage: kitsu init [--observe]")
	}
	s, err := open(ctx, cfg, true)
	if err != nil {
		return err
	}
	path := filepath.Join(s.repo.Root, decl.FileName)
	shared := detectSharedWorkspaceDirs(ctx, s.repo)
	created, err := createDeclaration(path, shared)
	if err != nil {
		return failf("%v", err)
	}
	foreign, err := gate.Install(ctx, s.repo)
	if err != nil {
		return failf("the hooks cannot be installed: %v", err)
	}
	mode := store.Enforce
	if *observe {
		mode = store.Observe
	}
	if err := s.store.SetMode(mode); err != nil {
		return failf("the mode cannot be written to %s: %v", s.store.Dir, err)
	}
	if created {
		fmt.Fprintf(cfg.Out, "created %s with no checks\n", decl.FileName)
		if len(shared) > 0 {
			fmt.Fprintf(cfg.Out, "shared ignored workspace dependencies: %s\n", strings.Join(shared, ", "))
		}
	} else {
		fmt.Fprintf(cfg.Out, "%s is kept as it is\n", decl.FileName)
	}
	own := gate.Own(ctx, s.repo)
	if len(own) > 0 {
		fmt.Fprintf(cfg.Out, "installed the hooks %s\n", strings.Join(own, ", "))
	}
	if shared := sharedHooks(own, foreign); len(shared) > 0 {
		fmt.Fprintf(cfg.Out, "left as they are, because another tool wrote them and they call kitsu already: %s\n", strings.Join(shared, ", "))
	}
	if mode == store.Observe {
		fmt.Fprintln(cfg.Out, "the gate observes: each hook records what it would have decided and allows the operation")
	} else {
		fmt.Fprintln(cfg.Out, "the gate enforces: a commit or a push needs a passing run of every declared check")
	}
	next := "next: kitsu add <id> -- <program> [<argument>...], then kitsu run"
	if data, err := os.ReadFile(path); err == nil && !created {
		if file, err := decl.Parse(data); err == nil && len(file.Checks) > 0 {
			next = "next: kitsu run"
		}
	}
	fmt.Fprintln(cfg.Out, next)
	if len(foreign) == 0 {
		return nil
	}
	printForeign(cfg, s, foreign)
	return exit(ExitForeignHook)
}

var commonSharedWorkspaceDirs = []string{"node_modules", ".venv", "venv", "target"}

func detectSharedWorkspaceDirs(ctx context.Context, repo *gitx.Repo) []string {
	var found []string
	for _, rel := range commonSharedWorkspaceDirs {
		info, err := os.Stat(filepath.Join(repo.Root, rel))
		if err != nil || !info.IsDir() {
			continue
		}
		if repo.IsIgnored(ctx, rel) {
			found = append(found, rel)
		}
	}
	return found
}

// createDeclaration writes a new kitsu.toml and leaves an existing one alone.
func createDeclaration(path string, shared []string) (created bool, err error) {
	if _, err := os.Lstat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	body := newDeclaration
	if len(shared) > 0 {
		quoted := make([]string, len(shared))
		for i, rel := range shared {
			quoted[i] = strconv.Quote(rel)
		}
		body += "\n[workspace]\nshare = [" + strings.Join(quoted, ", ") + "]\n"
	}
	return true, os.WriteFile(path, []byte(body), 0o644)
}

// sharedHooks lists the hooks that kitsu neither wrote nor asks the user to
// edit: another tool wrote them, and they call kitsu already.
func sharedHooks(own []string, foreign []gate.Foreign) []string {
	var shared []string
	for _, name := range gate.Hooks {
		left := slices.ContainsFunc(foreign, func(f gate.Foreign) bool { return f.Name == name })
		if !left && !slices.Contains(own, name) {
			shared = append(shared, name)
		}
	}
	return shared
}

// printForeign tells the user which hooks kitsu left alone and the line to add
// to each.
func printForeign(cfg Config, s *session, foreign []gate.Foreign) {
	if _, configured, _ := s.repo.HooksDir(context.Background()); configured {
		fmt.Fprintln(cfg.Err, "kitsu: core.hooksPath is set, so kitsu wrote no hook. That directory belongs to its owner.")
	} else {
		fmt.Fprintln(cfg.Err, "kitsu: these hooks were written by another tool, and kitsu did not change them.")
	}
	fmt.Fprintln(cfg.Err, "kitsu: add the line shown to each hook. It must be the last command of that hook:")
	for _, f := range foreign {
		fmt.Fprintf(cfg.Err, "  %s\n      %s\n", f.Path, gate.Line(f.Name))
	}
}
