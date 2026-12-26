package releasecheck

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

type fixtureMember struct {
	Name     string
	Mode     fs.FileMode
	Content  []byte
	Typeflag byte
	Linkname string
}

var fixtureTime = time.Unix(1700000000, 0).UTC()

func fixtureMembers(goos string) []fixtureMember {
	return []fixtureMember{
		{Name: BinaryName(goos), Mode: 0o755, Content: []byte("fake freshayes executable\n")},
		{Name: ReadmeMember, Mode: 0o644, Content: []byte("# freshayes\n\nFixture README.\n")},
		{Name: TrustedActionMember, Mode: 0o644, Content: []byte("name: Run Claude review\ninputs:\n  auth-mode:\nruns:\n  using: composite\n")},
		{Name: ConsumerTemplateMember, Mode: 0o644, Content: []byte("name: On-Demand PR Review\non:\n  workflow_dispatch:\njobs:\n")},
	}
}

func cloneMembers(in []fixtureMember) []fixtureMember {
	out := make([]fixtureMember, len(in))
	copy(out, in)
	return out
}

func writeTarGzFixture(t *testing.T, archivePath string, members []fixtureMember) {
	t.Helper()
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("create %s: %v", archivePath, err)
	}
	gz := gzip.NewWriter(file)
	tw := tar.NewWriter(gz)
	for _, member := range members {
		typeflag := member.Typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		mode := member.Mode
		if mode == 0 {
			mode = 0o644
		}
		size := int64(len(member.Content))
		if typeflag != tar.TypeReg && typeflag != tar.TypeRegA {
			size = 0
		}
		header := &tar.Header{
			Name:     member.Name,
			Mode:     int64(mode.Perm()),
			Size:     size,
			Typeflag: typeflag,
			Linkname: member.Linkname,
			ModTime:  fixtureTime,
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatalf("tar header %s: %v", member.Name, err)
		}
		if size > 0 {
			if _, err := tw.Write(member.Content); err != nil {
				t.Fatalf("tar content %s: %v", member.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
}

func writeZipFixture(t *testing.T, archivePath string, members []fixtureMember) {
	t.Helper()
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("create %s: %v", archivePath, err)
	}
	zw := zip.NewWriter(file)
	for _, member := range members {
		mode := member.Mode
		if mode == 0 {
			mode = 0o644
		}
		header := &zip.FileHeader{Name: member.Name, Method: zip.Deflate}
		header.SetMode(mode)
		writer, err := zw.CreateHeader(header)
		if err != nil {
			t.Fatalf("zip header %s: %v", member.Name, err)
		}
		if _, err := writer.Write(member.Content); err != nil {
			t.Fatalf("zip content %s: %v", member.Name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
}

func writeFixtureArchive(t *testing.T, dir, version string, target Target, members []fixtureMember) string {
	t.Helper()
	archivePath := filepath.Join(dir, ArchiveName(version, target))
	if target.OS == "windows" {
		writeZipFixture(t, archivePath, members)
	} else {
		writeTarGzFixture(t, archivePath, members)
	}
	return archivePath
}

func fileSHA256(t *testing.T, filePath string) string {
	t.Helper()
	data, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("read %s: %v", filePath, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestArchiveNamesAndMembers(t *testing.T) {
	wantNames := map[Target]string{
		{OS: "linux", Arch: "amd64"}:   "freshayes_1.2.3_linux_amd64.tar.gz",
		{OS: "linux", Arch: "arm64"}:   "freshayes_1.2.3_linux_arm64.tar.gz",
		{OS: "darwin", Arch: "amd64"}:  "freshayes_1.2.3_darwin_amd64.tar.gz",
		{OS: "darwin", Arch: "arm64"}:  "freshayes_1.2.3_darwin_arm64.tar.gz",
		{OS: "windows", Arch: "amd64"}: "freshayes_1.2.3_windows_amd64.zip",
		{OS: "windows", Arch: "arm64"}: "freshayes_1.2.3_windows_arm64.zip",
	}
	targets := SupportedTargets()
	if len(targets) != len(wantNames) {
		t.Fatalf("supported targets = %d; want %d", len(targets), len(wantNames))
	}
	for _, target := range targets {
		name := ArchiveName("1.2.3", target)
		if name != wantNames[target] {
			t.Errorf("ArchiveName(%+v) = %q; want %q", target, name, wantNames[target])
		}
		version, goos, goarch, format, err := ParseArchiveName(name)
		if err != nil {
			t.Fatalf("ParseArchiveName(%q): %v", name, err)
		}
		if version != "1.2.3" || goos != target.OS || goarch != target.Arch || format != ArchiveFormat(target.OS) {
			t.Errorf("ParseArchiveName(%q) = %s %s %s %s", name, version, goos, goarch, format)
		}
	}

	for _, bad := range []string{
		"freshayes_1.2.3_windows_amd64.tar.gz",
		"freshayes_1.2.3_linux_amd64.zip",
		"freshayes_v1.2.3_linux_amd64.tar.gz",
		"freshayes_1.2.3_linux_386.tar.gz",
		"other_1.2.3_linux_amd64.tar.gz",
		"freshayes_1.2.3_linux_amd64.rar",
		"freshayes_1.2.3_linux_amd64_.tar.gz",
		"freshayes_1.2.3_../amb_lin.tar.gz",
	} {
		if _, _, _, _, err := ParseArchiveName(bad); err == nil {
			t.Errorf("ParseArchiveName(%q) succeeded; want error", bad)
		}
	}

	if got := BinaryName("windows"); got != "freshayes.exe" {
		t.Errorf("BinaryName(windows) = %q", got)
	}
	if got := BinaryName("linux"); got != "freshayes" {
		t.Errorf("BinaryName(linux) = %q", got)
	}
	linuxMembers := RequiredMembers("linux")
	wantLinux := []string{BinaryName("linux"), ReadmeMember, TrustedActionMember, ConsumerTemplateMember}
	if !reflect.DeepEqual(sortedCopy(linuxMembers), sortedCopy(wantLinux)) {
		t.Errorf("RequiredMembers(linux) = %v; want %v", linuxMembers, wantLinux)
	}
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func TestVerifyArchiveAllTargets(t *testing.T) {
	const version = "1.2.3"
	dir := t.TempDir()
	for _, target := range SupportedTargets() {
		archivePath := writeFixtureArchive(t, dir, version, target, fixtureMembers(target.OS))
		info, err := VerifyArchive(archivePath)
		if err != nil {
			t.Fatalf("VerifyArchive(%s): %v", target, err)
		}
		if info.Version != version || info.OS != target.OS || info.Arch != target.Arch {
			t.Errorf("archive info = %+v", info)
		}
		if info.Format != ArchiveFormat(target.OS) {
			t.Errorf("format = %q; want %q", info.Format, ArchiveFormat(target.OS))
		}
		if info.SHA256 != fileSHA256(t, archivePath) {
			t.Errorf("archive sha256 mismatch for %s", target)
		}
		var names []string
		for _, member := range info.Members {
			names = append(names, member.Name)
		}
		if !reflect.DeepEqual(names, RequiredMembers(target.OS)) {
			t.Errorf("members = %v; want %v", names, RequiredMembers(target.OS))
		}
	}
}

func findMember(members []fixtureMember, name string) *fixtureMember {
	for i := range members {
		if members[i].Name == name {
			return &members[i]
		}
	}
	return nil
}

func removeMember(members []fixtureMember, name string) []fixtureMember {
	var out []fixtureMember
	for _, member := range members {
		if member.Name != name {
			out = append(out, member)
		}
	}
	return out
}

func TestVerifyArchiveRejectsInvalidArchives(t *testing.T) {
	const version = "1.2.3"
	target := Target{OS: "linux", Arch: "amd64"}
	base := fixtureMembers(target.OS)

	missing := removeMember(base, TrustedActionMember)
	extra := append(cloneMembers(base), fixtureMember{Name: "secret.txt", Mode: 0o644, Content: []byte("x")})
	nonExec := cloneMembers(base)
	findMember(nonExec, BinaryName("linux")).Mode = 0o644
	emptyBinary := cloneMembers(base)
	findMember(emptyBinary, BinaryName("linux")).Content = nil
	emptyReadme := cloneMembers(base)
	findMember(emptyReadme, ReadmeMember).Content = []byte{}
	badAction := cloneMembers(base)
	findMember(badAction, TrustedActionMember).Content = []byte("not an action")
	badTemplate := cloneMembers(base)
	findMember(badTemplate, ConsumerTemplateMember).Content = []byte("not a template")
	badReadme := cloneMembers(base)
	findMember(badReadme, ReadmeMember).Content = []byte("no heading")
	traversal := append(cloneMembers(base), fixtureMember{Name: "../evil", Mode: 0o644, Content: []byte("x")})
	absolute := append(cloneMembers(base), fixtureMember{Name: "/etc/passwd", Mode: 0o644, Content: []byte("x")})
	backslash := append(cloneMembers(base), fixtureMember{Name: `actions\claude\action.yml`, Mode: 0o644, Content: []byte("x")})
	duplicate := append(cloneMembers(base), base[0])

	cases := []struct {
		name    string
		members []fixtureMember
	}{
		{name: "missing member", members: missing},
		{name: "unexpected member", members: extra},
		{name: "non-executable binary", members: nonExec},
		{name: "empty binary", members: emptyBinary},
		{name: "empty readme", members: emptyReadme},
		{name: "action marker", members: badAction},
		{name: "template marker", members: badTemplate},
		{name: "readme marker", members: badReadme},
		{name: "traversal", members: traversal},
		{name: "absolute", members: absolute},
		{name: "backslash", members: backslash},
		{name: "duplicate", members: duplicate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			archivePath := writeFixtureArchive(t, dir, version, target, tc.members)
			if _, err := VerifyArchive(archivePath); err == nil {
				t.Fatalf("VerifyArchive succeeded for %s", tc.name)
			}
		})
	}

	t.Run("symlink tar member", func(t *testing.T) {
		dir := t.TempDir()
		members := append(cloneMembers(base), fixtureMember{
			Name:     "link",
			Mode:     0o777,
			Typeflag: tar.TypeSymlink,
			Linkname: BinaryName("linux"),
		})
		archivePath := writeFixtureArchive(t, dir, version, target, members)
		if _, err := VerifyArchive(archivePath); err == nil {
			t.Fatal("VerifyArchive accepted a symlink member")
		}
	})

	t.Run("zip path traversal", func(t *testing.T) {
		dir := t.TempDir()
		winTarget := Target{OS: "windows", Arch: "amd64"}
		members := append(cloneMembers(fixtureMembers(winTarget.OS)), fixtureMember{Name: "../evil", Mode: 0o644, Content: []byte("x")})
		archivePath := writeFixtureArchive(t, dir, version, winTarget, members)
		if _, err := VerifyArchive(archivePath); err == nil {
			t.Fatal("VerifyArchive accepted a zip traversal member")
		}
	})

	t.Run("missing archive", func(t *testing.T) {
		if _, err := VerifyArchive(filepath.Join(t.TempDir(), "freshayes_1.2.3_linux_amd64.tar.gz")); err == nil {
			t.Fatal("VerifyArchive succeeded for a missing file")
		}
	})
}

func writeChecksumsFile(t *testing.T, dir string, lines []string) {
	t.Helper()
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, ChecksumsName), []byte(content), 0o644); err != nil {
		t.Fatalf("write checksums: %v", err)
	}
}

func writeFileAndHash(t *testing.T, dir, name string, content []byte) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func TestVerifyChecksums(t *testing.T) {
	t.Run("valid with CRLF and blank line", func(t *testing.T) {
		dir := t.TempDir()
		sumA := writeFileAndHash(t, dir, "a.bin", []byte("alpha"))
		sumB := writeFileAndHash(t, dir, "b.bin", []byte("beta"))
		content := sumA + "  a.bin\r\n" + sumB + "  b.bin\r\n\r\n"
		if err := os.WriteFile(filepath.Join(dir, ChecksumsName), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		report, err := VerifyChecksums(dir)
		if err != nil {
			t.Fatalf("VerifyChecksums: %v", err)
		}
		if report.Files["a.bin"] != sumA || report.Files["b.bin"] != sumB {
			t.Errorf("report = %+v", report.Files)
		}
	})

	validCases := []struct {
		name string
		line string
	}{
		{name: "mismatch", line: strings.Repeat("0", 64) + "  a.bin"},
		{name: "missing file", line: strings.Repeat("a", 64) + "  missing.bin"},
		{name: "single space", line: strings.Repeat("a", 64) + " a.bin"},
		{name: "uppercase hex", line: strings.Repeat("A", 64) + "  a.bin"},
		{name: "path name", line: strings.Repeat("a", 64) + "  ../a.bin"},
		{name: "nested name", line: strings.Repeat("a", 64) + "  dir/a.bin"},
		{name: "short line", line: "abc  a.bin"},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFileAndHash(t, dir, "a.bin", []byte("alpha"))
			writeChecksumsFile(t, dir, []string{tc.line})
			if _, err := VerifyChecksums(dir); err == nil {
				t.Fatalf("VerifyChecksums accepted %s", tc.name)
			}
		})
	}

	t.Run("duplicate entry", func(t *testing.T) {
		dir := t.TempDir()
		sum := writeFileAndHash(t, dir, "a.bin", []byte("alpha"))
		writeChecksumsFile(t, dir, []string{sum + "  a.bin", sum + "  a.bin"})
		if _, err := VerifyChecksums(dir); err == nil {
			t.Fatal("VerifyChecksums accepted duplicate entries")
		}
	})

	t.Run("empty manifest", func(t *testing.T) {
		dir := t.TempDir()
		writeChecksumsFile(t, dir, nil)
		if _, err := VerifyChecksums(dir); err == nil {
			t.Fatal("VerifyChecksums accepted empty manifest")
		}
	})

	t.Run("missing manifest", func(t *testing.T) {
		if _, err := VerifyChecksums(t.TempDir()); err == nil {
			t.Fatal("VerifyChecksums succeeded without checksums.txt")
		}
	})
}

const fixtureVersion = "1.2.3"
const fixtureTag = "v1.2.3"
const fixtureCommit = "0123456789abcdef0123456789abcdef01234567"

func writeFixtureDist(t *testing.T, dir, version, tag, commit string) map[string]*ArchiveInfo {
	t.Helper()
	archives := make(map[string]*ArchiveInfo)
	var lines []string
	for _, target := range SupportedTargets() {
		members := fixtureMembers(target.OS)
		archivePath := writeFixtureArchive(t, dir, version, target, members)
		info, err := VerifyArchive(archivePath)
		if err != nil {
			t.Fatalf("fixture archive %s: %v", archivePath, err)
		}
		archives[info.Name] = info
		lines = append(lines, info.SHA256+"  "+info.Name)
	}
	writeChecksumsFile(t, dir, lines)
	metadata := Metadata{
		ProjectName: ProjectName,
		Tag:         tag,
		Version:     version,
		Commit:      commit,
		Date:        "2026-12-26T00:00:00Z",
	}
	data, err := json.Marshal(metadata)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, MetadataName), data, 0o644); err != nil {
		t.Fatalf("write metadata: %v", err)
	}
	return archives
}

func TestVerifyDist(t *testing.T) {
	t.Run("SHA-256 commit", func(t *testing.T) {
		dir := t.TempDir()
		commit := strings.Repeat("a", 64)
		writeFixtureDist(t, dir, fixtureVersion, fixtureTag, commit)
		if _, err := VerifyDist(dir, Expectation{Version: fixtureVersion, Tag: fixtureTag, Commit: commit}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("valid", func(t *testing.T) {
		dir := t.TempDir()
		writeFixtureDist(t, dir, fixtureVersion, fixtureTag, fixtureCommit)
		report, err := VerifyDist(dir, Expectation{Version: fixtureVersion, Tag: fixtureTag, Commit: fixtureCommit})
		if err != nil {
			t.Fatalf("VerifyDist: %v", err)
		}
		if len(report.Archives) != len(SupportedTargets()) {
			t.Errorf("archives = %d", len(report.Archives))
		}
		if len(report.Checksums.Files) != len(SupportedTargets()) {
			t.Errorf("checksums = %d", len(report.Checksums.Files))
		}
		if report.Metadata.Commit != fixtureCommit || report.Metadata.Tag != fixtureTag {
			t.Errorf("metadata = %+v", report.Metadata)
		}
	})

	t.Run("default tag", func(t *testing.T) {
		dir := t.TempDir()
		writeFixtureDist(t, dir, fixtureVersion, fixtureTag, fixtureCommit)
		if _, err := VerifyDist(dir, Expectation{Version: fixtureVersion}); err != nil {
			t.Fatalf("VerifyDist with default tag: %v", err)
		}
	})

	t.Run("tampered archive", func(t *testing.T) {
		dir := t.TempDir()
		writeFixtureDist(t, dir, fixtureVersion, fixtureTag, fixtureCommit)
		name := ArchiveName(fixtureVersion, Target{OS: "linux", Arch: "amd64"})
		if err := os.WriteFile(filepath.Join(dir, name), []byte("tampered"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyDist(dir, Expectation{Version: fixtureVersion}); err == nil {
			t.Fatal("VerifyDist accepted a tampered archive")
		}
	})

	t.Run("missing archive", func(t *testing.T) {
		dir := t.TempDir()
		writeFixtureDist(t, dir, fixtureVersion, fixtureTag, fixtureCommit)
		name := ArchiveName(fixtureVersion, Target{OS: "darwin", Arch: "arm64"})
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyDist(dir, Expectation{Version: fixtureVersion}); err == nil {
			t.Fatal("VerifyDist accepted a missing archive")
		}
	})

	t.Run("unexpected checksum entry", func(t *testing.T) {
		dir := t.TempDir()
		writeFixtureDist(t, dir, fixtureVersion, fixtureTag, fixtureCommit)
		sum := writeFileAndHash(t, dir, "extra.bin", []byte("extra"))
		checksumPath := filepath.Join(dir, ChecksumsName)
		existing, err := os.ReadFile(checksumPath)
		if err != nil {
			t.Fatal(err)
		}
		updated := append(existing, []byte(sum+"  extra.bin\n")...)
		if err := os.WriteFile(checksumPath, updated, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyDist(dir, Expectation{Version: fixtureVersion}); err == nil {
			t.Fatal("VerifyDist accepted an unexpected checksum entry")
		}
	})

	metadataCases := []struct {
		name     string
		metadata Metadata
		expect   Expectation
	}{
		{
			name:     "wrong version",
			metadata: Metadata{ProjectName: ProjectName, Tag: fixtureTag, Version: "9.9.9", Commit: fixtureCommit},
			expect:   Expectation{Version: fixtureVersion},
		},
		{
			name:     "wrong tag",
			metadata: Metadata{ProjectName: ProjectName, Tag: "v9.9.9", Version: fixtureVersion, Commit: fixtureCommit},
			expect:   Expectation{Version: fixtureVersion},
		},
		{
			name:     "wrong project",
			metadata: Metadata{ProjectName: "other", Tag: fixtureTag, Version: fixtureVersion, Commit: fixtureCommit},
			expect:   Expectation{Version: fixtureVersion},
		},
		{
			name:     "invalid commit",
			metadata: Metadata{ProjectName: ProjectName, Tag: fixtureTag, Version: fixtureVersion, Commit: "short"},
			expect:   Expectation{Version: fixtureVersion},
		},
		{
			name:     "wrong commit",
			metadata: Metadata{ProjectName: ProjectName, Tag: fixtureTag, Version: fixtureVersion, Commit: fixtureCommit},
			expect:   Expectation{Version: fixtureVersion, Commit: strings.Repeat("f", 40)},
		},
		{
			name:     "wrong expect tag",
			metadata: Metadata{ProjectName: ProjectName, Tag: fixtureTag, Version: fixtureVersion, Commit: fixtureCommit},
			expect:   Expectation{Version: fixtureVersion, Tag: "v2.0.0"},
		},
	}
	for _, tc := range metadataCases {
		t.Run("metadata "+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFixtureDist(t, dir, fixtureVersion, fixtureTag, fixtureCommit)
			data, err := json.Marshal(tc.metadata)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, MetadataName), data, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := VerifyDist(dir, tc.expect); err == nil {
				t.Fatalf("VerifyDist accepted metadata case %s", tc.name)
			}
		})
	}

	t.Run("missing metadata", func(t *testing.T) {
		dir := t.TempDir()
		writeFixtureDist(t, dir, fixtureVersion, fixtureTag, fixtureCommit)
		if err := os.Remove(filepath.Join(dir, MetadataName)); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyDist(dir, Expectation{Version: fixtureVersion}); err == nil {
			t.Fatal("VerifyDist accepted missing metadata")
		}
	})

	t.Run("invalid expected version", func(t *testing.T) {
		if _, err := VerifyDist(t.TempDir(), Expectation{Version: "bad/version"}); err == nil {
			t.Fatal("VerifyDist accepted invalid version")
		}
	})

	t.Run("dist path not directory", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "dist")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyDist(file, Expectation{Version: fixtureVersion}); err == nil {
			t.Fatal("VerifyDist accepted a file as dist")
		}
	})
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test file path")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

func TestSmokeArchiveRealBinary(t *testing.T) {
	root := repoRoot(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("go tool unavailable for native smoke test: %v", err)
	}
	target := Target{OS: runtime.GOOS, Arch: runtime.GOARCH}
	if target.OS != "linux" && target.OS != "darwin" && target.OS != "windows" {
		t.Skipf("unsupported host OS %s", target.OS)
	}
	if target.Arch != "amd64" && target.Arch != "arm64" {
		t.Skipf("unsupported host architecture %s", target.Arch)
	}

	dir := t.TempDir()
	binaryPath := filepath.Join(dir, BinaryName(target.OS))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const smokeVersion = "1.2.3"
	config, err := os.ReadFile(filepath.Join(root, ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	_, flags, ok := strings.Cut(strings.ReplaceAll(string(config), "\r\n", "\n"), "ldflags:\n      - ")
	if !ok {
		t.Fatal("missing release linker flags")
	}
	flags, _, _ = strings.Cut(flags, "\n")
	flags = strings.ReplaceAll(strings.TrimSpace(flags), "{{ .Version }}", smokeVersion)
	build := exec.CommandContext(ctx, goBin, "build", "-trimpath", "-ldflags", flags, "-o", binaryPath, "./cmd/freshayes")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build for smoke fixture: %v: %s", err, output)
	}
	binaryBytes, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	read := func(rel string) []byte {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		return data
	}
	members := []fixtureMember{
		{Name: BinaryName(target.OS), Mode: 0o755, Content: binaryBytes},
		{Name: ReadmeMember, Mode: 0o644, Content: read(ReadmeMember)},
		{Name: TrustedActionMember, Mode: 0o644, Content: read(TrustedActionMember)},
		{Name: ConsumerTemplateMember, Mode: 0o644, Content: read(ConsumerTemplateMember)},
	}
	archivePath := writeFixtureArchive(t, dir, smokeVersion, target, members)
	if err := SmokeArchive(ctx, archivePath, smokeVersion); err != nil {
		t.Fatalf("SmokeArchive: %v", err)
	}
	if err := SmokeArchive(ctx, archivePath, "9.9.9"); err == nil {
		t.Fatal("SmokeArchive accepted an expected version mismatch")
	}
}

func TestReleaseDistribution(t *testing.T) {
	distDir := strings.TrimSpace(os.Getenv("FRESHAYES_DIST_DIR"))
	required := os.Getenv("FRESHAYES_VERIFY_RELEASE") == "1"
	if distDir == "" {
		if required {
			t.Fatal("FRESHAYES_DIST_DIR is required when FRESHAYES_VERIFY_RELEASE=1")
		}
		t.Skip("set FRESHAYES_DIST_DIR to verify a GoReleaser dist directory")
	}
	version := strings.TrimPrefix(strings.TrimSpace(os.Getenv("FRESHAYES_RELEASE_VERSION")), "v")
	if version == "" {
		t.Fatal("FRESHAYES_RELEASE_VERSION is required with FRESHAYES_DIST_DIR")
	}
	tag := strings.TrimSpace(os.Getenv("FRESHAYES_RELEASE_TAG"))
	commit := strings.TrimSpace(os.Getenv("FRESHAYES_RELEASE_COMMIT"))
	if required && commit == "" {
		t.Fatal("FRESHAYES_RELEASE_COMMIT is required when FRESHAYES_VERIFY_RELEASE=1")
	}
	if _, err := VerifyDist(distDir, Expectation{Version: version, Tag: tag, Commit: commit}); err != nil {
		t.Fatal(err)
	}
}

func TestNativeArchiveSmoke(t *testing.T) {
	archivePath := strings.TrimSpace(os.Getenv("FRESHAYES_SMOKE_ARCHIVE"))
	required := os.Getenv("FRESHAYES_VERIFY_RELEASE") == "1"
	if archivePath == "" {
		if required {
			t.Fatal("FRESHAYES_SMOKE_ARCHIVE is required when FRESHAYES_VERIFY_RELEASE=1")
		}
		t.Skip("set FRESHAYES_SMOKE_ARCHIVE to smoke a native release archive")
	}
	version := strings.TrimSpace(os.Getenv("FRESHAYES_SMOKE_VERSION"))
	if version == "" {
		t.Fatal("FRESHAYES_SMOKE_VERSION is required with FRESHAYES_SMOKE_ARCHIVE")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := SmokeArchive(ctx, archivePath, version); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyArchiveErrorBounded(t *testing.T) {
	_, err := VerifyArchive(filepath.Join(t.TempDir(), strings.Repeat("x", 400)+".tar.gz"))
	if err == nil {
		t.Fatal("expected error")
	}
	if len(err.Error()) > 512 {
		t.Fatalf("error is not bounded: %d bytes", len(err.Error()))
	}
}

func TestReadMemberBytesMissing(t *testing.T) {
	dir := t.TempDir()
	archivePath := writeFixtureArchive(t, dir, fixtureVersion, Target{OS: "linux", Arch: "amd64"}, fixtureMembers("linux"))
	if _, err := readMemberBytes(archivePath, "tar.gz", "missing"); err == nil {
		t.Fatal("readMemberBytes succeeded for missing member")
	}
	if _, err := readMemberBytes(archivePath, "rar", "freshayes"); err == nil {
		t.Fatal("readMemberBytes succeeded for unsupported format")
	}
	if _, err := VerifyArchive(filepath.Join(dir, "freshayes_1.2.3_linux_amd64.zip")); err == nil {
		t.Fatal("VerifyArchive succeeded for wrong format name")
	}
}

func TestValidateMemberNameErrors(t *testing.T) {
	for _, name := range []string{"", "a/../b", "a/./b", "../a", "/a", `a\b`, "C:evil", "a/", "."} {
		if _, err := validateMemberName(name); err == nil {
			t.Errorf("validateMemberName(%q) succeeded", name)
		}
	}
	if _, err := validateMemberName("actions/claude/action.yml"); err != nil {
		t.Errorf("validateMemberName rejected valid path: %v", err)
	}
}

func TestBoundedTruncates(t *testing.T) {
	input := bytes.Repeat([]byte("a"), 300)
	out := bounded(string(input))
	if len(out) != 259 || !strings.HasSuffix(out, "...") {
		t.Fatalf("bounded = %d bytes %q", len(out), out)
	}
}
