package material

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

func TestCollectCoverageCountsAllInScopeEntriesAfterCap(t *testing.T) {
	t.Run("max files across directories", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		writeMaterialFile(t, root, "a.txt", []byte("a\n"))
		writeMaterialFile(t, root, "b.txt", []byte("b\n"))
		writeMaterialFile(t, root, "sub/c.txt", []byte("c\n"))
		writeMaterialFile(t, root, "sub/d.txt", []byte("d\n"))
		writeMaterialFile(t, root, ".env", []byte("SECRET=x\n"))
		ctx, err := collectMaterial(t, Options{Inputs: []string{"."}, Limits: Limits{MaxFiles: 2}})
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if ctx.Coverage == nil || ctx.Coverage.Selected != 4 || ctx.Coverage.Truncated != 2 || ctx.Coverage.Excluded != 1 {
			t.Fatalf("coverage = %+v limitations=%v", ctx.Coverage, ctx.Limitations)
		}
		if len(ctx.Units) != 2 {
			t.Fatalf("units = %d, want 2", len(ctx.Units))
		}
	})

	t.Run("total text bytes across directories", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		writeMaterialFile(t, root, "a.txt", []byte("1234"))
		writeMaterialFile(t, root, "b.txt", []byte("5678"))
		writeMaterialFile(t, root, "sub/c.txt", []byte("9012"))
		writeMaterialFile(t, root, "sub/d.txt", []byte("3456"))
		ctx, err := collectMaterial(t, Options{
			Inputs: []string{"."},
			Limits: Limits{MaxTextBytes: 100, MaxTotalTextBytes: 6},
		})
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if ctx.Coverage == nil || ctx.Coverage.Selected != 4 || ctx.Coverage.Truncated != 3 || ctx.Coverage.Excluded != 0 {
			t.Fatalf("coverage = %+v limitations=%v", ctx.Coverage, ctx.Limitations)
		}
		if len(ctx.Units) != 1 {
			t.Fatalf("units = %d, want 1", len(ctx.Units))
		}
	})
}

func TestCollectCoverageCountsAttachmentsAndUnreadableDirectoryEntries(t *testing.T) {
	t.Run("attachment selected", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		writeMaterialFile(t, root, "a.txt", []byte("body\n"))
		pngPath := filepath.Join(root, "shot.png")
		if err := os.WriteFile(pngPath, encodePNG(t, 2, 2), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, err := collectMaterial(t, Options{Inputs: []string{"a.txt"}, Attachments: []string{pngPath}})
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if ctx.Coverage == nil || ctx.Coverage.Selected != 2 || ctx.Coverage.Excluded != 0 || ctx.Coverage.Failed != 0 || ctx.Coverage.Truncated != 0 {
			t.Fatalf("coverage = %+v", ctx.Coverage)
		}
	})
	t.Run("failed directory entry increments selected and failed", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("requires non-root POSIX permissions")
		}
		root := t.TempDir()
		t.Chdir(root)
		writeMaterialFile(t, root, "keep.txt", []byte("keep\n"))
		if err := os.Mkdir(filepath.Join(root, "closed"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "closed", "hidden.txt"), []byte("hidden\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(root, "closed"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "closed"), 0o700) })
		ctx, err := collectMaterial(t, Options{Inputs: []string{"."}})
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if ctx.Coverage == nil || ctx.Coverage.Failed != 1 || ctx.Coverage.Selected != 2 {
			t.Fatalf("coverage = %+v limitations=%v", ctx.Coverage, ctx.Limitations)
		}
		if ctx.Coverage.Complete() {
			t.Fatal("failed entry must make coverage incomplete")
		}
	})
}

func TestCollectDeduplicatesRepeatedAndOverlappingInputs(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeMaterialFile(t, root, "src/a.txt", []byte("a\n"))
	writeMaterialFile(t, root, "src/b.txt", []byte("b\n"))

	absA, err := filepath.Abs(filepath.Join(root, "src/a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		inputs []string
	}{
		{name: "repeated explicit file", inputs: []string{"src/a.txt", "src/a.txt", "src/b.txt"}},
		{name: "directory plus explicit overlap", inputs: []string{"src", "src/a.txt", "src/b.txt"}},
		{name: "relative and absolute overlap", inputs: []string{"src/a.txt", absA, "src/b.txt"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, err := collectMaterial(t, Options{Inputs: tc.inputs})
			if err != nil {
				t.Fatalf("Collect: %v", err)
			}
			if len(ctx.Text) != 2 || len(ctx.Units) != 2 {
				t.Fatalf("text/units = %d/%d, want 2/2: %+v", len(ctx.Text), len(ctx.Units), ctx.Text)
			}
			if ctx.Coverage == nil || ctx.Coverage.Selected != 2 || ctx.Coverage.Truncated != 0 || ctx.Coverage.Failed != 0 {
				t.Fatalf("coverage = %+v", ctx.Coverage)
			}
			seen := map[string]int{}
			for _, block := range ctx.Text {
				seen[block.Label]++
			}
			if seen["src/a.txt"] != 1 || seen["src/b.txt"] != 1 {
				t.Fatalf("duplicate or missing labels = %+v", seen)
			}
		})
	}
}

func TestCollectDisambiguatesLabelCollisionsWithoutDroppingContent(t *testing.T) {
	t.Run("sanitized filename collision", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("newline in filename is not portable to Windows")
		}
		root := t.TempDir()
		t.Chdir(root)
		newlineName := "line\nbreak.txt"
		literalName := `line\nbreak.txt`
		writeMaterialFile(t, root, newlineName, []byte("newline-content\n"))
		writeMaterialFile(t, root, literalName, []byte("literal-content\n"))
		ctx, err := collectMaterial(t, Options{Inputs: []string{newlineName, literalName}})
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if len(ctx.Text) != 2 || len(ctx.Units) != 2 {
			t.Fatalf("text/units = %d/%d, want 2/2", len(ctx.Text), len(ctx.Units))
		}
		if ctx.Coverage == nil || ctx.Coverage.Selected != 2 || ctx.Coverage.Truncated != 0 || ctx.Coverage.Failed != 0 {
			t.Fatalf("coverage = %+v", ctx.Coverage)
		}
		if ctx.Text[0].Label == ctx.Text[1].Label {
			t.Fatalf("colliding labels were not disambiguated: %+v", ctx.Text)
		}
		joined := ctx.Text[0].Text + ctx.Text[1].Text
		if !strings.Contains(joined, "newline-content") || !strings.Contains(joined, "literal-content") {
			t.Fatalf("colliding files dropped content: %+v", ctx.Text)
		}
	})
	t.Run("stdin label collides with file label", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		writeMaterialFile(t, root, "a.txt", []byte("file-body\n"))
		ctx, err := collectMaterial(t, Options{
			Inputs:     []string{"a.txt", "-"},
			Stdin:      strings.NewReader("stdin-body\n"),
			StdinLabel: "a.txt",
		})
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if len(ctx.Text) != 2 || len(ctx.Units) != 2 {
			t.Fatalf("text/units = %d/%d, want 2/2", len(ctx.Text), len(ctx.Units))
		}
		if ctx.Coverage == nil || ctx.Coverage.Selected != 2 || ctx.Coverage.Truncated != 0 || ctx.Coverage.Failed != 0 {
			t.Fatalf("coverage = %+v", ctx.Coverage)
		}
		if ctx.Text[0].Label == ctx.Text[1].Label {
			t.Fatalf("stdin/file labels collide: %+v", ctx.Text)
		}
		joined := ctx.Text[0].Text + ctx.Text[1].Text
		if !strings.Contains(joined, "file-body") || !strings.Contains(joined, "stdin-body") {
			t.Fatalf("stdin or file content dropped: %+v", ctx.Text)
		}
	})
}

func TestCollectDeduplicatesSymlinkedDirectoryAndFilePaths(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeMaterialFile(t, root, "real/a.txt", []byte("body\n"))
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "linkdir")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	writeMaterialFile(t, root, "keep/ok.txt", []byte("keep\n"))
	if err := os.Symlink(filepath.Join(root, "keep", "ok.txt"), filepath.Join(root, "inside-link.txt")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	cases := []struct {
		name   string
		inputs []string
	}{
		{name: "symlinked directory then explicit file", inputs: []string{"linkdir", "linkdir/a.txt"}},
		{name: "explicit file then symlinked directory", inputs: []string{"linkdir/a.txt", "linkdir"}},
		{name: "symlink entry then target directory", inputs: []string{"inside-link.txt", "keep"}},
		{name: "target directory then symlink entry", inputs: []string{"keep", "inside-link.txt"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, err := collectMaterial(t, Options{Inputs: tc.inputs})
			if err != nil {
				t.Fatalf("Collect: %v", err)
			}
			if len(ctx.Text) != 1 || len(ctx.Units) != 1 {
				t.Fatalf("text/units = %d/%d, want 1/1: %+v", len(ctx.Text), len(ctx.Units), ctx.Text)
			}
			if ctx.Coverage == nil || ctx.Coverage.Selected != 1 || ctx.Coverage.Truncated != 0 || ctx.Coverage.Excluded != 0 || ctx.Coverage.Failed != 0 {
				t.Fatalf("coverage = %+v", ctx.Coverage)
			}
		})
	}
}

func TestCollectDeduplicatesPostCapRepeatedDirectoriesAndSymlinks(t *testing.T) {
	t.Run("repeated directory after MaxFiles with two files", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		writeMaterialFile(t, root, "a.txt", []byte("a\n"))
		writeMaterialFile(t, root, "b.txt", []byte("b\n"))

		ctx, err := collectMaterial(t, Options{
			Inputs: []string{".", "."},
			Limits: Limits{MaxFiles: 1},
		})
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if ctx.Coverage == nil || ctx.Coverage.Selected != 2 || ctx.Coverage.Truncated != 1 || ctx.Coverage.Excluded != 0 || ctx.Coverage.Failed != 0 {
			t.Fatalf("coverage = %+v limitations=%v", ctx.Coverage, ctx.Limitations)
		}
		if len(ctx.Units) != 1 {
			t.Fatalf("units = %d, want 1", len(ctx.Units))
		}
	})

	t.Run("overlapping directory and explicit file after MaxFiles", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		writeMaterialFile(t, root, "a.txt", []byte("a\n"))
		writeMaterialFile(t, root, "b.txt", []byte("b\n"))
		writeMaterialFile(t, root, "sub/c.txt", []byte("c\n"))
		writeMaterialFile(t, root, "sub/d.txt", []byte("d\n"))

		ctx, err := collectMaterial(t, Options{
			Inputs: []string{".", "sub", "sub/c.txt", "."},
			Limits: Limits{MaxFiles: 1},
		})
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if ctx.Coverage == nil || ctx.Coverage.Selected != 4 || ctx.Coverage.Truncated != 3 || ctx.Coverage.Excluded != 0 || ctx.Coverage.Failed != 0 {
			t.Fatalf("coverage = %+v limitations=%v", ctx.Coverage, ctx.Limitations)
		}
		if len(ctx.Units) != 1 {
			t.Fatalf("units = %d, want 1", len(ctx.Units))
		}
	})

	t.Run("repeated and overlapping directory after MaxTotalTextBytes", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			maxTotal   int64
			wantSelect int
			wantTrunc  int
		}{
			{name: "exact boundary", maxTotal: 4, wantSelect: 4, wantTrunc: 3},
			{name: "partial read boundary", maxTotal: 6, wantSelect: 4, wantTrunc: 3},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				t.Chdir(root)
				writeMaterialFile(t, root, "a.txt", []byte("1234"))
				writeMaterialFile(t, root, "b.txt", []byte("5678"))
				writeMaterialFile(t, root, "sub/c.txt", []byte("9012"))
				writeMaterialFile(t, root, "sub/d.txt", []byte("3456"))

				ctx, err := collectMaterial(t, Options{
					Inputs: []string{".", "sub", "."},
					Limits: Limits{MaxTextBytes: 100, MaxTotalTextBytes: tc.maxTotal},
				})
				if err != nil {
					t.Fatalf("Collect: %v", err)
				}
				if ctx.Coverage == nil || ctx.Coverage.Selected != tc.wantSelect || ctx.Coverage.Truncated != tc.wantTrunc || ctx.Coverage.Excluded != 0 || ctx.Coverage.Failed != 0 {
					t.Fatalf("coverage = %+v limitations=%v", ctx.Coverage, ctx.Limitations)
				}
				if len(ctx.Units) != 1 {
					t.Fatalf("units = %d, want 1", len(ctx.Units))
				}
			})
		}
	})

	t.Run("post-cap symlink alias to uncollected file", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		writeMaterialFile(t, root, "a.txt", []byte("a\n"))
		writeMaterialFile(t, root, "b.txt", []byte("b\n"))
		writeMaterialFile(t, root, "c.txt", []byte("c\n"))
		if err := os.Symlink(filepath.Join(root, "b.txt"), filepath.Join(root, "z-link-b.txt")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if err := os.Symlink(filepath.Join(root, "c.txt"), filepath.Join(root, "z-link-c.txt")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}

		ctx, err := collectMaterial(t, Options{
			Inputs: []string{"."},
			Limits: Limits{MaxFiles: 1},
		})
		if err != nil {
			t.Fatalf("Collect MaxFiles: %v", err)
		}
		if ctx.Coverage == nil || ctx.Coverage.Selected != 3 || ctx.Coverage.Truncated != 2 || ctx.Coverage.Excluded != 0 || ctx.Coverage.Failed != 0 {
			t.Fatalf("MaxFiles coverage = %+v limitations=%v", ctx.Coverage, ctx.Limitations)
		}

		ctxBytes, err := collectMaterial(t, Options{
			Inputs: []string{"."},
			Limits: Limits{MaxTextBytes: 100, MaxTotalTextBytes: 2},
		})
		if err != nil {
			t.Fatalf("Collect MaxTotalTextBytes: %v", err)
		}
		if ctxBytes.Coverage == nil || ctxBytes.Coverage.Selected != 3 || ctxBytes.Coverage.Truncated != 2 || ctxBytes.Coverage.Excluded != 0 || ctxBytes.Coverage.Failed != 0 {
			t.Fatalf("MaxTotalTextBytes coverage = %+v limitations=%v", ctxBytes.Coverage, ctxBytes.Limitations)
		}
	})

	t.Run("repeated directory with oversized file", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		writeMaterialFile(t, root, "a.txt", []byte("ok\n"))
		writeMaterialFile(t, root, "big.txt", []byte("1234567890"))

		ctx, err := collectMaterial(t, Options{
			Inputs: []string{".", "."},
			Limits: Limits{MaxTextBytes: 5},
		})
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if ctx.Coverage == nil || ctx.Coverage.Selected != 2 || ctx.Coverage.Truncated != 1 || ctx.Coverage.Excluded != 0 || ctx.Coverage.Failed != 0 {
			t.Fatalf("coverage = %+v limitations=%v", ctx.Coverage, ctx.Limitations)
		}
	})
}
