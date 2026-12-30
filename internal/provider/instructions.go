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

	"github.com/aresowj/minao/internal/input/privacy"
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

const maxMinAignoreBytes = 128 << 10

// Only called after the trusted root decision. Reads .minaoignore from the
// explicitly trusted configuration root (or .minao/.minaoignore), never from
// an untrusted project checkout. Negated lines are ignored so trusted
// exclusions can only narrow collected material.
func readTrustedMinAignore(dir string) ([]string, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var patterns []string
	for _, name := range []string{".minaoignore", filepath.Join(ProjectConfigDir, ".minaoignore")} {
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s must be a regular file without symlinks", name)
		}
		if name != ".minaoignore" {
			dirInfo, dirErr := root.Lstat(ProjectConfigDir)
			if dirErr != nil || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
				return nil, fmt.Errorf("%s must be a regular file without symlinks", name)
			}
		}
		f, err := root.Open(name)
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(f, maxMinAignoreBytes+1))
		closeErr := f.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if len(data) > maxMinAignoreBytes {
			return nil, fmt.Errorf("%s exceeds the %d-byte limit", name, maxMinAignoreBytes)
		}
		parsed, err := privacy.ParseExclusionLines(string(data))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		patterns = appendUniqueStrings(patterns, parsed...)
	}
	return patterns, nil
}
