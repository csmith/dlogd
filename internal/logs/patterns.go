package logs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/csmith/containuum/v2"
	"github.com/goccy/go-yaml"
)

// Pattern describes the log lines to count, optionally limited to particular
// containers. A container must satisfy every limit that is set.
type Pattern struct {
	Name      string         `yaml:"name"`
	Regex     *regexp.Regexp `yaml:"regex"`
	Container *regexp.Regexp `yaml:"container"`
	Image     *regexp.Regexp `yaml:"image"`
}

func (p Pattern) appliesTo(c containuum.Container) bool {
	return (p.Container == nil || p.Container.MatchString(c.Name)) &&
		(p.Image == nil || p.Image.MatchString(c.Image))
}

// LoadPatterns reads patterns from a YAML file, or from every .yml and .yaml
// file directly inside a directory.
func LoadPatterns(path string) ([]Pattern, error) {
	files, err := patternFiles(path)
	if err != nil {
		return nil, err
	}

	var patterns []Pattern
	sources := make(map[string]string)
	for _, file := range files {
		loaded, err := loadPatternFile(file)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		for _, p := range loaded {
			if source, ok := sources[p.Name]; ok {
				return nil, fmt.Errorf("%s: pattern %q is already defined in %s", file, p.Name, source)
			}
			sources[p.Name] = file
		}
		patterns = append(patterns, loaded...)
	}
	return patterns, nil
}

func loadPatternFile(path string) ([]Pattern, error) {
	var config struct {
		Patterns []Pattern `yaml:"patterns"`
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	// Reject unknown fields: a misspelt container limit would otherwise
	// silently apply the pattern to every container.
	if err := yaml.NewDecoder(file, yaml.Strict()).Decode(&config); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}

	for i, p := range config.Patterns {
		if p.Name == "" {
			return nil, fmt.Errorf("pattern %d has no name", i+1)
		}
		if p.Regex == nil {
			return nil, fmt.Errorf("pattern %q has no regex", p.Name)
		}
	}
	return config.Patterns, nil
}

func patternFiles(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return []string{path}, nil
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}

	var files []string
	for _, entry := range entries {
		ext := filepath.Ext(entry.Name())
		if !entry.IsDir() && (ext == ".yml" || ext == ".yaml") {
			files = append(files, filepath.Join(path, entry.Name()))
		}
	}
	return files, nil
}
