package architecture

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestArchitectureDecisionRecords(t *testing.T) {
	dir := filepath.Join(repositoryRoot(t), "docs", "adr", "records")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("missing decision records")
	}
	namePattern := regexp.MustCompile(`^([0-9]{4}-[0-9]{2}-[0-9]{2})-[a-z0-9]+(-[a-z0-9]+)+\.md$`)
	statusPattern := regexp.MustCompile(`^Superseded by \[[^\]]+\]\(([a-z0-9-]+\.md)\)$`)
	replacements := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		match := namePattern.FindStringSubmatch(name)
		if !entry.Type().IsRegular() || match == nil {
			t.Errorf("invalid ADR filename %s", name)
			continue
		}
		if _, err := time.Parse(time.DateOnly, match[1]); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		body := strings.ReplaceAll(string(data), "\r\n", "\n")
		header, rest, _ := strings.Cut(body, "\n## ")
		lines := strings.Split(header, "\n")
		if len(lines) < 3 || !strings.HasPrefix(strings.TrimSpace(lines[0]), "# ") || !strings.HasPrefix(lines[2], "Index: ") || strings.Count(body, "\nIndex:") != 1 {
			t.Errorf("%s: expected title and one index on line 3", name)
			continue
		}
		fields := strings.Split(strings.TrimPrefix(lines[2], "Index: "), " | ")
		if len(fields) != 3 || strings.TrimSpace(fields[1]) == "" || strings.TrimSpace(fields[2]) == "" {
			t.Errorf("%s: expected status, decision and search terms", name)
			continue
		}
		if fields[0] != "Accepted" {
			link := statusPattern.FindStringSubmatch(fields[0])
			if link == nil {
				t.Errorf("%s: invalid status %q", name, fields[0])
			} else {
				replacements[name] = link[1]
			}
		}
		for _, heading := range []string{"Context", "Decision", "Alternatives", "Consequences"} {
			var section string
			section, rest, _ = strings.Cut(rest, "\n## ")
			title, content, _ := strings.Cut(section, "\n")
			if title != heading || strings.TrimSpace(content) == "" {
				t.Errorf("%s: expected nonempty %s section", name, heading)
			}
		}
	}
	for name, next := range replacements {
		seen := map[string]bool{name: true}
		for next != "" {
			if seen[next] {
				t.Errorf("%s: circular replacement at %s", name, next)
				break
			}
			if _, err := os.Stat(filepath.Join(dir, next)); err != nil {
				t.Errorf("%s: %v", name, err)
				break
			}
			seen[next] = true
			next = replacements[next]
		}
	}
}
