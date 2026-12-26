// Package releasecheck verifies FreshAyes GoReleaser archives, checksums, and
// release metadata without contacting the network.
package releasecheck

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	// ProjectName is the machine-facing release project and binary name.
	ProjectName = "freshayes"
	// ChecksumsName is the release checksum manifest asset name.
	ChecksumsName = "checksums.txt"
	// MetadataName is the release metadata manifest asset name.
	MetadataName = "metadata.json"
	// TrustedActionMember is the bundled trusted Claude composite action path.
	TrustedActionMember = "actions/claude/action.yml"
	// ConsumerTemplateMember is the reference consumer workflow template path.
	ConsumerTemplateMember = "examples/github/on-demand-pr-review.yml"
	// ReadmeMember is the archive README member path.
	ReadmeMember = "README.md"

	maxMemberSize       = 256 << 20
	maxArchiveSize      = 512 << 20
	maxManifestFileSize = 1 << 20
	maxMembers          = 16
	maxCapturedContent  = 1 << 20
	maxSmokeOutput      = 4096
)

// Target identifies one supported release archive platform.
type Target struct {
	OS   string
	Arch string
}

var supportedTargets = []Target{
	{OS: "linux", Arch: "amd64"},
	{OS: "linux", Arch: "arm64"},
	{OS: "darwin", Arch: "amd64"},
	{OS: "darwin", Arch: "arm64"},
	{OS: "windows", Arch: "amd64"},
	{OS: "windows", Arch: "arm64"},
}

var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
var commitPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// SupportedTargets returns a copy of the supported release targets.
func SupportedTargets() []Target {
	return append([]Target(nil), supportedTargets...)
}

// ArchiveExtension returns the archive extension for a GOOS.
func ArchiveExtension(goos string) string {
	if goos == "windows" {
		return ".zip"
	}
	return ".tar.gz"
}

// ArchiveFormat returns the GoReleaser archive format for a GOOS.
func ArchiveFormat(goos string) string {
	if goos == "windows" {
		return "zip"
	}
	return "tar.gz"
}

// BinaryName returns the executable member name for a GOOS.
func BinaryName(goos string) string {
	if goos == "windows" {
		return ProjectName + ".exe"
	}
	return ProjectName
}

// ArchiveName returns the expected archive file name for a target.
func ArchiveName(version string, target Target) string {
	return fmt.Sprintf("%s_%s_%s_%s%s", ProjectName, version, target.OS, target.Arch, ArchiveExtension(target.OS))
}

// RequiredMembers returns the exact expected archive members for a GOOS.
func RequiredMembers(goos string) []string {
	members := []string{
		BinaryName(goos),
		ReadmeMember,
		TrustedActionMember,
		ConsumerTemplateMember,
	}
	slices.Sort(members)
	return members
}

// Member describes one verified regular archive member.
type Member struct {
	Name   string
	Mode   fs.FileMode
	Size   int64
	SHA256 string
}

// ArchiveInfo describes a verified release archive.
type ArchiveInfo struct {
	Path    string
	Name    string
	Version string
	OS      string
	Arch    string
	Format  string
	SHA256  string
	Members []Member
}

type archiveMember struct {
	Member
	content []byte
}

// ParseArchiveName validates and parses freshayes_<version>_<os>_<arch>.<ext>.
func ParseArchiveName(name string) (version, goos, goarch, format string, err error) {
	var rest string
	switch {
	case strings.HasSuffix(name, ".tar.gz"):
		rest = strings.TrimSuffix(name, ".tar.gz")
		format = "tar.gz"
	case strings.HasSuffix(name, ".zip"):
		rest = strings.TrimSuffix(name, ".zip")
		format = "zip"
	default:
		return "", "", "", "", fmt.Errorf("archive %q has unsupported extension", name)
	}
	parts := strings.Split(rest, "_")
	if len(parts) != 4 || parts[0] != ProjectName {
		return "", "", "", "", fmt.Errorf("archive %q does not match %s_<version>_<os>_<arch>", name, ProjectName)
	}
	version, goos, goarch = parts[1], parts[2], parts[3]
	if !versionPattern.MatchString(version) {
		return "", "", "", "", fmt.Errorf("archive %q has invalid version %q", name, version)
	}
	target := Target{OS: goos, Arch: goarch}
	if !isSupportedTarget(target) {
		return "", "", "", "", fmt.Errorf("archive %q has unsupported target %s/%s", name, goos, goarch)
	}
	if format != ArchiveFormat(goos) {
		return "", "", "", "", fmt.Errorf("archive %q uses %s for %s; expected %s", name, format, goos, ArchiveFormat(goos))
	}
	return version, goos, goarch, format, nil
}

func isSupportedTarget(target Target) bool {
	return slices.Contains(supportedTargets, target)
}

// VerifyArchive validates the archive name, members, modes, and contents.
func VerifyArchive(archivePath string) (*ArchiveInfo, error) {
	base := filepath.Base(archivePath)
	version, goos, goarch, format, err := ParseArchiveName(base)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(archivePath)
	if err != nil {
		return nil, fmt.Errorf("stat archive %s: %w", base, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("archive %s is not a regular file", base)
	}
	if info.Size() <= 0 || info.Size() > maxArchiveSize {
		return nil, fmt.Errorf("archive %s has invalid size %d", base, info.Size())
	}
	fileHash, err := hashFile(archivePath)
	if err != nil {
		return nil, fmt.Errorf("hash archive %s: %w", base, err)
	}

	var members []archiveMember
	switch format {
	case "tar.gz":
		members, err = readTarGz(archivePath)
	case "zip":
		members, err = readZip(archivePath)
	default:
		err = fmt.Errorf("unsupported archive format %q", format)
	}
	if err != nil {
		return nil, fmt.Errorf("read archive %s: %w", base, err)
	}
	if len(members) == 0 || len(members) > maxMembers {
		return nil, fmt.Errorf("archive %s has invalid member count %d", base, len(members))
	}

	seen := make(map[string]archiveMember, len(members))
	contents := make(map[string][]byte, len(members))
	for _, member := range members {
		if _, exists := seen[member.Name]; exists {
			return nil, fmt.Errorf("archive %s contains duplicate member %q", base, member.Name)
		}
		seen[member.Name] = member
		contents[member.Name] = member.content
	}

	expected := RequiredMembers(goos)
	if len(seen) != len(expected) {
		return nil, fmt.Errorf("archive %s has %d members; expected %d", base, len(seen), len(expected))
	}
	for _, name := range expected {
		if _, ok := seen[name]; !ok {
			return nil, fmt.Errorf("archive %s is missing member %q", base, name)
		}
	}
	for name := range seen {
		if !slices.Contains(expected, name) {
			return nil, fmt.Errorf("archive %s contains unexpected member %q", base, name)
		}
	}

	binary := BinaryName(goos)
	if member := seen[binary]; member.Size <= 0 {
		return nil, fmt.Errorf("archive %s has empty executable %q", base, binary)
	}
	if member := seen[binary]; member.Mode.Perm()&0o111 == 0 {
		return nil, fmt.Errorf("archive %s executable %q is not executable (mode %o)", base, binary, member.Mode.Perm())
	}
	for _, name := range expected {
		if name == binary {
			continue
		}
		if seen[name].Size <= 0 {
			return nil, fmt.Errorf("archive %s has empty member %q", base, name)
		}
	}
	if err := verifyMemberContents(base, contents); err != nil {
		return nil, err
	}

	verified := make([]Member, 0, len(members))
	for _, member := range members {
		verified = append(verified, member.Member)
	}
	sort.Slice(verified, func(i, j int) bool { return verified[i].Name < verified[j].Name })
	return &ArchiveInfo{
		Path:    archivePath,
		Name:    base,
		Version: version,
		OS:      goos,
		Arch:    goarch,
		Format:  format,
		SHA256:  fileHash,
		Members: verified,
	}, nil
}

func verifyMemberContents(archiveName string, contents map[string][]byte) error {
	checks := []struct {
		member  string
		markers []string
	}{
		{member: TrustedActionMember, markers: []string{"using: composite", "inputs:"}},
		{member: ConsumerTemplateMember, markers: []string{"name: On-Demand PR Review", "workflow_dispatch:"}},
		{member: ReadmeMember, markers: []string{"# freshayes"}},
	}
	for _, check := range checks {
		content := contents[check.member]
		if len(content) == 0 {
			return fmt.Errorf("archive %s member %q has no content", archiveName, check.member)
		}
		for _, marker := range check.markers {
			if !bytes.Contains(content, []byte(marker)) {
				return fmt.Errorf("archive %s member %q is missing expected marker %q", archiveName, check.member, marker)
			}
		}
	}
	return nil
}

func readTarGz(archivePath string) ([]archiveMember, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var members []archiveMember
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			return nil, fmt.Errorf("member %q is not a regular file (type %q)", header.Name, header.Typeflag)
		}
		name, err := validateMemberName(header.Name)
		if err != nil {
			return nil, err
		}
		if header.Size < 0 || header.Size > maxMemberSize {
			return nil, fmt.Errorf("member %q has invalid size %d", name, header.Size)
		}
		member, err := readMember(tr, name, header.FileInfo().Mode(), header.Size)
		if err != nil {
			return nil, err
		}
		members = append(members, member)
		if len(members) > maxMembers {
			return nil, fmt.Errorf("archive has too many members")
		}
	}
	return members, nil
}

func readZip(archivePath string) ([]archiveMember, error) {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	var members []archiveMember
	for _, file := range reader.File {
		if file.FileInfo().IsDir() || !file.Mode().IsRegular() {
			return nil, fmt.Errorf("member %q is not a regular file (mode %s)", file.Name, file.Mode())
		}
		name, err := validateMemberName(file.Name)
		if err != nil {
			return nil, err
		}
		if file.UncompressedSize64 > maxMemberSize {
			return nil, fmt.Errorf("member %q has invalid size %d", name, file.UncompressedSize64)
		}
		rc, err := file.Open()
		if err != nil {
			return nil, err
		}
		member, readErr := readMember(rc, name, file.Mode(), int64(file.UncompressedSize64))
		closeErr := rc.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		members = append(members, member)
		if len(members) > maxMembers {
			return nil, fmt.Errorf("archive has too many members")
		}
	}
	return members, nil
}

func readMember(reader io.Reader, name string, mode fs.FileMode, expectedSize int64) (archiveMember, error) {
	hasher := sha256.New()
	var captured bytes.Buffer
	writer := io.Writer(hasher)
	if expectedSize <= maxCapturedContent {
		writer = io.MultiWriter(hasher, &captured)
	}
	limited := io.LimitReader(reader, maxMemberSize+1)
	written, err := io.Copy(writer, limited)
	if err != nil {
		return archiveMember{}, fmt.Errorf("read member %q: %w", name, err)
	}
	if written > maxMemberSize {
		return archiveMember{}, fmt.Errorf("member %q exceeds size limit", name)
	}
	if written != expectedSize {
		return archiveMember{}, fmt.Errorf("member %q size %d does not match header %d", name, written, expectedSize)
	}
	member := archiveMember{
		Member: Member{
			Name:   name,
			Mode:   mode,
			Size:   written,
			SHA256: hex.EncodeToString(hasher.Sum(nil)),
		},
	}
	if expectedSize <= maxCapturedContent {
		member.content = append([]byte(nil), captured.Bytes()...)
	}
	return member, nil
}

func validateMemberName(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, '\x00') || strings.Contains(name, "\\") {
		return "", fmt.Errorf("invalid archive member name %q", name)
	}
	if strings.HasPrefix(name, "/") || path.IsAbs(name) {
		return "", fmt.Errorf("archive member %q must be relative", name)
	}
	if len(name) >= 2 && name[1] == ':' {
		return "", fmt.Errorf("archive member %q must not contain a drive prefix", name)
	}
	cleaned := path.Clean(name)
	if cleaned != name || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("archive member %q escapes or is not normalized", name)
	}
	return name, nil
}

// ChecksumReport describes a verified checksums.txt manifest.
type ChecksumReport struct {
	Path  string
	Files map[string]string
}

// VerifyChecksums parses checksums.txt and verifies every listed file hash.
func VerifyChecksums(distDir string) (*ChecksumReport, error) {
	checksumPath := filepath.Join(distDir, ChecksumsName)
	data, err := readSmallRegularFile(checksumPath, maxManifestFileSize)
	if err != nil {
		return nil, err
	}
	files := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 4096), maxManifestFileSize)
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			continue
		}
		if len(line) < 64+2+1 {
			return nil, fmt.Errorf("%s: malformed checksum line %q", ChecksumsName, bounded(line))
		}
		sum := line[:64]
		if !isLowerHexSHA256(sum) || line[64:66] != "  " {
			return nil, fmt.Errorf("%s: malformed checksum line %q", ChecksumsName, bounded(line))
		}
		name := line[66:]
		if name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
			return nil, fmt.Errorf("%s: invalid checksum entry name %q", ChecksumsName, bounded(name))
		}
		if _, exists := files[name]; exists {
			return nil, fmt.Errorf("%s: duplicate checksum entry %q", ChecksumsName, name)
		}
		filePath := filepath.Join(distDir, name)
		info, err := os.Lstat(filePath)
		if err != nil {
			return nil, fmt.Errorf("%s: stat %s: %w", ChecksumsName, name, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s: %s is not a regular file", ChecksumsName, name)
		}
		actual, err := hashFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("%s: hash %s: %w", ChecksumsName, name, err)
		}
		if actual != sum {
			return nil, fmt.Errorf("%s: checksum mismatch for %s", ChecksumsName, name)
		}
		files[name] = sum
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", ChecksumsName, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s: no checksum entries", ChecksumsName)
	}
	return &ChecksumReport{Path: checksumPath, Files: files}, nil
}

// Metadata mirrors the GoReleaser metadata.json release asset.
type Metadata struct {
	ProjectName string `json:"project_name"`
	Tag         string `json:"tag"`
	PreviousTag string `json:"previous_tag"`
	Version     string `json:"version"`
	Commit      string `json:"commit"`
	Date        string `json:"date"`
}

// Expectation describes the release identity expected in a dist directory.
type Expectation struct {
	Version string
	Tag     string
	Commit  string
}

// DistReport summarizes a verified GoReleaser dist directory.
type DistReport struct {
	Version   string
	Archives  []*ArchiveInfo
	Checksums *ChecksumReport
	Metadata  Metadata
}

// VerifyDist verifies every supported archive, checksums.txt, and metadata.json.
func VerifyDist(distDir string, expect Expectation) (*DistReport, error) {
	if !versionPattern.MatchString(expect.Version) {
		return nil, fmt.Errorf("invalid expected release version %q", expect.Version)
	}
	tag := expect.Tag
	if tag == "" {
		tag = "v" + expect.Version
	}
	if expect.Commit != "" && !commitPattern.MatchString(expect.Commit) {
		return nil, fmt.Errorf("invalid expected release commit %q", expect.Commit)
	}
	info, err := os.Stat(distDir)
	if err != nil {
		return nil, fmt.Errorf("stat dist directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("dist path %s is not a directory", distDir)
	}

	report := &DistReport{Version: expect.Version}
	expectedNames := make(map[string]bool, len(supportedTargets))
	for _, target := range supportedTargets {
		name := ArchiveName(expect.Version, target)
		expectedNames[name] = true
		archivePath := filepath.Join(distDir, name)
		archive, err := VerifyArchive(archivePath)
		if err != nil {
			return nil, err
		}
		if archive.Version != expect.Version || archive.OS != target.OS || archive.Arch != target.Arch {
			return nil, fmt.Errorf("archive %s identity mismatch", name)
		}
		report.Archives = append(report.Archives, archive)
	}

	checksums, err := VerifyChecksums(distDir)
	if err != nil {
		return nil, err
	}
	if len(checksums.Files) != len(expectedNames) {
		return nil, fmt.Errorf("%s lists %d files; expected %d archives", ChecksumsName, len(checksums.Files), len(expectedNames))
	}
	for name, sum := range checksums.Files {
		if !expectedNames[name] {
			return nil, fmt.Errorf("%s lists unexpected file %q", ChecksumsName, name)
		}
		for _, archive := range report.Archives {
			if archive.Name == name && archive.SHA256 != sum {
				return nil, fmt.Errorf("%s checksum disagrees with archive %s", ChecksumsName, name)
			}
		}
	}
	report.Checksums = checksums

	metadata, err := VerifyMetadata(distDir, Expectation{Version: expect.Version, Tag: tag, Commit: expect.Commit})
	if err != nil {
		return nil, err
	}
	report.Metadata = metadata
	return report, nil
}

// VerifyMetadata validates metadata.json project, version, tag, and commit.
func VerifyMetadata(distDir string, expect Expectation) (Metadata, error) {
	metadataPath := filepath.Join(distDir, MetadataName)
	data, err := readSmallRegularFile(metadataPath, maxManifestFileSize)
	if err != nil {
		return Metadata{}, err
	}
	var metadata Metadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return Metadata{}, fmt.Errorf("%s: invalid JSON: %w", MetadataName, err)
	}
	if metadata.ProjectName != ProjectName {
		return Metadata{}, fmt.Errorf("%s: project_name %q != %q", MetadataName, metadata.ProjectName, ProjectName)
	}
	if metadata.Version != expect.Version {
		return Metadata{}, fmt.Errorf("%s: version %q != %q", MetadataName, metadata.Version, expect.Version)
	}
	tag := expect.Tag
	if tag == "" {
		tag = "v" + expect.Version
	}
	if metadata.Tag != tag {
		return Metadata{}, fmt.Errorf("%s: tag %q != %q", MetadataName, metadata.Tag, tag)
	}
	if !commitPattern.MatchString(metadata.Commit) {
		return Metadata{}, fmt.Errorf("%s: invalid commit %q", MetadataName, metadata.Commit)
	}
	if expect.Commit != "" && metadata.Commit != expect.Commit {
		return Metadata{}, fmt.Errorf("%s: commit %q != %q", MetadataName, metadata.Commit, expect.Commit)
	}
	return metadata, nil
}

// SmokeArchive verifies an archive, extracts its native executable, and runs
// its version and help commands.
func SmokeArchive(ctx context.Context, archivePath, expectedVersion string) error {
	archive, err := VerifyArchive(archivePath)
	if err != nil {
		return err
	}
	expectedVersion = strings.TrimPrefix(strings.TrimSpace(expectedVersion), "v")
	if expectedVersion != "" && archive.Version != expectedVersion {
		return fmt.Errorf("archive version %q != expected %q", archive.Version, expectedVersion)
	}
	version := archive.Version

	binaryName := BinaryName(archive.OS)
	binaryBytes, err := readMemberBytes(archivePath, archive.Format, binaryName)
	if err != nil {
		return err
	}
	if len(binaryBytes) == 0 {
		return fmt.Errorf("archive %s has empty executable %q", archive.Name, binaryName)
	}

	tempDir, err := os.MkdirTemp("", "freshayes-releasecheck-*")
	if err != nil {
		return fmt.Errorf("create smoke temp directory: %w", err)
	}
	defer os.RemoveAll(tempDir)

	binaryPath := filepath.Join(tempDir, binaryName)
	if err := os.WriteFile(binaryPath, binaryBytes, 0o755); err != nil {
		return fmt.Errorf("extract smoke executable: %w", err)
	}
	if err := os.Chmod(binaryPath, 0o755); err != nil {
		return fmt.Errorf("mark smoke executable executable: %w", err)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	versionOut, err := runSmokeCommand(runCtx, tempDir, binaryPath, "--version")
	if err != nil {
		return err
	}
	got := strings.TrimSpace(versionOut)
	want := ProjectName + " " + version
	if got != want {
		return fmt.Errorf("%s --version = %q; want %q", binaryName, bounded(got), want)
	}

	helpOut, err := runSmokeCommand(runCtx, tempDir, binaryPath, "--help")
	if err != nil {
		return err
	}
	if !strings.Contains(helpOut, "Usage:") || !strings.Contains(helpOut, "review") {
		return fmt.Errorf("%s --help output is missing expected usage text", binaryName)
	}
	return nil
}

func runSmokeCommand(ctx context.Context, dir, binaryPath string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, binaryPath, args...)
	cmd.Dir = dir
	cmd.Env = smokeEnvironment(dir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedBuffer{buffer: &stdout, limit: maxSmokeOutput}
	cmd.Stderr = &limitedBuffer{buffer: &stderr, limit: maxSmokeOutput}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("%s %s cancelled: %w", filepath.Base(binaryPath), strings.Join(args, " "), ctx.Err())
		}
		return "", fmt.Errorf("%s %s failed: %w: %s", filepath.Base(binaryPath), strings.Join(args, " "), err, bounded(strings.TrimSpace(stderr.String())))
	}
	return stdout.String(), nil
}

func smokeEnvironment(tempDir string) []string {
	env := []string{
		"HOME=" + tempDir,
		"USERPROFILE=" + tempDir,
		"TMPDIR=" + tempDir,
		"TEMP=" + tempDir,
		"TMP=" + tempDir,
	}
	for _, key := range []string{"SystemRoot", "WINDIR", "ComSpec", "PATHEXT"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

type limitedBuffer struct {
	buffer *bytes.Buffer
	limit  int
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	remaining := w.limit - w.buffer.Len()
	if remaining > 0 {
		if len(p) > remaining {
			w.buffer.Write(p[:remaining])
		} else {
			w.buffer.Write(p)
		}
	}
	return len(p), nil
}

func readMemberBytes(archivePath, format, memberName string) ([]byte, error) {
	switch format {
	case "tar.gz":
		file, err := os.Open(archivePath)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		gz, err := gzip.NewReader(file)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			header, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("archive %s is missing member %q", filepath.Base(archivePath), memberName)
			}
			if err != nil {
				return nil, err
			}
			if header.Name != memberName {
				continue
			}
			if header.Size < 0 || header.Size > maxMemberSize {
				return nil, fmt.Errorf("member %q has invalid size %d", memberName, header.Size)
			}
			data, err := io.ReadAll(io.LimitReader(tr, maxMemberSize+1))
			if err != nil {
				return nil, err
			}
			if len(data) > maxMemberSize {
				return nil, fmt.Errorf("member %q exceeds size limit", memberName)
			}
			return data, nil
		}
	case "zip":
		reader, err := zip.OpenReader(archivePath)
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		for _, file := range reader.File {
			if file.Name != memberName {
				continue
			}
			rc, err := file.Open()
			if err != nil {
				return nil, err
			}
			data, readErr := io.ReadAll(io.LimitReader(rc, maxMemberSize+1))
			closeErr := rc.Close()
			if readErr != nil {
				return nil, readErr
			}
			if closeErr != nil {
				return nil, closeErr
			}
			if len(data) > maxMemberSize {
				return nil, fmt.Errorf("member %q exceeds size limit", memberName)
			}
			return data, nil
		}
		return nil, fmt.Errorf("archive %s is missing member %q", filepath.Base(archivePath), memberName)
	default:
		return nil, fmt.Errorf("unsupported archive format %q", format)
	}
}

func hashFile(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func readSmallRegularFile(filePath string, limit int64) ([]byte, error) {
	info, err := os.Lstat(filePath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(filePath))
	}
	if info.Size() < 0 || info.Size() > limit {
		return nil, fmt.Errorf("%s has invalid size %d", filepath.Base(filePath), info.Size())
	}
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds size limit", filepath.Base(filePath))
	}
	return data, nil
}

func isLowerHexSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func bounded(value string) string {
	const max = 256
	if len(value) <= max {
		return value
	}
	return value[:max] + "..."
}
