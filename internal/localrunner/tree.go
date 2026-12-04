package localrunner

import (
	"bytes"
	"context"
	"crypto/sha1" // #nosec G505 -- Git SHA-1 blob object identity.
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/belevtsev/kitsu/v3/internal/proc"
	"github.com/belevtsev/kitsu/v3/internal/roles"
	"github.com/belevtsev/kitsu/v3/internal/workflowrunner"
)

type treeEntry struct {
	mode string
	oid  string
}

// materializeTree checks out treeOID into tree using the project's object
// store via alternates, strips host configuration paths, commits the baseline,
// and symlinks any declared gitignored dependency paths from share.
func materializeTree(ctx context.Context, project, tree, treeOID string, share []string) error {
	if err := os.RemoveAll(tree); err != nil {
		return err
	}
	if err := os.MkdirAll(tree, 0o700); err != nil {
		return err
	}
	objects := proc.Run(ctx, proc.Spec{Path: "git", Args: []string{"rev-parse", "--path-format=absolute", "--git-path", "objects"},
		Dir: project, Env: environment(), StdoutLimit: 4 << 10})
	if objects.Code != 0 {
		return fmt.Errorf("git rev-parse objects: %s %v", bytes.TrimSpace(objects.Stderr), objects.Err)
	}
	if err := runGit(ctx, tree, "init", "-q", "--template="); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tree, ".git", "objects", "info", "alternates"), objects.Stdout, 0o600); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"config", "core.fsmonitor", "false"},
		{"config", "core.longpaths", "true"},
		{"read-tree", treeOID},
		{"checkout-index", "-a", "-f"},
	} {
		if err := runGit(ctx, tree, args...); err != nil {
			return err
		}
	}
	entries, err := lsTree(ctx, tree, treeOID)
	if err != nil {
		return err
	}
	for name := range entries {
		if roles.HostConfigurationPath(name) {
			_ = os.RemoveAll(filepath.Join(tree, filepath.FromSlash(name)))
		}
	}
	for _, args := range [][]string{
		{"add", "-A", "-f"},
		{"-c", "user.name=Kitsu", "-c", "user.email=kitsu@localhost", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull,
			"commit", "-q", "--no-verify", "--allow-empty", "-m", "Candidate"},
	} {
		if err := runGit(ctx, tree, args...); err != nil {
			return err
		}
	}
	return shareDeps(ctx, project, tree, share)
}

func runGit(ctx context.Context, dir string, args ...string) error {
	ended := proc.Run(ctx, proc.Spec{Path: "git", Args: args, Dir: dir, Env: environment(), StderrLimit: 4 << 10})
	if ended.Code != 0 {
		return fmt.Errorf("git %s: %s %v", args[0], bytes.TrimSpace(ended.Stderr), ended.Err)
	}
	return nil
}

// shareDeps symlinks declared gitignored dependency directories from project
// (or its main worktree when project is a linked Git worktree) into tree so
// checks and developers can use installed dependencies locally.
func shareDeps(ctx context.Context, project, tree string, share []string) error {
	roots := shareRoots(ctx, project)
	for _, rel := range share {
		src := findSharedSource(ctx, roots, rel)
		if src == "" {
			continue
		}
		dst := filepath.Join(tree, filepath.FromSlash(rel))
		if _, err := os.Lstat(dst); err == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.Symlink(src, dst); err != nil {
			return err
		}
	}
	return nil
}

func shareRoots(ctx context.Context, project string) []string {
	roots := []string{project}
	if mainRoot := mainWorktreeRoot(ctx, project); mainRoot != "" && mainRoot != project {
		roots = append(roots, mainRoot)
	}
	return roots
}

func findSharedSource(ctx context.Context, roots []string, rel string) string {
	for _, root := range roots {
		src := filepath.Join(root, filepath.FromSlash(rel))
		if _, err := os.Lstat(src); err != nil {
			continue
		}
		if isIgnored(ctx, root, rel) {
			return src
		}
	}
	return ""
}

func mainWorktreeRoot(ctx context.Context, project string) string {
	common := proc.Run(ctx, proc.Spec{Path: "git", Args: []string{"rev-parse", "--path-format=absolute", "--git-common-dir"},
		Dir: project, Env: environment(), StdoutLimit: 4 << 10})
	if common.Code != 0 {
		return ""
	}
	commonDir := strings.TrimSpace(string(common.Stdout))
	if filepath.Base(commonDir) != ".git" {
		return ""
	}
	root := filepath.Dir(commonDir)
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		return resolved
	}
	return root
}

func isIgnored(ctx context.Context, project, rel string) bool {
	ended := proc.Run(ctx, proc.Spec{Path: "git", Args: []string{"check-ignore", "--no-index", "--", rel}, Dir: project, Env: environment(), StderrLimit: 1024})
	return ended.Code == 0
}

func removeSharedLinks(ctx context.Context, project, tree string, share []string) {
	roots := shareRoots(ctx, project)
	for _, rel := range share {
		dst := filepath.Join(tree, filepath.FromSlash(rel))
		target, err := os.Readlink(dst)
		if err != nil {
			continue
		}
		for _, root := range roots {
			if target == filepath.Join(root, filepath.FromSlash(rel)) {
				_ = os.Remove(dst)
				break
			}
		}
	}
}

func lsTree(ctx context.Context, dir, treeOID string) (map[string]treeEntry, error) {
	ended := proc.Run(ctx, proc.Spec{Path: "git", Args: []string{"ls-tree", "-r", "-z", treeOID}, Dir: dir, Env: environment(), StdoutLimit: 64 << 20, StderrLimit: 4 << 10})
	if ended.Code != 0 || ended.Overflow {
		return nil, fmt.Errorf("git ls-tree: %s %v", bytes.TrimSpace(ended.Stderr), ended.Err)
	}
	entries := map[string]treeEntry{}
	for raw := range bytes.SplitSeq(ended.Stdout, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		header, nameBytes, ok := bytes.Cut(raw, []byte{'\t'})
		fields := strings.Fields(string(header))
		if !ok || len(fields) != 3 {
			continue
		}
		entries[string(nameBytes)] = treeEntry{mode: fields[0], oid: fields[2]}
	}
	return entries, nil
}

// changesFromTree computes the file delta between the baseline Git treeOID and
// the files left in tree, preserving untouched repo symlinks and submodules.
func changesFromTree(ctx context.Context, project, tree, treeOID string, share []string) ([]workflowrunner.File, error) {
	removeSharedLinks(ctx, project, tree, share)
	known, err := lsTree(ctx, tree, treeOID)
	if err != nil {
		return nil, err
	}
	for name := range known {
		if roles.HostConfigurationPath(name) {
			delete(known, name)
		}
	}
	root, err := os.OpenRoot(tree)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	d := treeDiff{root: root, tree: tree, known: known}
	var fresh []string
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == ".git" && entry.IsDir() {
			return fs.SkipDir
		}
		old, existed := d.known[name]
		if entry.IsDir() {
			if existed && old.mode == "160000" {
				delete(d.known, name)
				return fs.SkipDir
			}
			return nil
		}
		if !existed {
			fresh = append(fresh, name)
			return nil
		}
		return d.compareExisting(name, old)
	})
	if err == nil {
		fresh, err = unignored(ctx, project, fresh)
	}
	for _, name := range fresh {
		if err == nil {
			err = d.addFresh(name)
		}
	}
	for name, old := range d.known {
		if old.mode != "160000" {
			d.out = append(d.out, workflowrunner.File{Path: name})
		}
	}
	if err == nil && d.size > workflowrunner.MaxBundle {
		err = errors.New("the worker changed more than the 16 MiB a job may return")
	}
	slices.SortFunc(d.out, func(a, b workflowrunner.File) int { return strings.Compare(a.Path, b.Path) })
	return d.out, err
}

type treeDiff struct {
	root  *os.Root
	tree  string
	known map[string]treeEntry
	out   []workflowrunner.File
	size  int
}

func (d *treeDiff) compareExisting(name string, old treeEntry) error {
	delete(d.known, name)
	if old.mode == "120000" {
		target, err := os.Readlink(filepath.Join(d.tree, filepath.FromSlash(name)))
		if err != nil || gitBlobOID([]byte(target), len(old.oid) == 64) != old.oid {
			return fmt.Errorf("the worker modified symlink %q, which cannot be imported", name)
		}
		return nil
	}
	info, data, mode, err := d.readRegular(name, old.mode)
	if err != nil {
		return err
	}
	_ = info
	if mode != old.mode || gitBlobOID(data, len(old.oid) == 64) != old.oid {
		d.out = append(d.out, workflowrunner.File{Path: name, Mode: mode, Data: data})
		d.size += len(data)
	}
	return nil
}

func (d *treeDiff) addFresh(name string) error {
	_, data, mode, err := d.readRegular(name, "")
	if err != nil {
		return err
	}
	d.out = append(d.out, workflowrunner.File{Path: name, Mode: mode, Data: data})
	d.size += len(data)
	return nil
}

func (d *treeDiff) readRegular(name, priorMode string) (fs.FileInfo, []byte, string, error) {
	info, err := d.root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > workflowrunner.MaxBundle {
		return nil, nil, "", errors.Join(err, fmt.Errorf("the worker left %q, which is not a regular file of the bundle's size", name))
	}
	data, err := d.root.ReadFile(name)
	if err != nil {
		return nil, nil, "", err
	}
	mode := priorMode
	if runtime.GOOS != "windows" || mode == "" {
		mode = "100644"
		if info.Mode()&0o111 != 0 {
			mode = "100755"
		}
	}
	return info, data, mode, nil
}

func gitBlobOID(data []byte, sha256Repo bool) string {
	header := fmt.Sprintf("blob %d\x00", len(data))
	if sha256Repo {
		h := sha256.New()
		h.Write([]byte(header))
		h.Write(data)
		return hex.EncodeToString(h.Sum(nil))
	}
	h := sha1.New() // #nosec G401 -- Git SHA-1 blob object identity.
	h.Write([]byte(header))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}
