package roles

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/belevtsev/kitsu/v3/internal/skills"
)

// SpecialistSettings records the configuration supplied for a worker reservation.
// Actual model use and skill loading are observations of the host.
type SpecialistSettings struct {
	Host             string             `json:"host"`
	Model            Model              `json:"model"`
	Skills           []skills.Reference `json:"skills"`
	Instructions     string             `json:"instructions,omitempty"`
	InstructionsFile string             `json:"instructions_file,omitempty"`
	InstructionsHash string             `json:"instructions_sha256,omitempty"`
}

// SpecialistHost resolves a repository assignment or checks an explicit host
// for legacy policy. An explicit host on a configured role must match.
func (c *Config) SpecialistHost(host, id string) (string, error) {
	if !Known(id) {
		return "", fmt.Errorf("unknown specialist role %q", id)
	}
	if c != nil && c.Version == WorkflowConfigVersion {
		assigned := c.ConfiguredHost(id)
		if assigned == "" {
			return "", fmt.Errorf("%s specialist is not configured in %s", id, FileName)
		}
		if host != "" && host != assigned {
			return "", fmt.Errorf("%s is assigned to %s in %s, got host %q", id, assigned, FileName, host)
		}
		return assigned, nil
	}
	if !slices.Contains(Hosts, host) {
		return "", fmt.Errorf("%s host must be codex, claude, or agy", id)
	}
	return host, nil
}

// ResolveSpecialist returns the requested settings and original skills of a
// role that a daily task starts.
func ResolveSpecialist(root, host, id string) (*SpecialistSettings, error) {
	cfg, err := Load(root)
	if err != nil {
		return nil, err
	}
	settings, err := cfg.resolveSpecialist(root, host, id, map[string]skills.Catalog{})
	return cfg.daily(id, settings), err
}

// ResolveWorkflow resolves the complete version 2 repository role assignment.
func ResolveWorkflow(root string) (map[string]SpecialistSettings, error) {
	cfg, err := Load(root)
	if err != nil {
		return nil, err
	}
	return cfg.ResolveWorkflow(root)
}

// ResolveWorkflow resolves the roles and skills of this policy snapshot.
func (cfg *Config) ResolveWorkflow(root string) (map[string]SpecialistSettings, error) {
	if cfg.Version != WorkflowConfigVersion {
		return nil, fmt.Errorf("configured workflow requires version 2 in %s", FileName)
	}
	settings := make(map[string]SpecialistSettings, len(cfg.assignments))
	catalogs := map[string]skills.Catalog{}
	for _, id := range IDs() {
		if cfg.ConfiguredHost(id) == "" {
			continue
		}
		resolved, err := cfg.resolveSpecialist(root, "", id, catalogs)
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", id, err)
		}
		settings[id] = *resolved
	}
	return settings, nil
}

func (c *Config) resolveSpecialist(root, host, id string, catalogs map[string]skills.Catalog) (*SpecialistSettings, error) {
	host, err := c.SpecialistHost(host, id)
	if err != nil {
		return nil, err
	}
	settings := SpecialistSettings{Host: host, Skills: []skills.Reference{}}
	for _, role := range defaults {
		if role.ID == id {
			settings.Model = c.roleModel(role, host)
			break
		}
	}
	if err := c.resolveInstructions(root, id, &settings); err != nil {
		return nil, err
	}
	selected := c.Skills[host][id]
	if len(selected) == 0 {
		return &settings, nil
	}
	catalog, ok := catalogs[host]
	if !ok {
		if spec, custom := c.CustomHost(host); custom {
			catalog, err = skills.DiscoverCustom(root, host, spec.SkillPaths, nil)
		} else {
			catalog, err = skills.Discover(root, host)
		}
		if err != nil {
			return nil, err
		}
		catalogs[host] = catalog
	}
	entries, err := catalog.Resolve(selected)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		settings.Skills = append(settings.Skills, entry.Reference())
	}
	return &settings, nil
}

func (c *Config) resolveInstructions(root, id string, settings *SpecialistSettings) error {
	if c == nil || len(c.Instructions) == 0 {
		return nil
	}
	instr, ok := c.Instructions[id]
	if !ok {
		return nil
	}
	settings.Instructions = instr.Text
	if instr.File == "" {
		return nil
	}
	if root == "" {
		return fmt.Errorf("instructions_file %q requires a repository root", instr.File)
	}
	data, err := ReadBoundedRepoFile(root, instr.File, MaxRoleText)
	if err != nil {
		return fmt.Errorf("instructions_file %q: %w", instr.File, err)
	}
	sum := sha256.Sum256(data)
	settings.InstructionsFile = instr.File
	settings.InstructionsHash = hex.EncodeToString(sum[:])
	return nil
}

// ReadBoundedRepoFile reads a regular UTF-8 file inside root without following
// symlinks outside root, enforcing a maximum character count.
func ReadBoundedRepoFile(root, rel string, maxRunes int) ([]byte, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	info, err := r.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("must be a regular file, not a symlink or directory")
	}
	f, err := r.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	maxBytes := int64(maxRunes*utf8.UTFMax + 1)
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return nil, fmt.Errorf("must be valid UTF-8 text")
	}
	if utf8.RuneCount(data) > maxRunes {
		return nil, fmt.Errorf("exceeds %d characters", maxRunes)
	}
	return data, nil
}
