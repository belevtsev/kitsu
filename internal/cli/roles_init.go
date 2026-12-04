package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/belevtsev/kitsu/v3/internal/decl"
	"github.com/belevtsev/kitsu/v3/internal/roles"
)

func runRoleInit(ctx context.Context, cfg Config, args []string) error {
	flags := newFlags("role init")
	host := flags.String("host", "", "")
	asJSON := flags.Bool("json", false, "")
	asYAML := flags.Bool("yaml", false, "")
	p, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	if len(p.pos) != 0 || p.dash || uxFlagSet(flags, "host") && !uxValidHost(*host) {
		return usagef("usage: kitsu role init [--host codex|claude|agy] [--yaml] [--json]")
	}
	root, path, lock, err := uxRoleDestination(ctx, cfg, false)
	if err != nil {
		return err
	}
	path, err = resolveRoleInitPath(root, path, *asYAML)
	if err != nil {
		return err
	}
	before, err := uxReadFile(path)
	if err != nil {
		return failf("%v", err)
	}
	if *host == "" {
		value, err := uxInstalledHost()
		if err != nil {
			return failf("%v", err)
		}
		if value == "" {
			return usagef("choose a default with `kitsu role init --host codex|claude|agy`")
		}
		*host = value
	}
	data, err := buildRoleInitData(path, before, *host)
	if err != nil {
		return err
	}
	if err := uxSaveFile(ctx, before, lock, nil, data); err != nil {
		return failf("initialize role settings: %v", err)
	}
	if *asJSON {
		return printJSON(cfg, map[string]string{"path": path, "host": *host})
	}
	fmt.Fprintf(cfg.Out, "Created %s with %s role assignments. Inspect them with kitsu role list.\n", path, *host)
	return nil
}

func resolveRoleInitPath(root, path string, asYAML bool) (string, error) {
	if !asYAML {
		return path, nil
	}
	src, err := decl.LocateRoot(root)
	if err != nil {
		return "", failf("%v", err)
	}
	if src.Format == decl.FormatTOML {
		return "", failf("cannot create %s while %s exists; keep only one configuration format", decl.YAMLFileName, decl.FileName)
	}
	if src.Format == decl.FormatYAML {
		return filepath.Join(root, src.Name), nil
	}
	return filepath.Join(root, decl.YAMLFileName), nil
}

func buildRoleInitData(path string, before uxSnapshot, host string) ([]byte, error) {
	if decl.IsYAMLFile(filepath.Base(path)) {
		if !before.exists {
			return roles.YAMLWorkflowTemplate(host, nil), nil
		}
		existing, err := roles.ParseYAML(filepath.Base(path), before.data)
		if err != nil {
			return nil, failf("%v", err)
		}
		if existing.Version == roles.WorkflowConfigVersion {
			return nil, failf("%s already configures roles. Inspect them with `kitsu role list`.", path)
		}
		data, err := roles.EditYAMLSelection(filepath.Base(path), before.data, host, "developer", roles.Model{}, nil, false)
		if err != nil {
			return nil, failf("%v", err)
		}
		return data, nil
	}
	if before.exists {
		return nil, failf("%s already exists. Inspect it with `kitsu role list`.", path)
	}
	data := roles.WorkflowTemplate(host)
	if _, err := roles.Parse(data); err != nil {
		return nil, failf("%v", err)
	}
	return data, nil
}

func dailyRoleConfig(root string) (*roles.Config, error) {
	config, err := roles.Load(root)
	if err != nil || config.Version == roles.WorkflowConfigVersion {
		return config, err
	}
	if config.Format != decl.FormatYAML {
		if _, err := os.Lstat(filepath.Join(root, roles.FileName)); !errors.Is(err, fs.ErrNotExist) {
			return config, err
		}
	}
	host, err := uxInstalledHost()
	if err != nil {
		return config, err
	}
	if host == "" {
		return nil, usagef("create role assignments with `kitsu role init --host codex|claude|agy`")
	}
	return roles.LoadWithWorkflowDefault(root, roles.WorkflowTemplate(host))
}
