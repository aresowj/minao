package material

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// A valid 1x1 lossless WebP image. x/image/webp decodes it fully.
const tinyWebPBase64 = "UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA=="

func encodePNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(20 + x), G: uint8(40 + y), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func encodeJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(200 - x), G: 120, B: uint8(30 + y), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func encodeGIF(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, width, height), color.Palette{
		color.RGBA{R: 255, G: 0, B: 0, A: 255},
		color.RGBA{R: 0, G: 0, B: 0, A: 0},
	})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	return buf.Bytes()
}

func decodeTinyWebP(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(tinyWebPBase64)
	if err != nil {
		t.Fatalf("decode webp base64: %v", err)
	}
	return data
}

// pngConfigOnly returns a small file containing a valid IHDR chunk for the
// dimensions and no image data. DecodeConfig succeeds; a full Decode fails.
func pngConfigOnly(t *testing.T, width, height int) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(width))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(height))
	ihdr[8] = 8
	ihdr[9] = 2
	writePNGChunk(&buf, "IHDR", ihdr)
	return buf.Bytes()
}

func writePNGChunk(buf *bytes.Buffer, kind string, data []byte) {
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(data)))
	buf.Write(length[:])
	buf.WriteString(kind)
	buf.Write(data)
	crcInput := append([]byte(kind), data...)
	var crcBytes [4]byte
	binary.BigEndian.PutUint32(crcBytes[:], crc32.ChecksumIEEE(crcInput))
	buf.Write(crcBytes[:])
}

func TestCollectPreservesBytesMIMEAndLabelsForMixedInputs(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	writeMaterialFile(t, root, "notes/doc.txt", []byte("document text\n"))
	pngBytes := encodePNG(t, 3, 2)
	jpegBytes := encodeJPEG(t, 2, 2)
	webpBytes := decodeTinyWebP(t)
	pngPath := writeMaterialFile(t, root, "shots/shot.png", pngBytes)
	jpegPath := writeMaterialFile(t, root, "shots/deceptive.png", jpegBytes)
	webpPath := writeMaterialFile(t, root, "shots/tiny.webp", webpBytes)

	ctx, err := collectMaterial(t, Options{
		Inputs: []string{"notes", "-"},
		Stdin:  bytes.NewBufferString("stdin text\n"),
		Attachments: []string{
			pngPath,
			jpegPath,
			webpPath,
			webpPath,
		},
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := labelsOf(ctx); strings.Join(got, ",") != "notes/doc.txt,stdin" {
		t.Fatalf("text labels = %v", got)
	}
	if len(ctx.Attachments) != 4 {
		t.Fatalf("attachments = %d, want 4", len(ctx.Attachments))
	}
	wantNames := []string{"shot.png", "deceptive.png", "tiny.webp", "tiny.webp"}
	wantTypes := []string{"image/png", "image/jpeg", "image/webp", "image/webp"}
	wantBytes := [][]byte{pngBytes, jpegBytes, webpBytes, webpBytes}
	wantPaths := []string{pngPath, jpegPath, webpPath, webpPath}
	for i, attachment := range ctx.Attachments {
		if attachment.Name != wantNames[i] {
			t.Fatalf("attachment[%d].Name = %q, want %q", i, attachment.Name, wantNames[i])
		}
		if attachment.MediaType != wantTypes[i] {
			t.Fatalf("attachment[%d].MediaType = %q, want %q", i, attachment.MediaType, wantTypes[i])
		}
		if attachment.SizeBytes != int64(len(wantBytes[i])) {
			t.Fatalf("attachment[%d].SizeBytes = %d, want %d", i, attachment.SizeBytes, len(wantBytes[i]))
		}
		sum := sha256.Sum256(wantBytes[i])
		if attachment.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("attachment[%d].SHA256 = %q", i, attachment.SHA256)
		}
		if !filepath.IsAbs(attachment.Path) {
			t.Fatalf("attachment[%d].Path = %q, want absolute", i, attachment.Path)
		}
		absWant, err := filepath.Abs(wantPaths[i])
		if err != nil {
			t.Fatalf("abs: %v", err)
		}
		if attachment.Path != absWant {
			t.Fatalf("attachment[%d].Path = %q, want %q", i, attachment.Path, absWant)
		}
		onDisk, err := os.ReadFile(attachment.Path)
		if err != nil {
			t.Fatalf("read attachment[%d]: %v", i, err)
		}
		if !bytes.Equal(onDisk, wantBytes[i]) {
			t.Fatalf("attachment[%d] bytes changed on disk", i)
		}
	}
	if len(ctx.Limitations) != 0 {
		t.Fatalf("unexpected limitations: %v", ctx.Limitations)
	}
	if err := ctx.Validate(); err != nil {
		t.Fatalf("context invalid: %v", err)
	}
}

func TestCollectRejectsMalformedAndUnsupportedImages(t *testing.T) {
	root := t.TempDir()
	validPNG := encodePNG(t, 4, 4)
	cases := []struct {
		name     string
		setup    func(t *testing.T) string
		contains []string
	}{
		{
			name: "text with image extension",
			setup: func(t *testing.T) string {
				return writeMaterialFile(t, root, "fake.png", []byte("not an image\n"))
			},
			contains: []string{"not a valid PNG, JPEG, or WebP image"},
		},
		{
			name: "truncated image",
			setup: func(t *testing.T) string {
				truncated := append([]byte(nil), validPNG[:len(validPNG)-8]...)
				return writeMaterialFile(t, root, "truncated.png", truncated)
			},
			contains: []string{"malformed"},
		},
		{
			name: "unsupported gif format",
			setup: func(t *testing.T) string {
				return writeMaterialFile(t, root, "anim.png", encodeGIF(t, 2, 2))
			},
			contains: []string{"unsupported image format", "PNG, JPEG, and WebP"},
		},
		{
			name: "empty file",
			setup: func(t *testing.T) string {
				return writeMaterialFile(t, root, "empty.png", nil)
			},
			contains: []string{"is empty"},
		},
		{
			name: "directory",
			setup: func(t *testing.T) string {
				dir := filepath.Join(root, "dir.png")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				return dir
			},
			contains: []string{"not a regular file"},
		},
		{
			name: "stdin marker",
			setup: func(t *testing.T) string {
				return "-"
			},
			contains: []string{"not standard input"},
		},
		{
			name: "NUL path",
			setup: func(t *testing.T) string {
				return "bad\x00image.png"
			},
			contains: []string{"NUL byte"},
		},
		{
			name: "missing file",
			setup: func(t *testing.T) string {
				return filepath.Join(root, "missing.png")
			},
			contains: []string{"missing.png"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.setup(t)
			ctx, err := collectMaterial(t, Options{Attachments: []string{path}})
			assertInvalidError(t, err, tc.contains...)
			if len(ctx.Text) != 0 || len(ctx.Attachments) != 0 {
				t.Fatalf("expected zero context on error, got %+v", ctx)
			}
		})
	}
}

func TestCollectEnforcesImageLimitsBeforeFullDecode(t *testing.T) {
	root := t.TempDir()
	validPNG := encodePNG(t, 4, 2)

	t.Run("byte limit", func(t *testing.T) {
		path := writeMaterialFile(t, root, "byte-limit.png", validPNG)
		limit := int64(len(validPNG) - 1)
		_, err := collectMaterial(t, Options{
			Attachments: []string{path},
			Limits:      Limits{MaxImageBytes: limit},
		})
		assertInvalidError(t, err, "exceeding the "+strconv.FormatInt(limit, 10)+"-byte image limit")
	})

	t.Run("dimension limit", func(t *testing.T) {
		path := writeMaterialFile(t, root, "dimension-limit.png", validPNG)
		_, err := collectMaterial(t, Options{
			Attachments: []string{path},
			Limits:      Limits{MaxImageDimension: 3},
		})
		assertInvalidError(t, err, "dimensions 4x2 exceed the maximum of 3")
	})

	t.Run("pixel limit", func(t *testing.T) {
		path := writeMaterialFile(t, root, "pixel-limit.png", encodePNG(t, 2, 2))
		_, err := collectMaterial(t, Options{
			Attachments: []string{path},
			Limits:      Limits{MaxImagePixels: 3},
		})
		assertInvalidError(t, err, "pixel count for 2x2 exceeds the maximum of 3")
	})

	t.Run("dimension checked from header before full decode", func(t *testing.T) {
		headerOnly := pngConfigOnly(t, 5000, 5000)
		path := writeMaterialFile(t, root, "header-dimension.png", headerOnly)
		_, err := collectMaterial(t, Options{
			Attachments: []string{path},
			Limits:      Limits{MaxImageDimension: 4096},
		})
		assertInvalidError(t, err, "dimensions 5000x5000")
		if strings.Contains(err.Error(), "malformed") {
			t.Fatalf("dimension limit was not checked before full decode: %v", err)
		}
	})

	t.Run("pixel checked from header before full decode", func(t *testing.T) {
		headerOnly := pngConfigOnly(t, 64, 64)
		path := writeMaterialFile(t, root, "header-pixels.png", headerOnly)
		_, err := collectMaterial(t, Options{
			Attachments: []string{path},
			Limits:      Limits{MaxImagePixels: 100},
		})
		assertInvalidError(t, err, "pixel count for 64x64")
		if strings.Contains(err.Error(), "malformed") {
			t.Fatalf("pixel limit was not checked before full decode: %v", err)
		}
	})

	t.Run("too many attachments", func(t *testing.T) {
		path := writeMaterialFile(t, root, "many.png", validPNG)
		_, err := collectMaterial(t, Options{
			Attachments: []string{path, path},
			Limits:      Limits{MaxAttachments: 1},
		})
		assertInvalidError(t, err, "too many attachments", "maximum is 1")
	})

	t.Run("negative limit", func(t *testing.T) {
		path := writeMaterialFile(t, root, "negative.png", validPNG)
		_, err := collectMaterial(t, Options{
			Attachments: []string{path},
			Limits:      Limits{MaxImageBytes: -1},
		})
		assertInvalidError(t, err, "must not be negative")
	})
}

func TestCollectSanitizesAttachmentName(t *testing.T) {
	if got := sanitizeLabel(filepath.Base("evil\nname.png")); got != `evil\nname.png` {
		t.Fatalf("sanitizeLabel attachment name = %q, want escaped newline", got)
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows rejects control characters in filenames")
	}
	root := t.TempDir()
	pngBytes := encodePNG(t, 1, 1)
	path := writeMaterialFile(t, root, "evil\nname.png", pngBytes)
	ctx, err := collectMaterial(t, Options{Attachments: []string{path}})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(ctx.Attachments) != 1 {
		t.Fatalf("attachments = %d, want 1", len(ctx.Attachments))
	}
	name := ctx.Attachments[0].Name
	if strings.ContainsAny(name, "\n\r") {
		t.Fatalf("attachment name contains raw control character: %q", name)
	}
	if !strings.Contains(name, `evil\nname.png`) {
		t.Fatalf("attachment name = %q, want escaped newline", name)
	}
	if ctx.Attachments[0].MediaType != "image/png" {
		t.Fatalf("media type = %q", ctx.Attachments[0].MediaType)
	}
}

func TestCollectPrivacyFiltersAttachments(t *testing.T) {
	const secret = "synthetic-attachment-secret-987"
	root := t.TempDir()
	t.Chdir(root)
	pngBytes := encodePNG(t, 1, 1)
	writeMaterialFile(t, root, "secrets/shot.png", pngBytes)
	writeMaterialFile(t, root, "credentials/shot.png", pngBytes)
	writeMaterialFile(t, root, "private/shot.png", pngBytes)
	writeMaterialFile(t, root, ".env.shot.png", pngBytes)
	writeMaterialFile(t, root, "API_KEY="+secret+".png", pngBytes)
	writeMaterialFile(t, root, "safe.png", pngBytes)

	ctx, err := collectMaterial(t, Options{
		Attachments: []string{
			"secrets/shot.png",
			"credentials/shot.png",
			"private/shot.png",
			".env.shot.png",
			"API_KEY=" + secret + ".png",
			"safe.png",
		},
		Exclusions: []string{"private/**"},
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(ctx.Attachments) != 1 || ctx.Attachments[0].Name != "safe.png" {
		t.Fatalf("attachments = %+v, want only safe.png", ctx.Attachments)
	}
	if strings.Contains(ctx.Attachments[0].Path, "API_KEY="+secret) {
		t.Fatalf("safe attachment leaked filtered path: %q", ctx.Attachments[0].Path)
	}
	limitations := strings.Join(ctx.Limitations, "\n")
	if strings.Contains(limitations, secret) {
		t.Fatalf("attachment limitations leaked secret: %q", limitations)
	}
	for _, want := range []string{
		`skipped secret directory attachment "secrets/shot.png"`,
		`skipped secret directory attachment "credentials/shot.png"`,
		`skipped excluded path attachment "private/shot.png"`,
		`skipped secret file attachment ".env.shot.png"`,
		`skipped sensitive-content attachment path "API_KEY=[REDACTED]"`,
	} {
		if !strings.Contains(limitations, want) {
			t.Fatalf("attachment limitations missing %q:\n%s", want, limitations)
		}
	}

	_, err = collectMaterial(t, Options{Attachments: []string{"secrets/shot.png"}})
	assertInvalidError(t, err, "no review material collected")
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "secrets/shot.png") {
		t.Fatalf("attachment error leaked filtered path: %v", err)
	}
}
