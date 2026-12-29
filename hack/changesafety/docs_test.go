package changesafety

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// harmful is a ceph command in a document that can take data away, stop I/O, move data or widen a key: it needs a
// warning before it (checks/README.md: "with a warning before each step that can harm").
var harmful = regexp.MustCompile(`ceph\s+(osd\s+(out|in|purge|destroy|lost|rm\b|rm-pg-upmap|reweight|set\b|set-[a-z]+-ratio|pool\s+(set|delete|rm)|crush\s+(rm|move|reweight|set|add|rule\s+(create|rm))|down|pause|safe-to-destroy\s+\S+\s*&&)|pg\s+(repair|\S+\s+mark_unfound_lost|force-)|config\s+set|auth\s+(get-or-create|caps|add|del)|tell|daemon|orch\s+(osd\s+rm|host\s+rm|daemon\s+rm)|.*--yes-i-really-mean-it)`)

// warning is the line that warns.
var warning = regexp.MustCompile(`^\s*>\s*\*\*Warning:\*\*`)

func documents(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "docs", "checks", "*.md"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no documents: %v", err)
	}
	return append(files, filepath.Join("..", "..", "README.md"), filepath.Join("..", "..", "checks", "README.md"))
}

// Every harmful command stands after a warning in its own section, or in the warning itself.
func TestEveryHarmfulCommandHasAWarningBeforeIt(t *testing.T) {
	seen := 0
	for _, file := range documents(t) {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		warned := false
		fence := false
		for i, line := range strings.Split(string(raw), "\n") {
			switch {
			case strings.HasPrefix(line, "```"):
				fence = !fence
			case !fence && strings.HasPrefix(line, "#"):
				// A new section: a warning above an earlier heading does not cover it.
				warned = false
			case warning.MatchString(line):
				warned = true
			}
			if harmful.MatchString(line) {
				seen++
				if !warned {
					t.Errorf("%s:%d: a harmful command without a warning before it: %s", filepath.Base(file), i+1, strings.TrimSpace(line))
				}
			}
		}
	}
	if seen == 0 {
		t.Fatal("no harmful command found: the pattern is broken")
	}
}
