package backup

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// ErrUnknownPreset marks a backup plan that references an exclude
// preset Hermes does not define.
var ErrUnknownPreset = errors.New("backup: unknown exclude preset")

// ExcludePresets maps the name of a built-in exclude preset to the
// restic-style exclude patterns it expands to. The names are generic;
// the patterns are handed to restic verbatim as --exclude arguments.
var ExcludePresets = map[string][]string{
	".git-objects":   {".git/objects", "*/.git/objects/*"},
	"caches":         {".cache/*", "*/.cache/*", "*/Cache/*"},
	"docker-overlay": {"/var/lib/docker/overlay/*", "/var/lib/docker/overlay2/*"},
	"logs":           {"*.log", "*/logs/*"},
	"lost+found":     {"lost+found", "*/lost+found/*"},
	"node_modules":   {"node_modules", "*/node_modules/*"},
	"thumbnails":     {".thumbnails/*", "*/.thumbnails/*", "*/Thumbnails/*"},
	"tmp":            {"/tmp/*", "/var/tmp/*"},
}

// ResolveExcludes expands the named presets and appends the custom
// patterns, returning the result deduplicated while keeping the
// order of first occurrence. An unknown preset name yields
// ErrUnknownPreset.
func ResolveExcludes(presets, custom []string) ([]string, error) {
	out := make([]string, 0, len(presets)+len(custom))
	seen := make(map[string]bool)
	add := func(pattern string) {
		if seen[pattern] {
			return
		}
		seen[pattern] = true
		out = append(out, pattern)
	}
	for _, name := range presets {
		patterns, ok := ExcludePresets[name]
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnknownPreset, name)
		}
		for _, pattern := range patterns {
			add(pattern)
		}
	}
	for _, pattern := range custom {
		add(pattern)
	}
	return out, nil
}

// includeStaging returns excludes followed by a negated pattern for the
// staging directory, so that no preset or custom pattern drops a
// pre-step dump: restic lets the last matching pattern win.
func includeStaging(excludes []string, stagingDir string) []string {
	if stagingDir == "" || len(excludes) == 0 {
		return excludes
	}
	return append(excludes, "!"+globEscaper.Replace(stagingDir))
}

// ValidateSources checks backup source paths. Every path must be
// non-blank, absolute and free of newlines and NUL bytes. The
// returned slice holds the filepath.Clean'd paths with exact
// duplicates dropped. Duplicates and sources nested inside another
// source are not errors: they are reported as warnings so callers
// can surface them to the user.
func ValidateSources(paths []string) (clean []string, warnings []string, err error) {
	clean = make([]string, 0, len(paths))
	seen := make(map[string]bool)
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			return nil, nil, errors.New("backup: source path is empty")
		}
		if strings.ContainsAny(p, "\n\x00") {
			return nil, nil, fmt.Errorf("backup: source path %q contains a newline or NUL byte", p)
		}
		if !filepath.IsAbs(p) {
			return nil, nil, fmt.Errorf("backup: source %q is not an absolute path", p)
		}
		c := filepath.Clean(p)
		if seen[c] {
			warnings = append(warnings, fmt.Sprintf("backup: duplicate source %q", c))
			continue
		}
		seen[c] = true
		clean = append(clean, c)
	}
	for i, child := range clean {
		for j, parent := range clean {
			if i == j {
				continue
			}
			if isNestedSource(parent, child) {
				warnings = append(warnings,
					fmt.Sprintf("backup: source %q is nested inside %q", child, parent))
				break
			}
		}
	}
	return clean, warnings, nil
}

// isNestedSource reports whether child lies inside parent. Both must
// be cleaned paths; exact equality is not nesting.
func isNestedSource(parent, child string) bool {
	if parent == child {
		return false
	}
	prefix := parent
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(child, prefix)
}
