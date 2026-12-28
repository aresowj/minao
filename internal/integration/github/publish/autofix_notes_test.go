package publish

import (
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func TestAutoFixNotesSanitizesChangedFiles(t *testing.T) {
	outcome := &review.FixOutcome{
		Status:     review.FixStatusFailedVerification,
		ReasonCode: "protected_path",
		ChangedFiles: []string{
			"safe/path.go",
			"evil\rcr.go",
			"line\nbreak.go",
			"tick`span.go",
			"ctrl\x00\x1b[31mred.go",
			"**bold** [x](y).go",
		},
	}
	notes := AutoFixNotes(outcome)
	if len(notes) != 2 {
		t.Fatalf("notes = %q, want summary and files lines", notes)
	}
	filesNote := notes[1]
	if !strings.HasPrefix(filesNote, "- **Auto-Fix Files:** ") {
		t.Fatalf("files note = %q", filesNote)
	}
	for _, bad := range []string{"\r", "\n", "[x]", "\x00", "\x1b"} {
		if strings.Contains(filesNote, bad) {
			t.Fatalf("files note retained unsafe %q: %q", bad, filesNote)
		}
	}
	parts := strings.Split(strings.TrimPrefix(filesNote, "- **Auto-Fix Files:** "), "`")
	if len(parts) != 13 || parts[12] != "" {
		t.Fatalf("files note = %q, want 6 sanitized code spans", filesNote)
	}
	for i := 1; i < len(parts)-1; i += 2 {
		file := parts[i]
		if file == "" {
			t.Fatalf("empty sanitized path in %q", filesNote)
		}
		for _, r := range file {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
				r == '.' || r == '_' || r == '-' || r == '/' {
				continue
			}
			t.Fatalf("sanitized path %q contains unsafe rune %q", file, r)
		}
	}
}
