package decl

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	// YAMLFileName and YMLFileName are unified repository configuration files.
	YAMLFileName = "kitsu.yaml"
	YMLFileName  = "kitsu.yml"
	// RolesFileName is the legacy TOML roles file checked for mixed-format conflicts.
	RolesFileName = "kitsu-roles.toml"

	maxDeclBytes = 1 << 20
)

// Format identifies a repository's declaration format.
type Format int

const (
	FormatNone Format = iota
	FormatTOML
	FormatYAML
)

// Source is one discovered repository declaration file and its raw bytes.
type Source struct {
	Name   string
	Format Format
	Data   []byte
}

// IsYAMLFile reports whether name is a supported YAML declaration filename.
func IsYAMLFile(name string) bool {
	return name == YAMLFileName || name == YMLFileName
}

// IsDeclarationFile reports whether name is any supported declaration filename.
func IsDeclarationFile(name string) bool {
	return name == FileName || IsYAMLFile(name)
}

// ParseAuto parses data according to the declaration filename extension.
func ParseAuto(name string, data []byte) (*File, error) {
	if IsYAMLFile(name) {
		return ParseYAML(name, data)
	}
	return Parse(data)
}

// LocateRoot finds the repository's declaration file at root, failing closed if
// conflicting YAML and TOML configuration files exist together.
func LocateRoot(root string) (Source, error) {
	if root == "" {
		return Source{}, nil
	}
	return LocateTree(func(name string) ([]byte, bool, error) {
		return readRegularRootFile(filepath.Join(root, name), name)
	})
}

// LocateTree applies the same fail-closed discovery rules using read (for example
// reading from a Git tree snapshot via gitx.Repo.Declaration).
func LocateTree(read func(name string) ([]byte, bool, error)) (Source, error) {
	var yamlSrc Source
	yamlCount := 0
	for _, name := range []string{YAMLFileName, YMLFileName} {
		data, found, err := read(name)
		if err != nil {
			if found {
				return Source{}, &Error{SourceName: name, Problems: []Problem{{Text: err.Error()}}}
			}
			return Source{}, err
		}
		if found {
			yamlCount++
			if yamlSrc.Name == "" {
				yamlSrc = Source{Name: name, Format: FormatYAML, Data: data}
			}
		}
	}
	tomlData, tomlFound, tomlErr := read(FileName)
	if tomlErr != nil {
		if tomlFound {
			return Source{}, &Error{SourceName: FileName, Problems: []Problem{{Text: tomlErr.Error()}}}
		}
		return Source{}, tomlErr
	}
	_, rolesFound, rolesErr := read(RolesFileName)
	if rolesErr != nil && !rolesFound {
		return Source{}, rolesErr
	}
	if yamlCount > 1 {
		return Source{}, &Error{
			SourceName: YAMLFileName,
			Problems:   []Problem{{Text: "conflicting YAML declarations: keep only kitsu.yaml or kitsu.yml"}},
		}
	}
	if yamlCount == 1 {
		if tomlFound || rolesFound {
			return Source{}, &Error{
				SourceName: yamlSrc.Name,
				Problems:   []Problem{{Text: fmt.Sprintf("conflicting configuration: %s cannot be combined with %s or %s; keep only one format", yamlSrc.Name, FileName, RolesFileName)}},
			}
		}
		return yamlSrc, nil
	}
	if tomlFound {
		return Source{Name: FileName, Format: FormatTOML, Data: tomlData}, nil
	}
	return Source{}, nil
}

func readRegularRootFile(path, name string) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, true, fmt.Errorf("%s must be a regular file, not a link or directory", name)
	}
	if info.Size() > maxDeclBytes {
		return nil, true, fmt.Errorf("%s exceeds 1 MiB", name)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, true, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxDeclBytes+1))
	if err != nil {
		return nil, true, err
	}
	if len(data) > maxDeclBytes {
		return nil, true, fmt.Errorf("%s exceeds 1 MiB", name)
	}
	return data, true, nil
}
