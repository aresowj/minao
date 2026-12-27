package material

import (
	"fmt"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func TestCollectLargeDirectoryProducesBoundedUnitsAndCoverage(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	const count = 250
	for i := 0; i < count; i++ {
		writeMaterialFile(t, root, fmt.Sprintf("pkg/f%03d.txt", i), []byte(fmt.Sprintf("file %d\n", i)))
	}
	ctx, err := collectMaterial(t, Options{Inputs: []string{"."}})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(ctx.Text) != count || len(ctx.Units) != count {
		t.Fatalf("collected text/units = %d/%d, want %d", len(ctx.Text), len(ctx.Units), count)
	}
	if ctx.Coverage == nil || ctx.Coverage.Selected != count || ctx.Coverage.Excluded != 0 || ctx.Coverage.Truncated != 0 {
		t.Fatalf("coverage = %+v", ctx.Coverage)
	}
	if err := ctx.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestCollectCoverageSeparatesExclusionsFromTruncation(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeMaterialFile(t, root, "keep.txt", []byte("keep\n"))
	writeMaterialFile(t, root, ".env", []byte("SECRET=x\n"))
	writeMaterialFile(t, root, "node_modules/pkg/index.js", []byte("dep\n"))
	writeMaterialFile(t, root, "binary.dat", []byte{0, 1, 2})
	writeMaterialFile(t, root, "ignored.log", []byte("ignored\n"))
	writeMaterialFile(t, root, ".gitignore", []byte("ignored.log\n"))
	writeMaterialFile(t, root, "oversized.txt", []byte("12345678901234567890"))

	ctx, err := collectMaterial(t, Options{Inputs: []string{"."}, Limits: Limits{MaxTextBytes: 16}})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if ctx.Coverage == nil {
		t.Fatal("missing coverage")
	}
	// .gitignore, keep.txt collected; ignored.log secret/binary/dir are
	// deliberate exclusions; oversized.txt is an in-scope truncation gap.
	if ctx.Coverage.Selected != 3 || ctx.Coverage.Excluded == 0 || ctx.Coverage.Truncated == 0 {
		t.Fatalf("coverage = %+v limitations=%v", ctx.Coverage, ctx.Limitations)
	}
	if len(ctx.Units) != 2 {
		t.Fatalf("units = %d, want 2 collected text units", len(ctx.Units))
	}
	// Deliberate exclusions stay distinguishable from truncation in fields.
	if ctx.Coverage.Excluded < 4 {
		t.Fatalf("expected several deliberate exclusions, got %+v", ctx.Coverage)
	}
}

func TestCollectCoverageCountsCapStopsAsTruncated(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeMaterialFile(t, root, "a.txt", []byte("a\n"))
	writeMaterialFile(t, root, "b.txt", []byte("b\n"))
	writeMaterialFile(t, root, "c.txt", []byte("c\n"))
	ctx, err := collectMaterial(t, Options{Inputs: []string{"."}, Limits: Limits{MaxFiles: 2}})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if ctx.Coverage == nil || ctx.Coverage.Selected != 3 || ctx.Coverage.Truncated != 1 || ctx.Coverage.Excluded != 0 {
		t.Fatalf("coverage = %+v", ctx.Coverage)
	}
	if err := ctx.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if ctx.Coverage.Complete() {
		t.Fatal("truncated collection must not report complete coverage")
	}
	// Ensure review.Coverage semantics remain explicit.
	var zero review.Coverage
	if !zero.Complete() {
		t.Fatal("zero coverage should be trivially complete; engine handles empty selections")
	}
}
