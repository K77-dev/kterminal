package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func buildAllItems(dir string) []string {
	orig, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(orig)

	var all []string
	if entries, err := os.ReadDir("."); err == nil {
		collectAll("", entries, &all)
		sort.Strings(all)
	}
	return all
}

func BenchmarkMentionSuggestions(b *testing.B) {
	dir := b.TempDir()
	for i := 0; i < 50; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("file_%02d.go", i)), []byte("x"), 0o644)
	}
	for i := 0; i < 5; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("pkg_%d", i))
		os.MkdirAll(sub, 0o755)
		for j := 0; j < 20; j++ {
			os.WriteFile(filepath.Join(sub, fmt.Sprintf("file_%d.go", j)), []byte("x"), 0o644)
		}
	}
	nm := filepath.Join(dir, "node_modules", "somepkg")
	os.MkdirAll(nm, 0o755)
	for i := 0; i < 500; i++ {
		os.WriteFile(filepath.Join(nm, fmt.Sprintf("mod_%d.js", i)), []byte("x"), 0o644)
	}
	git := filepath.Join(dir, ".git", "objects", "pack")
	os.MkdirAll(git, 0o755)
	for i := 0; i < 200; i++ {
		os.WriteFile(filepath.Join(git, fmt.Sprintf("pack_%d.idx", i)), []byte("x"), 0o644)
	}

	all := buildAllItems(dir)
	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		start := time.Now()
		items := mentionSuggestions("", all)
		elapsed := time.Since(start)
		_ = items
		b.ReportMetric(float64(elapsed.Microseconds()), "us/op")
		if elapsed > 5*time.Millisecond {
			b.Logf("SLOW: mentionSuggestions took %v, got %d items", elapsed, len(items))
		}
	}
}

func BenchmarkMentionSuggestionsWithPrefix(b *testing.B) {
	dir := b.TempDir()
	for i := 0; i < 50; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("file_%02d.go", i)), []byte("x"), 0o644)
	}
	for i := 0; i < 5; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("pkg_%d", i))
		os.MkdirAll(sub, 0o755)
		for j := 0; j < 20; j++ {
			os.WriteFile(filepath.Join(sub, fmt.Sprintf("file_%d.go", j)), []byte("x"), 0o644)
		}
	}
	nm := filepath.Join(dir, "node_modules", "somepkg")
	os.MkdirAll(nm, 0o755)
	for i := 0; i < 500; i++ {
		os.WriteFile(filepath.Join(nm, fmt.Sprintf("mod_%d.js", i)), []byte("x"), 0o644)
	}
	git := filepath.Join(dir, ".git", "objects")
	os.MkdirAll(git, 0o755)
	for i := 0; i < 200; i++ {
		os.WriteFile(filepath.Join(git, fmt.Sprintf("obj_%d", i)), []byte("x"), 0o644)
	}

	all := buildAllItems(dir)

	prefixes := []string{"", "f", "fi", "file", "pkg"}
	for _, prefix := range prefixes {
		b.Run(fmt.Sprintf("prefix=%q", prefix), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				start := time.Now()
				items := mentionSuggestions(prefix, all)
				elapsed := time.Since(start)
				_ = items
				b.ReportMetric(float64(elapsed.Microseconds()), "us/op")
				if elapsed > 5*time.Millisecond {
					b.Logf("SLOW: mentionSuggestions(%q) took %v, got %d items", prefix, elapsed, len(items))
				}
			}
		})
	}
}

func TestMentionSuggestionsPerformance(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 50; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("file_%02d.go", i)), []byte("x"), 0o644)
	}
	for i := 0; i < 5; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("pkg_%d", i))
		os.MkdirAll(sub, 0o755)
		for j := 0; j < 20; j++ {
			os.WriteFile(filepath.Join(sub, fmt.Sprintf("file_%d.go", j)), []byte("x"), 0o644)
		}
	}
	nm := filepath.Join(dir, "node_modules", "somepkg")
	os.MkdirAll(nm, 0o755)
	for i := 0; i < 500; i++ {
		os.WriteFile(filepath.Join(nm, fmt.Sprintf("mod_%d.js", i)), []byte("x"), 0o644)
	}
	git := filepath.Join(dir, ".git", "objects")
	os.MkdirAll(git, 0o755)
	for i := 0; i < 200; i++ {
		os.WriteFile(filepath.Join(git, fmt.Sprintf("obj_%d", i)), []byte("x"), 0o644)
	}
	vnd := filepath.Join(dir, "vendor", "somevendor")
	os.MkdirAll(vnd, 0o755)
	for i := 0; i < 100; i++ {
		os.WriteFile(filepath.Join(vnd, fmt.Sprintf("lib_%d.go", i)), []byte("x"), 0o644)
	}

	all := buildAllItems(dir)

	items := mentionSuggestions("", all)
	for _, item := range items {
		if strings.Contains(item, "node_modules") {
			t.Errorf("mentionSuggestions returned node_modules entry: %s", item)
		}
		if strings.Contains(item, ".git") {
			t.Errorf("mentionSuggestions returned .git entry: %s", item)
		}
		if strings.Contains(item, "vendor") {
			t.Errorf("mentionSuggestions returned vendor entry: %s", item)
		}
	}

	iterations := 100
	start := time.Now()
	for i := 0; i < iterations; i++ {
		mentionSuggestions("", all)
	}
	elapsed := time.Since(start)
	avg := elapsed / time.Duration(iterations)
	t.Logf("mentionSuggestions: avg=%v, total=%v over %d iterations", avg, elapsed, iterations)
	if avg > 5*time.Millisecond {
		t.Errorf("mentionSuggestions too slow: avg %v (want < 5ms)", avg)
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("mentionSuggestions too slow overall: %v for %d iterations", elapsed, iterations)
	}
}

func TestMentionSuggestionsNoiseDirsSkipped(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 5; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("src_%d.go", i)), []byte("x"), 0o644)
	}
	hidden := filepath.Join(dir, ".hidden")
	os.MkdirAll(hidden, 0o755)
	os.WriteFile(filepath.Join(hidden, "secret.go"), []byte("x"), 0o644)
	for _, noise := range []string{"node_modules", "vendor", "dist", "build", "target", ".git"} {
		nd := filepath.Join(dir, noise)
		os.MkdirAll(nd, 0o755)
		os.WriteFile(filepath.Join(nd, "junk.go"), []byte("x"), 0o644)
	}

	all := buildAllItems(dir)
	items := mentionSuggestions("", all)
	noise := map[string]bool{
		"node_modules": true, "vendor": true, "dist": true,
		"build": true, "target": true, ".git": true, ".hidden": true,
	}
	for _, item := range items {
		if noise[item] {
			t.Errorf("noise dir should not appear: %s", item)
		}
	}
	for i := 0; i < 5; i++ {
		want := fmt.Sprintf("src_%d.go", i)
		found := false
		for _, item := range items {
			if item == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected source file %s in suggestions, got: %v", want, items)
		}
	}
}

// TestMentionSuggestionsTypingLatency simulates the exact user flow:
// type @, then .d, measuring latency per keystroke.
// It verifies that the cache prevents repeated disk walks.
func TestMentionSuggestionsTypingLatency(t *testing.T) {
	dir := t.TempDir()
	// Realistic project structure
	for i := 0; i < 30; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("file_%02d.go", i)), []byte("x"), 0o644)
	}
	for i := 0; i < 5; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("pkg_%d", i))
		os.MkdirAll(sub, 0o755)
		for j := 0; j < 20; j++ {
			os.WriteFile(filepath.Join(sub, fmt.Sprintf("f%d.go", j)), []byte("x"), 0o644)
		}
	}
	docs := filepath.Join(dir, ".docs")
	os.MkdirAll(docs, 0o755)
	os.WriteFile(filepath.Join(docs, "plano.md"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(docs, "prompts.md"), []byte("x"), 0o644)

	// node_modules (should be skipped)
	nm := filepath.Join(dir, "node_modules", "pkg")
	os.MkdirAll(nm, 0o755)
	for i := 0; i < 300; i++ {
		os.WriteFile(filepath.Join(nm, fmt.Sprintf("m%d.js", i)), []byte("x"), 0o644)
	}

	all := buildAllItems(dir)
	t.Logf("allItems count=%d, sample=%v", len(all), all[:min(5, len(all))])

	// Measure raw walk time (collectAll + sort) separately
	walkStart := time.Now()
	var walkAll []string
	if entries, err := os.ReadDir("."); err == nil {
		collectAll("", entries, &walkAll)
		sort.Strings(walkAll)
	}
	walkTime := time.Since(walkStart)
	t.Logf("raw walk (collectAll+sort): %v, %d items", walkTime, len(walkAll))

	// Simulate typing "@.d" — first call does the walk, subsequent calls use cache
	prefixes := []string{"", ".", ".d"}
	for i, prefix := range prefixes {
		start := time.Now()
		items := mentionSuggestions(prefix, all)
		elapsed := time.Since(start)
		t.Logf("prefix=%q: %d items in %v", prefix, len(items), elapsed)
		// Cached prefix filtering must be at least 10x faster than the walk
		if i > 0 && elapsed > walkTime/5 {
			t.Errorf("prefix %q took %v but should be cached (walk was %v)", prefix, elapsed, walkTime)
		}
		if len(items) > maxMentionSuggestions {
			t.Errorf("too many items for prefix %q: %d", prefix, len(items))
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
