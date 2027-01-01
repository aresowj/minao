package git

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func TestDiffCommitsCollectsBoundedUnitsCoverageAndExclusions(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	c1 := repo.commit(map[string]string{
		"src/a.go":          "package a\n",
		"src/b.go":          "package b\n",
		"old name.txt":      "old\n",
		"package-lock.json": "{}\n",
	}, "base")
	// Two disjoint hunks in one file plus another file and an excluded lockfile.
	repo.writeFile("src/a.go", "package a\n"+strings.Repeat("line\n", 30)+"changed\n")
	repo.writeFile("src/b.go", "package b\nchanged\n")
	repo.run("mv", "old name.txt", "new name.txt")
	repo.writeFile("package-lock.json", "{\"v\":2}\n")
	c2 := repo.commit(nil, "change")

	changes, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{})
	if err != nil {
		t.Fatalf("DiffCommits: %v", err)
	}
	if changes.Coverage == nil {
		t.Fatal("missing coverage")
	}
	if changes.Coverage.Selected != 3 || changes.Coverage.Excluded != 1 || changes.Coverage.Truncated != 0 || changes.Coverage.Failed != 0 {
		t.Fatalf("coverage = %+v", changes.Coverage)
	}
	if len(changes.Units) == 0 {
		t.Fatal("missing structured units")
	}
	filesSeen := map[string]bool{}
	for _, unit := range changes.Units {
		if unit.Path == "" || unit.Text == "" || unit.SourceLabel != "git:diff" {
			t.Fatalf("invalid unit: %+v", unit)
		}
		if unit.Truncated {
			t.Fatalf("small diff unit unexpectedly truncated: %+v", unit)
		}
		if !strings.Contains(unit.Text, "diff --git ") {
			t.Fatalf("unit lost patch header: %q", unit.Text)
		}
		filesSeen[unit.Path] = true
	}
	for _, path := range []string{"src/a.go", "src/b.go", "new name.txt"} {
		if !filesSeen[path] {
			t.Fatalf("missing units for %q: %+v", path, changes.Units)
		}
	}
	if changes.Diff == "" || !strings.Contains(changes.Diff, "+changed") {
		t.Fatalf("legacy small diff missing: %q", changes.Diff)
	}
	// Text/Coverage flow through LocalSource.Collect.
	source, err := NewLocalSource(LocalOptions{RepoDir: repo.dir, Mode: LocalBranch, Base: c1, Head: c2})
	if err != nil {
		t.Fatal(err)
	}
	collected, err := source.Collect(ctx, review.ReviewRequest{ID: "r", Subject: "s", Instructions: "i"})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(collected.Units) != len(changes.Units) || collected.Coverage == nil || collected.Coverage.Selected != 3 {
		t.Fatalf("collect units/coverage = %d %+v", len(collected.Units), collected.Coverage)
	}
}

func TestDiffHunkAndTotalPatchCapsAreBoundedAndReported(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	c1 := repo.commit(map[string]string{"big.txt": "start\n"}, "base")
	repo.writeFile("big.txt", "start\n"+strings.Repeat("abcdefghijklmnopqrstuvwxyz0123456789\n", 400))
	c2 := repo.commit(nil, "big change")

	changes, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{
		MaxHunkBytes:       256,
		MaxLegacyDiffBytes: 512,
		MaxTotalPatchBytes: 4096,
		MaxFiles:           10,
	})
	if err != nil {
		t.Fatalf("DiffCommits: %v", err)
	}
	if changes.Coverage == nil || changes.Coverage.Selected != 1 || changes.Coverage.Truncated == 0 {
		t.Fatalf("coverage = %+v", changes.Coverage)
	}
	if changes.Diff != "" {
		t.Fatalf("large diff should omit legacy patch string, got %d bytes", len(changes.Diff))
	}
	if len(changes.Limitations) == 0 {
		t.Fatal("missing truncation limitation")
	}
	total := 0
	truncated := false
	for _, unit := range changes.Units {
		total += len(unit.Text)
		if len(unit.Text) > 1024 {
			t.Fatalf("unit text not bounded: %d bytes", len(unit.Text))
		}
		if unit.Truncated {
			truncated = true
		}
	}
	if !truncated {
		t.Fatal("expected truncated unit marker")
	}
	if total > 4096+2048 {
		t.Fatalf("collected unit bytes %d exceeded bounded budget", total)
	}
}

func TestDiffMaxFilesAndOmittedFilesBecomeCoverageGaps(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	c1 := repo.commit(map[string]string{"a.txt": "a\n", "b.txt": "b\n", "c.txt": "c\n", "d.txt": "d\n"}, "base")
	repo.writeFile("a.txt", "a2\n")
	repo.writeFile("b.txt", "b2\n")
	repo.writeFile("c.txt", "c2\n")
	repo.writeFile("d.txt", "d2\n")
	c2 := repo.commit(nil, "four")

	changes, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{MaxFiles: 2})
	if err != nil {
		t.Fatalf("DiffCommits: %v", err)
	}
	if changes.Coverage == nil || changes.Coverage.Selected != 4 || changes.Coverage.Truncated != 2 {
		t.Fatalf("coverage = %+v", changes.Coverage)
	}
	if len(changes.Files) != 2 {
		t.Fatalf("Files = %v, want capped 2", changes.Files)
	}
	if len(changes.Limitations) == 0 || !strings.Contains(strings.Join(changes.Limitations, " "), "capped") {
		t.Fatalf("limitations = %v", changes.Limitations)
	}
}

func TestDiffTotalPatchBudgetOmitsRemainingFilesDeterministically(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	files := map[string]string{"a.txt": "a\n", "b.txt": "b\n", "c.txt": "c\n", "d.txt": "d\n"}
	c1 := repo.commit(files, "base")
	for name := range files {
		repo.writeFile(name, name+" changed "+strings.Repeat("x", 200)+"\n")
	}
	c2 := repo.commit(nil, "changed")

	changes, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{MaxTotalPatchBytes: 300, MaxHunkBytes: 200})
	if err != nil {
		t.Fatalf("DiffCommits: %v", err)
	}
	if changes.Coverage == nil || changes.Coverage.Selected != 4 || changes.Coverage.Truncated == 0 || changes.Coverage.Truncated > 4 {
		t.Fatalf("coverage = %+v", changes.Coverage)
	}
	if len(changes.Units) == 0 {
		t.Fatal("expected partial units before the cap")
	}
	for _, unit := range changes.Units {
		if len(unit.Text) > 1500 {
			t.Fatalf("unit exceeded bounded size: %d", len(unit.Text))
		}
	}
	// Repeat collection and verify deterministic unit ordering/content.
	again, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{MaxTotalPatchBytes: 300, MaxHunkBytes: 200})
	if err != nil {
		t.Fatalf("second DiffCommits: %v", err)
	}
	if len(again.Units) != len(changes.Units) || len(again.Units) == 0 {
		t.Fatalf("non-deterministic units: %d vs %d", len(changes.Units), len(again.Units))
	}
	for i := range changes.Units {
		if changes.Units[i].ID != again.Units[i].ID || changes.Units[i].Text != again.Units[i].Text {
			t.Fatalf("unit %d not deterministic", i)
		}
	}
}

func TestDiffOptionsRejectNegativeBounds(t *testing.T) {
	repo := newTestRepo(t)
	for _, opts := range []DiffOptions{
		{MaxFiles: -1}, {MaxTotalPatchBytes: -1}, {MaxHunkBytes: -1}, {MaxLegacyDiffBytes: -1},
	} {
		if _, err := NewScopeResolver(repo.dir, opts); review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("NewScopeResolver(%+v) err=%v, want invalid_request", opts, err)
		}
	}
}

func TestLargeHunkIsSplitIntoBoundedSegmentsWithoutCoverageGap(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	c1 := repo.commit(map[string]string{"big.txt": "base\n"}, "base")
	var changed strings.Builder
	changed.WriteString("base\n")
	for i := 0; i < 400; i++ {
		changed.WriteString("line-")
		changed.WriteString(strings.Repeat("x", 20))
		changed.WriteString("-")
		changed.WriteString(strings.Repeat("y", 1))
		changed.WriteString("\n")
	}
	repo.writeFile("big.txt", changed.String())
	c2 := repo.commit(nil, "large hunk")

	changes, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{MaxHunkBytes: 512, MaxLegacyDiffBytes: 256})
	if err != nil {
		t.Fatalf("DiffCommits: %v", err)
	}
	if changes.Coverage == nil || changes.Coverage.Selected != 1 || changes.Coverage.Truncated != 0 {
		t.Fatalf("coverage = %+v limitations=%v", changes.Coverage, changes.Limitations)
	}
	if len(changes.Units) < 2 {
		t.Fatalf("expected hunk split into multiple units, got %d", len(changes.Units))
	}
	combined := ""
	for i, unit := range changes.Units {
		if unit.Truncated {
			t.Fatalf("split segment %d unexpectedly truncated", i)
		}
		if len(unit.Text) > 1024 {
			t.Fatalf("segment text too large: %d", len(unit.Text))
		}
		if !strings.Contains(unit.Text, "diff --git a/big.txt b/big.txt") {
			t.Fatalf("segment %d lost header: %q", i, unit.Text)
		}
		if !strings.Contains(unit.Text, "@@") {
			t.Fatalf("segment %d lost hunk header: %q", i, unit.Text)
		}
		combined += unit.Text
	}
	if strings.Count(combined, "+line-") != 400 {
		t.Fatalf("split segments lost changed lines: found %d", strings.Count(combined, "+line-"))
	}
}

func TestLargeHunkContinuationAdjustsLineCoordinates(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	c1 := repo.commit(map[string]string{"big.txt": "base\n"}, "base")
	var changed strings.Builder
	changed.WriteString("base\n")
	for i := 0; i < 120; i++ {
		changed.WriteString(fmt.Sprintf("add-%03d %s\n", i, strings.Repeat("x", 12)))
	}
	repo.writeFile("big.txt", changed.String())
	c2 := repo.commit(nil, "large hunk")

	changes, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{MaxHunkBytes: 400, MaxLegacyDiffBytes: 256})
	if err != nil {
		t.Fatalf("DiffCommits: %v", err)
	}
	if len(changes.Units) < 3 {
		t.Fatalf("expected split hunk segments, got %d", len(changes.Units))
	}
	seenAdds := map[string]bool{}
	newCursor, oldCursor := 1, 1
	for i, unit := range changes.Units {
		if unit.Truncated {
			t.Fatalf("segment %d unexpectedly truncated: %q", i, unit.Text)
		}
		lines := strings.Split(unit.Text, "\n")
		headerLine := ""
		headerIdx := -1
		for idx, line := range lines {
			if strings.HasPrefix(line, "@@ ") {
				headerLine = line
				headerIdx = idx
				break
			}
		}
		if headerIdx < 0 {
			t.Fatalf("segment %d missing hunk header: %q", i, unit.Text)
		}
		oldStart, oldCount, newStart, newCount, ok := parseTestHunkHeader(headerLine)
		if !ok {
			t.Fatalf("segment %d invalid header %q", i, headerLine)
		}
		wantOldStart := oldCursor
		if oldCount == 0 {
			wantOldStart = oldCursor - 1
			if wantOldStart < 0 {
				wantOldStart = 0
			}
		}
		wantNewStart := newCursor
		if newCount == 0 {
			wantNewStart = newCursor - 1
			if wantNewStart < 0 {
				wantNewStart = 0
			}
		}
		if oldStart != wantOldStart || newStart != wantNewStart {
			t.Fatalf("segment %d starts old=%d new=%d, want old=%d new=%d (header %q)", i, oldStart, newStart, wantOldStart, wantNewStart, headerLine)
		}
		gotOld, gotNew := 0, 0
		for _, line := range lines[headerIdx+1:] {
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, `\`) {
				continue
			}
			switch {
			case strings.HasPrefix(line, "+"):
				gotNew++
			case strings.HasPrefix(line, "-"):
				gotOld++
			default:
				gotOld++
				gotNew++
			}
			if strings.HasPrefix(line, "+add-") {
				seenAdds[strings.TrimPrefix(line, "+")] = true
			}
		}
		if gotOld != oldCount || gotNew != newCount {
			t.Fatalf("segment %d header counts old=%d new=%d, body counts old=%d new=%d (header %q)", i, oldCount, newCount, gotOld, gotNew, headerLine)
		}
		oldCursor += oldCount
		newCursor += newCount
	}
	if oldCursor != 2 || newCursor != 122 {
		t.Fatalf("final cursor old=%d new=%d, want 2/122", oldCursor, newCursor)
	}
	if len(seenAdds) != 120 {
		t.Fatalf("split segments lost additions: got %d, want 120", len(seenAdds))
	}
}

func parseTestHunkHeader(line string) (oldStart, oldCount, newStart, newCount int, ok bool) {
	rest := strings.TrimPrefix(line, "@@ ")
	end := strings.Index(rest, " @@")
	if !strings.HasPrefix(line, "@@ ") || end < 0 {
		return 0, 0, 0, 0, false
	}
	fields := strings.Fields(rest[:end])
	if len(fields) != 2 {
		return 0, 0, 0, 0, false
	}
	parseRange := func(value string) (int, int, bool) {
		value = strings.TrimPrefix(value, "-")
		value = strings.TrimPrefix(value, "+")
		parts := strings.SplitN(value, ",", 2)
		start, err := strconv.Atoi(parts[0])
		if err != nil {
			return 0, 0, false
		}
		count := 1
		if len(parts) == 2 {
			count, err = strconv.Atoi(parts[1])
			if err != nil {
				return 0, 0, false
			}
		}
		return start, count, true
	}
	oldStart, oldCount, ok = parseRange(fields[0])
	if !ok {
		return 0, 0, 0, 0, false
	}
	newStart, newCount, ok = parseRange(fields[1])
	return oldStart, oldCount, newStart, newCount, ok
}

func TestDiffStoredUnitsStayWithinTotalPatchBudget(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	longDir := strings.Repeat("d", 30) + "/" + strings.Repeat("e", 30)
	path := longDir + "/" + strings.Repeat("f", 24) + ".txt"
	var base strings.Builder
	for i := 0; i < 80; i++ {
		base.WriteString(fmt.Sprintf("line-%03d %s\n", i, strings.Repeat("a", 20)))
	}
	c1 := repo.commit(map[string]string{path: base.String()}, "base")
	changed := base.String()
	for i := 0; i < 80; i += 8 {
		changed = strings.Replace(changed, fmt.Sprintf("line-%03d ", i), fmt.Sprintf("chg-%03d ", i), 1)
	}
	repo.writeFile(path, changed)
	c2 := repo.commit(nil, "many hunks")

	generousOpts := DiffOptions{
		MaxHunkBytes:       2048,
		MaxTotalPatchBytes: 1 << 20,
		MaxLegacyDiffBytes: 1 << 20,
	}
	generous, err := DiffCommits(ctx, repo.dir, c1, c2, generousOpts)
	if err != nil {
		t.Fatalf("diff generous: %v", err)
	}
	rawLen := int64(len(generous.Diff))
	storedLen := int64(0)
	for _, unit := range generous.Units {
		storedLen += int64(len(unit.Text))
	}
	if len(generous.Units) < 3 || storedLen <= rawLen {
		t.Fatalf("fixture must expand stored units: units=%d raw=%d stored=%d", len(generous.Units), rawLen, storedLen)
	}
	budget := rawLen + (storedLen-rawLen)/2
	if budget <= rawLen || budget >= storedLen {
		t.Fatalf("invalid test budget %d between raw %d and stored %d", budget, rawLen, storedLen)
	}
	changes, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{
		MaxHunkBytes:       2048,
		MaxTotalPatchBytes: budget,
		MaxLegacyDiffBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("DiffCommits: %v", err)
	}
	total := int64(0)
	for _, unit := range changes.Units {
		total += int64(len(unit.Text))
	}
	if total > budget {
		t.Fatalf("stored unit text %d exceeds total patch budget %d", total, budget)
	}
	if len(changes.Units) >= len(generous.Units) {
		t.Fatalf("expected stored budget to drop hunks: got %d of %d", len(changes.Units), len(generous.Units))
	}
	if len(changes.Diff) == 0 || int64(len(changes.Diff)) > budget {
		t.Fatalf("raw diff length %d should be bounded but present under budget %d", len(changes.Diff), budget)
	}
	if changes.Coverage == nil || changes.Coverage.Truncated == 0 {
		t.Fatalf("coverage = %+v", changes.Coverage)
	}
	if len(changes.Limitations) == 0 || !strings.Contains(strings.Join(changes.Limitations, " "), "patch limit") {
		t.Fatalf("limitations = %v", changes.Limitations)
	}
}

func TestLargeDeletionHunkContinuationUsesZeroCountNewPosition(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	var base strings.Builder
	base.WriteString("base\n")
	for i := 0; i < 120; i++ {
		base.WriteString(fmt.Sprintf("del-%03d %s\n", i, strings.Repeat("x", 12)))
	}
	c1 := repo.commit(map[string]string{"big.txt": base.String()}, "base")
	repo.writeFile("big.txt", "base\n")
	c2 := repo.commit(nil, "large deletion")

	changes, err := DiffCommits(ctx, repo.dir, c1, c2, DiffOptions{MaxHunkBytes: 400, MaxLegacyDiffBytes: 256})
	if err != nil {
		t.Fatalf("DiffCommits: %v", err)
	}
	if len(changes.Units) < 3 {
		t.Fatalf("expected split deletion segments, got %d", len(changes.Units))
	}
	seenDeleted := map[string]bool{}
	oldCursor, newCursor := 1, 1
	sawZeroNew := false
	for i, unit := range changes.Units {
		if unit.Truncated {
			t.Fatalf("segment %d unexpectedly truncated: %q", i, unit.Text)
		}
		lines := strings.Split(unit.Text, "\n")
		headerLine := ""
		headerIdx := -1
		for idx, line := range lines {
			if strings.HasPrefix(line, "@@ ") {
				headerLine = line
				headerIdx = idx
				break
			}
		}
		if headerIdx < 0 {
			t.Fatalf("segment %d missing hunk header: %q", i, unit.Text)
		}
		oldStart, oldCount, newStart, newCount, ok := parseTestHunkHeader(headerLine)
		if !ok {
			t.Fatalf("segment %d invalid header %q", i, headerLine)
		}
		wantOldStart := oldCursor
		if oldCount == 0 {
			wantOldStart = oldCursor - 1
			if wantOldStart < 0 {
				wantOldStart = 0
			}
		}
		wantNewStart := newCursor
		if newCount == 0 {
			sawZeroNew = true
			wantNewStart = newCursor - 1
			if wantNewStart < 0 {
				wantNewStart = 0
			}
		}
		if oldStart != wantOldStart || newStart != wantNewStart {
			t.Fatalf("segment %d starts old=%d new=%d, want old=%d new=%d (header %q)", i, oldStart, newStart, wantOldStart, wantNewStart, headerLine)
		}
		gotOld, gotNew := 0, 0
		for _, line := range lines[headerIdx+1:] {
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, `\`) {
				continue
			}
			switch {
			case strings.HasPrefix(line, "+"):
				gotNew++
			case strings.HasPrefix(line, "-"):
				gotOld++
			default:
				gotOld++
				gotNew++
			}
			if strings.HasPrefix(line, "-del-") {
				seenDeleted[strings.TrimPrefix(line, "-")] = true
			}
		}
		if gotOld != oldCount || gotNew != newCount {
			t.Fatalf("segment %d header counts old=%d new=%d, body counts old=%d new=%d (header %q)", i, oldCount, newCount, gotOld, gotNew, headerLine)
		}
		oldCursor += oldCount
		newCursor += newCount
	}
	if !sawZeroNew {
		t.Fatal("expected at least one continuation segment with zero new lines")
	}
	if oldCursor != 122 || newCursor != 2 {
		t.Fatalf("final cursor old=%d new=%d, want 122/2", oldCursor, newCursor)
	}
	if len(seenDeleted) != 120 {
		t.Fatalf("split deletion segments lost lines: got %d, want 120", len(seenDeleted))
	}
}

func TestSplitDiffRedactsEntirePrivateKey(t *testing.T) {
	repo := newTestRepo(t)
	base := repo.commit(map[string]string{"fixture.txt": "base\n"}, "base")
	body := "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("SYNTHETIC_KEY_LINE\n", 100) + "-----END PRIVATE KEY-----\nafter-block\n"
	head := repo.commit(map[string]string{"fixture.txt": body}, "changed")
	got, err := DiffCommits(context.Background(), repo.dir, base, head, DiffOptions{MaxHunkBytes: 512, MaxLegacyDiffBytes: 256})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Units) < 2 || got.Diff != "" {
		t.Fatal("expected split diff without joined text")
	}
	for _, unit := range got.Units {
		if strings.Contains(unit.Text, "SYNTHETIC_KEY_LINE") {
			t.Fatal("private key continued into another unit without redaction")
		}
	}
	if !strings.Contains(got.Units[len(got.Units)-1].Text, "after-block") || len(got.Limitations) == 0 {
		t.Fatal("expected following text and redaction limitation")
	}
}

func TestSplitDiffRedactsPrivateKeyHiddenAfterLongLineCutoff(t *testing.T) {
	repo := newTestRepo(t)
	base := repo.commit(map[string]string{"fixture.txt": "base\n"}, "base")
	longLine := strings.Repeat("x", 600) + "-----BEGIN PRIVATE KEY-----"
	body := "base\n" + longLine + "\n" + strings.Repeat("SYNTHETIC_KEY_LINE\n", 20) + "-----END PRIVATE KEY-----\nafter-block\n"
	head := repo.commit(map[string]string{"fixture.txt": body}, "changed")
	got, err := DiffCommits(context.Background(), repo.dir, base, head, DiffOptions{
		MaxHunkBytes:       256,
		MaxLegacyDiffBytes: 256,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Units) < 2 {
		t.Fatalf("expected split diff units, got %d", len(got.Units))
	}
	for _, unit := range got.Units {
		if strings.Contains(unit.Text, "SYNTHETIC_KEY_LINE") {
			t.Fatal("private key body leaked after marker beyond line cutoff")
		}
	}
	if !strings.Contains(got.Units[len(got.Units)-1].Text, "after-block") {
		t.Fatalf("expected text after block: %q", got.Units[len(got.Units)-1].Text)
	}
	if len(got.Limitations) == 0 || got.Coverage == nil || got.Coverage.Truncated != 1 {
		t.Fatal("missing redaction limitation or truncated coverage")
	}
}

func TestDiffNextFileHeaderOverBudgetDoesNotTruncateCompletedFile(t *testing.T) {
	repo := newTestRepo(t)
	c1 := repo.commit(map[string]string{"a.txt": "a\n", "b.txt": "b\n"}, "base")
	repo.writeFile("a.txt", "a2\n")
	repo.writeFile("b.txt", "b2\n")
	c2 := repo.commit(nil, "changed")
	raw, err := repo.runErr("diff", "--no-color", "--no-ext-diff", "--no-textconv", "-M", c1, c2)
	if err != nil {
		t.Fatalf("git diff: %v\n%s", err, raw)
	}
	nextHeader := strings.Index(raw, "diff --git a/b.txt ")
	if nextHeader <= 0 {
		t.Fatalf("missing next file header in diff:\n%s", raw)
	}
	generous, err := DiffCommits(context.Background(), repo.dir, c1, c2, DiffOptions{
		MaxTotalPatchBytes: 1 << 20,
		MaxHunkBytes:       4096,
		MaxLegacyDiffBytes: 4096,
	})
	if err != nil {
		t.Fatalf("generous DiffCommits: %v", err)
	}
	if len(generous.Units) != 2 {
		t.Fatalf("generous units = %d", len(generous.Units))
	}
	budget := len(generous.Units[0].Text)
	nextLineEnd := strings.IndexByte(raw[nextHeader:], '\n')
	if nextLineEnd < 0 {
		t.Fatalf("unterminated next file header in diff:\n%s", raw)
	}
	nextHeaderLen := nextLineEnd + 1
	if budget <= nextHeader || budget >= nextHeader+nextHeaderLen {
		t.Fatalf("invalid boundary budget %d for raw prefix %d and header %d", budget, nextHeader, nextHeaderLen)
	}
	changes, err := DiffCommits(context.Background(), repo.dir, c1, c2, DiffOptions{
		MaxTotalPatchBytes: int64(budget),
		MaxHunkBytes:       4096,
		MaxLegacyDiffBytes: 4096,
	})
	if err != nil {
		t.Fatalf("DiffCommits: %v", err)
	}
	if len(changes.Units) != 1 || changes.Units[0].Path != "a.txt" || changes.Units[0].Truncated {
		t.Fatalf("completed file should not be marked truncated: %+v", changes.Units)
	}
	if changes.Coverage == nil || changes.Coverage.Selected != 2 || changes.Coverage.Truncated != 1 {
		t.Fatalf("coverage = %+v", changes.Coverage)
	}
}
