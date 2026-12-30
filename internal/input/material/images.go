package material

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strings"

	// Register WebP decoding with image.Decode and image.DecodeConfig.
	_ "golang.org/x/image/webp"

	"github.com/aresowj/minao/internal/input/privacy"
	"github.com/aresowj/minao/internal/review"
)

func imageMediaType(format string) (string, bool) {
	switch strings.ToLower(format) {
	case "png":
		return "image/png", true
	case "jpeg":
		return "image/jpeg", true
	case "webp":
		return "image/webp", true
	default:
		return "", false
	}
}

func (s *collectState) collectAttachment(ctx context.Context, rawPath, op string) error {
	if rawPath == "" {
		return invalidError(op, "attachment path must not be empty")
	}
	if strings.ContainsRune(rawPath, '\x00') {
		return invalidError(op, "attachment path %q contains a NUL byte", rawPath)
	}
	if rawPath == "-" {
		return invalidError(op, "attachment %q: expected an image file path, not standard input", rawPath)
	}
	if err := ctx.Err(); err != nil {
		return contextError(op, err)
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return invalidError(op, "attachment %q: %v", rawPath, err)
	}
	resolved := absPath
	if evaluated, resolveErr := filepath.EvalSymlinks(absPath); resolveErr == nil {
		resolved = evaluated
	}
	label := sanitizeLabel(filepath.ToSlash(filepath.Clean(rawPath)))
	if decision := s.checkExplicitFile(rawPath, resolved); decision.Excluded {
		if !decision.Silent {
			safeLabel, _ := privacy.RedactContent(label)
			s.addLimitation("skipped %s attachment %q", decision.Reason, safeLabel)
		}
		return nil
	}
	for _, candidate := range []string{label, filepath.ToSlash(filepath.Clean(absPath))} {
		if redacted, changed := privacy.RedactContent(candidate); changed {
			s.addLimitation("skipped sensitive-content attachment path %q", redacted)
			return nil
		}
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return invalidError(op, "attachment %q: %v", rawPath, err)
	}
	if !info.Mode().IsRegular() {
		return invalidError(op, "attachment %q is not a regular file", rawPath)
	}
	if info.Size() == 0 {
		return invalidError(op, "attachment %q is empty", rawPath)
	}
	if info.Size() > s.limits.MaxImageBytes {
		return invalidError(op, "attachment %q is %d bytes, exceeding the %d-byte image limit", rawPath, info.Size(), s.limits.MaxImageBytes)
	}

	f, err := os.Open(absPath)
	if err != nil {
		return invalidError(op, "attachment %q: %v", rawPath, err)
	}
	defer f.Close()

	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		return invalidError(op, "attachment %q is not a valid PNG, JPEG, or WebP image: %v", rawPath, err)
	}
	mediaType, supported := imageMediaType(format)
	if !supported {
		return invalidError(op, "attachment %q uses unsupported image format %q; supported formats are PNG, JPEG, and WebP", rawPath, format)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return invalidError(op, "attachment %q has invalid zero image dimensions", rawPath)
	}
	if cfg.Width > s.limits.MaxImageDimension || cfg.Height > s.limits.MaxImageDimension {
		return invalidError(op, "attachment %q dimensions %dx%d exceed the maximum of %d pixels per side", rawPath, cfg.Width, cfg.Height, s.limits.MaxImageDimension)
	}
	if int64(cfg.Height) > 0 && int64(cfg.Width) > s.limits.MaxImagePixels/int64(cfg.Height) {
		return invalidError(op, "attachment %q pixel count for %dx%d exceeds the maximum of %d pixels", rawPath, cfg.Width, cfg.Height, s.limits.MaxImagePixels)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return invalidError(op, "attachment %q could not be rewound: %v", rawPath, err)
	}
	data, tooLarge, err := readLimited(ctx, f, s.limits.MaxImageBytes)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return contextError(op, ctxErr)
		}
		return invalidError(op, "attachment %q could not be read: %v", rawPath, err)
	}
	if tooLarge {
		return invalidError(op, "attachment %q exceeds the %d-byte image limit", rawPath, s.limits.MaxImageBytes)
	}
	if err := ctx.Err(); err != nil {
		return contextError(op, err)
	}
	decoded, decodedFormat, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return invalidError(op, "attachment %q is a malformed %s image: %v", rawPath, mediaType, err)
	}
	if decoded == nil || decodedFormat != format {
		return invalidError(op, "attachment %q could not be decoded consistently as %s", rawPath, mediaType)
	}

	name := sanitizeLabel(filepath.Base(filepath.Clean(rawPath)))
	digest := sha256.Sum256(data)
	s.attachments = append(s.attachments, review.Attachment{
		Name:      name,
		MediaType: mediaType,
		Path:      absPath,
		SizeBytes: int64(len(data)),
		SHA256:    hex.EncodeToString(digest[:]),
	})
	s.coverage.Selected++
	return nil
}
