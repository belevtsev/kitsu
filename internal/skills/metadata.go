package skills

import (
	"fmt"

	"github.com/belevtsev/kitsu/v3/internal/decl"
)

func validSkillHost(host string) bool { return host == "codex" || host == "claude" || host == "agy" }

// ReadMetadata reads bounded metadata from an original SKILL.md file or skill
// directory. It applies no installation or enablement policy and proves neither
// host discovery nor loading; callers must check effective host policy separately.
func ReadMetadata(path, host string) (Entry, error) {
	if !validSkillHost(host) {
		return Entry{}, fmt.Errorf("unknown skill host %q", host)
	}
	return readSkill(skillPath(path), host)
}

// ReadCustomMetadata reads bounded metadata for a built-in or custom YAML host.
func ReadCustomMetadata(path, host string) (Entry, error) {
	if !validSkillHost(host) && !decl.ValidHostName(host) {
		return Entry{}, fmt.Errorf("unknown skill host %q", host)
	}
	return readSkill(skillPath(path), host)
}
