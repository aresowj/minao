package provider

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const maxProjectInstructionsBytes = 64 << 10

// Only called after the project configuration trust decision. Keep all opens
// beneath that root even if a directory entry changes between checks.
func readProjectInstructions(dir string) (string, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer root.Close()
	path := filepath.Join(ProjectConfigDir, "instructions.md")
	for _, name := range []string{ProjectConfigDir, path} {
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 || (name == path && !info.Mode().IsRegular()) {
			return "", fmt.Errorf("%s must be a regular file without symlinks", path)
		}
	}
	f, err := root.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxProjectInstructionsBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxProjectInstructionsBytes || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("%s must be UTF-8 text without NUL bytes, at most %d bytes", path, maxProjectInstructionsBytes)
	}
	return strings.TrimSpace(string(data)), nil
}
