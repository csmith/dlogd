package logs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func patternNames(patterns []Pattern) []string {
	names := make([]string, 0, len(patterns))
	for _, p := range patterns {
		names = append(names, p.Name)
	}
	return names
}

func TestLoadPatterns_file(t *testing.T) {
	patterns, err := LoadPatterns(
		writeFile(
			t,
			t.TempDir(),
			"patterns.txt",
			`
patterns:
  - name: errors
    regex: 'error'
  - name: limited
    regex: 'slow'
    container: '^web-'
    image: '^nginx:'
`,
		),
	)
	require.NoError(t, err)
	require.Equal(t, []string{"errors", "limited"}, patternNames(patterns))
	assert.Nil(t, patterns[0].Container)
	assert.True(t, patterns[1].Regex.MatchString("very slow"))
	assert.True(t, patterns[1].Container.MatchString("web-1"))
	assert.True(t, patterns[1].Image.MatchString("nginx:latest"))
}

func TestLoadPatterns_directoryLoadsOnlyYAMLFilesDirectlyInside(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "b.yaml", "patterns: [{name: b, regex: b}]")
	writeFile(t, dir, "a.yml", "patterns: [{name: a, regex: a}]")
	writeFile(t, dir, "empty.yml", "# Nothing here yet\n")
	writeFile(t, dir, "notes.txt", "not yaml: [")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "nested.yml"), 0o700))

	patterns, err := LoadPatterns(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, patternNames(patterns))
}

func TestLoadPatterns_duplicateNameAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	first := writeFile(t, dir, "a.yml", "patterns: [{name: errors, regex: a}]")
	second := writeFile(t, dir, "b.yml", "patterns: [{name: errors, regex: b}]")

	_, err := LoadPatterns(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), first)
	assert.Contains(t, err.Error(), second)
}

func TestLoadPatterns_invalid(t *testing.T) {
	tests := map[string]string{
		"no name":        "patterns: [{regex: a}]",
		"no regex":       "patterns: [{name: a}]",
		"bad regex":      "patterns: [{name: a, regex: '('}]",
		"bad limit":      "patterns: [{name: a, regex: a, container: '('}]",
		"unknown field":  "patterns: [{name: a, regex: a, unknown: b}]",
		"duplicate name": "patterns: [{name: a, regex: a}, {name: a, regex: b}]",
		"malformed YAML": "patterns: [",
	}
	for name, content := range tests {
		t.Run(
			name,
			func(t *testing.T) {
				_, err := LoadPatterns(writeFile(t, t.TempDir(), "patterns.yml", content))
				assert.Error(t, err)
			},
		)
	}
}

func TestLoadPatterns_missingPath(t *testing.T) {
	_, err := LoadPatterns(filepath.Join(t.TempDir(), "missing"))
	assert.Error(t, err)
}
