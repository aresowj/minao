package material

import "fmt"

// Built-in limits bound collection work and memory use. A zero field in Limits
// selects the corresponding default; negative values are rejected.
const (
	DefaultMaxTextBytes      int64 = 256 * 1024
	DefaultMaxTotalTextBytes int64 = 16 * 1024 * 1024
	DefaultMaxFiles                = 2000
	DefaultMaxImageBytes     int64 = 5 * 1024 * 1024
	DefaultMaxImageDimension       = 8192
	DefaultMaxImagePixels    int64 = 16_000_000
	DefaultMaxAttachments          = 16

	// defaultMaxLimitations keeps reported skips bounded so hostile trees
	// cannot turn limitations into unbounded output.
	defaultMaxLimitations = 64

	// maxIgnoreFileBytes bounds reads of target-provided .gitignore files.
	maxIgnoreFileBytes int64 = 128 * 1024
)

// Limits sets the size, count, and image bounds enforced by a Collector.
type Limits struct {
	// MaxTextBytes is the maximum size of one text input or stdin stream.
	MaxTextBytes int64
	// MaxTotalTextBytes is the maximum combined size of collected text.
	MaxTotalTextBytes int64
	// MaxFiles is the maximum number of collected text inputs.
	MaxFiles int
	// MaxImageBytes is the maximum size of one explicit image attachment.
	MaxImageBytes int64
	// MaxImageDimension is the maximum width or height of an image.
	MaxImageDimension int
	// MaxImagePixels is the maximum width*height of an image.
	MaxImagePixels int64
	// MaxAttachments is the maximum number of explicit image attachments.
	MaxAttachments int
}

// DefaultLimits returns the default collector bounds.
func DefaultLimits() Limits {
	return Limits{
		MaxTextBytes:      DefaultMaxTextBytes,
		MaxTotalTextBytes: DefaultMaxTotalTextBytes,
		MaxFiles:          DefaultMaxFiles,
		MaxImageBytes:     DefaultMaxImageBytes,
		MaxImageDimension: DefaultMaxImageDimension,
		MaxImagePixels:    DefaultMaxImagePixels,
		MaxAttachments:    DefaultMaxAttachments,
	}
}

func (l Limits) validate() error {
	checks := []struct {
		name  string
		value int64
	}{
		{"MaxTextBytes", l.MaxTextBytes},
		{"MaxTotalTextBytes", l.MaxTotalTextBytes},
		{"MaxFiles", int64(l.MaxFiles)},
		{"MaxImageBytes", l.MaxImageBytes},
		{"MaxImageDimension", int64(l.MaxImageDimension)},
		{"MaxImagePixels", l.MaxImagePixels},
		{"MaxAttachments", int64(l.MaxAttachments)},
	}
	for _, check := range checks {
		if check.value < 0 {
			return fmt.Errorf("limits.%s must not be negative", check.name)
		}
	}
	return nil
}

func (l Limits) normalized() Limits {
	defaults := DefaultLimits()
	if l.MaxTextBytes == 0 {
		l.MaxTextBytes = defaults.MaxTextBytes
	}
	if l.MaxTotalTextBytes == 0 {
		l.MaxTotalTextBytes = defaults.MaxTotalTextBytes
	}
	if l.MaxFiles == 0 {
		l.MaxFiles = defaults.MaxFiles
	}
	if l.MaxImageBytes == 0 {
		l.MaxImageBytes = defaults.MaxImageBytes
	}
	if l.MaxImageDimension == 0 {
		l.MaxImageDimension = defaults.MaxImageDimension
	}
	if l.MaxImagePixels == 0 {
		l.MaxImagePixels = defaults.MaxImagePixels
	}
	if l.MaxAttachments == 0 {
		l.MaxAttachments = defaults.MaxAttachments
	}
	return l
}
