package backup_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
)

func TestResolveExcludes(t *testing.T) {
	t.Run("expands known presets in order", func(t *testing.T) {
		got, err := backup.ResolveExcludes([]string{"tmp", "logs"}, nil)
		if err != nil {
			t.Fatalf("ResolveExcludes: %v", err)
		}
		want := append(slices.Clone(backup.ExcludePresets["tmp"]), backup.ExcludePresets["logs"]...)
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("appends custom patterns after presets", func(t *testing.T) {
		got, err := backup.ResolveExcludes(nil, []string{"/srv/secret/*", "*.tmp"})
		if err != nil {
			t.Fatalf("ResolveExcludes: %v", err)
		}
		want := []string{"/srv/secret/*", "*.tmp"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("dedupes keeping first occurrence", func(t *testing.T) {
		// "caches" and "tmp" share no patterns, but custom entries
		// may repeat preset patterns and each other.
		got, err := backup.ResolveExcludes(
			[]string{"tmp"},
			[]string{"/tmp/*", "/tmp/*", "*/tmp/*", "/extra/*"},
		)
		if err != nil {
			t.Fatalf("ResolveExcludes: %v", err)
		}
		want := []string{"/tmp/*", "/var/tmp/*", "*/tmp/*", "/extra/*"} // */tmp/* is custom here
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		if len(got) != len(backup.ExcludePresets["tmp"])+2 {
			t.Fatalf("dedupe failed: %v", got)
		}
	})

	t.Run("unknown preset is an error", func(t *testing.T) {
		for _, name := range []string{"nope", "TMP", "", "  "} {
			_, err := backup.ResolveExcludes([]string{name}, nil)
			if !errors.Is(err, backup.ErrUnknownPreset) {
				t.Fatalf("ResolveExcludes(%q) = %v, want ErrUnknownPreset", name, err)
			}
		}
	})

	t.Run("empty inputs", func(t *testing.T) {
		got, err := backup.ResolveExcludes(nil, nil)
		if err != nil {
			t.Fatalf("ResolveExcludes(nil, nil): %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("got %v, want empty", got)
		}
	})
}

func TestExcludePresetsWellFormed(t *testing.T) {
	want := []string{".git-objects", "caches", "docker-overlay", "logs",
		"lost+found", "node_modules", "thumbnails", "tmp"}
	got := make([]string, 0, len(backup.ExcludePresets))
	for name := range backup.ExcludePresets {
		got = append(got, name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("preset names = %v, want %v", got, want)
	}
	for name, patterns := range backup.ExcludePresets {
		if len(patterns) == 0 {
			t.Errorf("preset %q has no patterns", name)
		}
		seen := map[string]bool{}
		for _, p := range patterns {
			if p == "" {
				t.Errorf("preset %q has an empty pattern", name)
			}
			if seen[p] {
				t.Errorf("preset %q repeats pattern %q", name, p)
			}
			seen[p] = true
		}
	}
}

func TestValidateSources(t *testing.T) {
	t.Run("rejects invalid paths", func(t *testing.T) {
		cases := []struct {
			name  string
			paths []string
		}{
			{"empty string", []string{""}},
			{"blank string", []string{"   "}},
			{"relative path", []string{"data"}},
			{"relative nested", []string{"/srv", "data/cache"}},
			{"newline in path", []string{"/srv/data\n/etc"}},
			{"NUL in path", []string{"/srv/data\x00/etc"}},
			{"valid then invalid", []string{"/srv/data", "relative"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clean, warnings, err := backup.ValidateSources(tc.paths)
				if err == nil {
					t.Fatalf("ValidateSources(%q) = (%v, %v), want error", tc.paths, clean, warnings)
				}
				if clean != nil || warnings != nil {
					t.Fatalf("error case returned results: (%v, %v)", clean, warnings)
				}
			})
		}
	})

	t.Run("cleans and dedupes", func(t *testing.T) {
		clean, warnings, err := backup.ValidateSources([]string{
			"/srv/data/", "/srv/./data", "/srv/data//x/..", "/etc",
		})
		if err != nil {
			t.Fatalf("ValidateSources: %v", err)
		}
		want := []string{"/srv/data", "/etc"}
		if !slices.Equal(clean, want) {
			t.Fatalf("clean = %v, want %v", clean, want)
		}
		if len(warnings) != 2 {
			t.Fatalf("warnings = %v, want 2 duplicates", warnings)
		}
		for _, w := range warnings {
			if !strings.Contains(w, "duplicate") {
				t.Fatalf("warning %q is not about a duplicate", w)
			}
		}
	})

	t.Run("warns about nesting in both orders", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			paths []string
		}{
			{"parent first", []string{"/srv/data", "/srv/data/cache"}},
			{"child first", []string{"/srv/data/cache", "/srv/data"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clean, warnings, err := backup.ValidateSources(tc.paths)
				if err != nil {
					t.Fatalf("ValidateSources: %v", err)
				}
				if len(clean) != 2 {
					t.Fatalf("clean = %v, want both paths kept", clean)
				}
				if len(warnings) != 1 {
					t.Fatalf("warnings = %v, want 1 nesting warning", warnings)
				}
				if !strings.Contains(warnings[0], "nested inside") {
					t.Fatalf("warning %q is not about nesting", warnings[0])
				}
			})
		}
	})

	t.Run("sibling paths are not nested", func(t *testing.T) {
		clean, warnings, err := backup.ValidateSources([]string{"/srv/data", "/srv/database"})
		if err != nil {
			t.Fatalf("ValidateSources: %v", err)
		}
		if len(clean) != 2 || len(warnings) != 0 {
			t.Fatalf("clean = %v, warnings = %v, want no warnings", clean, warnings)
		}
	})

	t.Run("root source", func(t *testing.T) {
		clean, warnings, err := backup.ValidateSources([]string{"/", "/srv"})
		if err != nil {
			t.Fatalf("ValidateSources: %v", err)
		}
		if len(clean) != 2 {
			t.Fatalf("clean = %v", clean)
		}
		if len(warnings) != 1 {
			t.Fatalf("warnings = %v, want root nesting warning", warnings)
		}
	})

	t.Run("empty input", func(t *testing.T) {
		clean, warnings, err := backup.ValidateSources(nil)
		if err != nil {
			t.Fatalf("ValidateSources(nil): %v", err)
		}
		if len(clean) != 0 || len(warnings) != 0 {
			t.Fatalf("got (%v, %v), want empty", clean, warnings)
		}
	})
}
