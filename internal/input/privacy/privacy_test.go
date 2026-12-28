package privacy

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPathClassificationCoversSecretsAndGeneratedPaths(t *testing.T) {
	for _, tc := range []struct {
		path   string
		isDir  bool
		silent bool
		reason string
	}{
		{path: ".env.local", reason: "secret file"},
		{path: "config/.env.production", reason: "secret file"},
		{path: ".env.example"},
		{path: ".env.sample"},
		{path: ".env.template"},
		{path: ".env.example", isDir: true, reason: "secret directory"},
		{path: ".env.example/notes.txt", reason: "secret directory"},
		{path: ".env.sample/notes.txt", reason: "secret directory"},
		{path: ".ssh/config", reason: "secret directory"},
		{path: "nested/.aws/credentials", reason: "secret directory"},
		{path: "secrets/prod.txt", reason: "secret directory"},
		{path: "credentials/config.yaml", reason: "secret directory"},
		{path: "secret/data.txt", reason: "secret directory"},
		{path: "nested/.env/config", reason: "secret directory"},
		{path: "server.pem", reason: "secret file"},
		{path: "id_rsa", reason: "secret file"},
		{path: "nested/auth.json", reason: "secret file"},
		{path: "build/out.js", reason: "excluded directory"},
		{path: "node_modules/pkg/index.js", reason: "excluded directory"},
		{path: "build"},
		{path: "target"},
		{path: "coverage"},
		{path: ".ssh"},
		{path: "build", isDir: true, reason: "excluded directory"},
		{path: "target", isDir: true, reason: "excluded directory"},
		{path: "coverage", isDir: true, reason: "excluded directory"},
		{path: ".ssh", isDir: true, reason: "secret directory"},
		{path: ".git/config", silent: true, reason: "repository metadata"},
	} {
		decision := ClassifyPath(tc.path, tc.isDir)
		if decision.Excluded != (tc.reason != "" || tc.silent) {
			t.Errorf("ClassifyPath(%q) excluded = %v, want reason %q/silent %v", tc.path, decision.Excluded, tc.reason, tc.silent)
		}
		if decision.Silent != tc.silent || decision.Reason != tc.reason {
			t.Errorf("ClassifyPath(%q) = %+v, want reason %q silent %v", tc.path, decision, tc.reason, tc.silent)
		}
	}
	if decision := ClassifySensitivePath("/home/user/build/app/notes.txt", false); decision.Excluded {
		t.Fatalf("host ancestor generated directory must not exclude explicit path: %+v", decision)
	}
	if decision := ClassifySensitivePath("/home/user/secrets/app/notes.txt", false); !decision.Excluded || decision.Reason != "secret directory" {
		t.Fatalf("secret path component should be excluded: %+v", decision)
	}
	if decision := ClassifyPath("build/app/notes.txt", false); !decision.Excluded {
		t.Fatalf("relative generated directory should be excluded: %+v", decision)
	}
}

func TestPathClassificationPreservesRawBackslashesAndDotDotComponents(t *testing.T) {
	for _, path := range []string{
		`secrets/..\..\notes.txt`,
		`secrets/../notes.txt`,
		`secrets/..\nested/notes.txt`,
	} {
		decision := ClassifyPath(path, false)
		if !decision.Excluded || decision.Reason != "secret directory" {
			t.Errorf("ClassifyPath(%q) = %+v, want secret directory exclusion", path, decision)
		}
		if decision := ClassifySensitivePath("/tmp/root/"+path, false); !decision.Excluded || decision.Reason != "secret directory" {
			t.Errorf("ClassifySensitivePath(%q) = %+v, want secret directory exclusion", path, decision)
		}
	}
	if decision := ClassifyPath(`not-secrets/..\..\notes.txt`, false); decision.Excluded {
		t.Fatalf("ordinary backslash filename was excluded: %+v", decision)
	}

	policy, err := NewPolicy([]string{"private/**", "secrets/"})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	for _, path := range []string{
		`private/..\..\notes.txt`,
		`secrets/..\..\notes.txt`,
	} {
		if !policy.Excluded(path, false) {
			t.Errorf("trusted exclusion bypassed by %q", path)
		}
	}
}

func TestParseExclusionLinesPreservesEscapedTrailingSpaces(t *testing.T) {
	parsed, err := ParseExclusionLines("foo\\ \nbar\n")
	if err != nil {
		t.Fatalf("ParseExclusionLines: %v", err)
	}
	if len(parsed) != 2 || parsed[0] != "foo\\ " || parsed[1] != "bar" {
		t.Fatalf("parsed patterns = %q", parsed)
	}
	normalized, err := NormalizeExclusions([]string{"foo\\ ", " bar "})
	if err != nil {
		t.Fatalf("NormalizeExclusions: %v", err)
	}
	if len(normalized) != 2 || normalized[0] != "foo\\ " || normalized[1] != "bar" {
		t.Fatalf("normalized patterns = %q", normalized)
	}
	policy, err := NewPolicy(parsed)
	if err != nil {
		t.Fatalf("NewPolicy escaped trailing space: %v", err)
	}
	if !policy.Excluded("foo ", false) {
		t.Fatal("escaped trailing-space pattern did not match literal trailing space")
	}
	if policy.Excluded("foo", false) {
		t.Fatal("escaped trailing-space pattern matched without trailing space")
	}
}

func TestPolicyExclusionsOnlyNarrow(t *testing.T) {
	policy, err := NewPolicy([]string{"docs/private/**", "*.log", "secrets/", "!keep.txt"})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	for _, path := range []string{"docs/private/a.md", "nested/debug.log", "secrets/token.txt", ".env.local", "build/out.js"} {
		if !policy.DecidePath(path, false).Excluded {
			t.Errorf("expected %q excluded", path)
		}
	}
	for _, path := range []string{"docs/public/a.md", "keep.txt", "nested/keep.txt"} {
		if policy.DecidePath(path, false).Excluded {
			t.Errorf("expected %q collected", path)
		}
	}
	if _, err := NewPolicy([]string{"{a,b}.txt"}); err == nil {
		t.Fatal("invalid brace pattern should fail validation")
	}
	if _, err := NewPolicy([]string{"bad\x00pattern"}); err == nil {
		t.Fatal("NUL pattern should fail validation")
	}
	parsed, err := ParseExclusionLines("# comment\n\n*.tmp\n!keep.tmp\n/root-only/\n")
	if err != nil {
		t.Fatalf("ParseExclusionLines: %v", err)
	}
	if strings.Join(parsed, ",") != "*.tmp,/root-only/" {
		t.Fatalf("parsed patterns = %v", parsed)
	}
}

func TestRedactContentRemovesAssignmentsTokensAndDeletedLines(t *testing.T) {
	const secret = "synthetic-super-secret-value-42"
	input := strings.Join([]string{
		"API_KEY=" + secret,
		`config: {"password": "` + secret + `"}`,
		"Authorization: Bearer " + secret,
		"https://user:" + secret + "@example.test/path",
		"-DEEPSEEK_API_KEY=" + secret,
		"+safe_function()",
		"-----BEGIN RSA PRIVATE KEY-----",
		secret,
		"-----END RSA PRIVATE KEY-----",
		"ghp_abcdefghijklmnopqrstuvwxyz",
	}, "\n")
	redacted, changed := RedactContent(input)
	if !changed {
		t.Fatal("expected redaction")
	}
	if strings.Contains(redacted, secret) || strings.Contains(redacted, "abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("sensitive value leaked:\n%s", redacted)
	}
	for _, want := range []string{"API_KEY=[REDACTED]", "password", "https://[REDACTED]@", "+safe_function()"} {
		if !strings.Contains(redacted, want) {
			t.Fatalf("redacted content missing %q:\n%s", want, redacted)
		}
	}
	again, changedAgain := RedactContent(redacted)
	if changedAgain || again != redacted {
		t.Fatalf("RedactContent is not idempotent: changed=%v\nfirst:\n%s\nsecond:\n%s", changedAgain, redacted, again)
	}
}

func TestRedactContentCoversPGPPrivateKeyBlocksAndIncompleteInput(t *testing.T) {
	const secret = "synthetic-pgp-key-material-789"
	complete := "before\n-----BEGIN PGP PRIVATE KEY BLOCK-----\n" + secret + "\n-----END PGP PRIVATE KEY BLOCK-----\nafter\n"
	redacted, changed := RedactContent(complete)
	if !changed || strings.Contains(redacted, secret) {
		t.Fatalf("complete PGP block leaked: %q (changed=%v)", redacted, changed)
	}
	if !strings.Contains(redacted, "[REDACTED PRIVATE KEY]") || !strings.Contains(redacted, "before") || !strings.Contains(redacted, "after") {
		t.Fatalf("complete PGP redaction = %q", redacted)
	}
	incomplete := "prefix\n-----BEGIN PGP PRIVATE KEY BLOCK-----\n" + secret + "\nmissing end"
	redacted, changed = RedactContent(incomplete)
	if !changed || strings.Contains(redacted, secret) {
		t.Fatalf("incomplete PGP block leaked: %q (changed=%v)", redacted, changed)
	}
	if !strings.Contains(redacted, "[REDACTED PRIVATE KEY]") || !strings.Contains(redacted, "prefix") {
		t.Fatalf("incomplete PGP redaction = %q", redacted)
	}
}

func TestRedactionPreservesLineStructureAndDiffPrefixes(t *testing.T) {
	const secret = "synthetic-line-structure-secret-654"
	content := "before\n-----BEGIN PGP PRIVATE KEY BLOCK-----\n" + secret + "\n-----END PGP PRIVATE KEY BLOCK-----\nafter\n"
	redacted, changed := RedactContent(content)
	if !changed || strings.Contains(redacted, secret) {
		t.Fatalf("redaction failed: changed=%v output=%q", changed, redacted)
	}
	if strings.Count(redacted, "\n") != strings.Count(content, "\n") {
		t.Fatalf("redaction changed line counts: before=%d after=%d\n%s",
			strings.Count(content, "\n"), strings.Count(redacted, "\n"), redacted)
	}
	if !strings.Contains(redacted, "after") || !strings.Contains(redacted, "[REDACTED PRIVATE KEY]") {
		t.Fatalf("redacted content = %q", redacted)
	}
	if again, changedAgain := RedactContent(redacted); changedAgain || again != redacted {
		t.Fatalf("line-preserving redaction is not idempotent: changed=%v\n%s", changedAgain, again)
	}

	diff := "diff --git a/key.txt b/key.txt\n" +
		"--- a/key.txt\n" +
		"+++ b/key.txt\n" +
		"@@ -0,0 +1,5 @@\n" +
		"+before\n" +
		"+-----BEGIN PGP PRIVATE KEY BLOCK-----\n" +
		"+" + secret + "\n" +
		"+-----END PGP PRIVATE KEY BLOCK-----\n" +
		"+after\n"
	redactedDiff, changed := RedactDiff(diff)
	if !changed || strings.Contains(redactedDiff, secret) {
		t.Fatalf("diff redaction failed: changed=%v output=%q", changed, redactedDiff)
	}
	if strings.Count(redactedDiff, "\n") != strings.Count(diff, "\n") {
		t.Fatalf("diff line counts changed:\n%s", redactedDiff)
	}
	_, body, found := strings.Cut(redactedDiff, "@@ -0,0 +1,5 @@\n")
	if !found {
		t.Fatalf("diff header lost:\n%s", redactedDiff)
	}
	bodyLines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	if len(bodyLines) != 5 {
		t.Fatalf("diff body lines = %d, want 5:\n%s", len(bodyLines), redactedDiff)
	}
	for _, line := range bodyLines {
		if !strings.HasPrefix(line, "+") {
			t.Fatalf("diff body line lost prefix: %q", line)
		}
	}
	if !strings.Contains(redactedDiff, "+[REDACTED PRIVATE KEY]") || !strings.Contains(redactedDiff, "+after") {
		t.Fatalf("diff redaction malformed:\n%s", redactedDiff)
	}
}

func TestRedactContentSingleLinePrivateKeyBlockAndOtherSecrets(t *testing.T) {
	const keyMaterial = "synthetic-inline-key-material-111"
	const apiSecret = "synthetic-inline-api-secret-222"
	const passwordSecret = "synthetic-inline-password-secret-333"
	input := `{"private_key":"-----BEGIN PRIVATE KEY-----` + keyMaterial + `-----END PRIVATE KEY-----","api_key":"` + apiSecret + `","password":"` + passwordSecret + `"}`
	redacted, changed := RedactContent(input)
	if !changed {
		t.Fatal("expected inline private key and sibling secrets to be redacted")
	}
	for _, secret := range []string{keyMaterial, apiSecret, passwordSecret} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("inline redaction leaked %q: %q", secret, redacted)
		}
	}
	if !strings.Contains(redacted, "[REDACTED") {
		t.Fatalf("inline redaction missing marker: %q", redacted)
	}
	if again, changedAgain := RedactContent(redacted); changedAgain || again != redacted {
		t.Fatalf("inline redaction is not idempotent: changed=%v\n%s", changedAgain, again)
	}

	plain := "before -----BEGIN PGP PRIVATE KEY BLOCK-----" + keyMaterial + "-----END PGP PRIVATE KEY BLOCK----- after API_KEY=" + apiSecret
	redacted, changed = RedactContent(plain)
	if !changed || strings.Contains(redacted, keyMaterial) || strings.Contains(redacted, apiSecret) {
		t.Fatalf("inline block or sibling secret leaked: %q", redacted)
	}
	if !strings.Contains(redacted, "[REDACTED PRIVATE KEY]") || !strings.Contains(redacted, "API_KEY=[REDACTED]") ||
		!strings.Contains(redacted, "before") || !strings.Contains(redacted, "after") {
		t.Fatalf("inline block redaction altered surrounding content: %q", redacted)
	}
}

func TestRedactContentUnquotedValuesWithSpacesAndShortAuthSchemes(t *testing.T) {
	const passwordSecret = "synthetic-yaml-passphrase-111"
	const apiSecret = "synthetic-yaml-api-value-222"
	const basicSecret = "xy"
	input := strings.Join([]string{
		"password: " + passwordSecret + " with spaces in value",
		"api_key = " + apiSecret + " trailing value",
		"authorization: Bearer ab",
		"proxy-authorization: Basic " + basicSecret,
		"keep: safe value",
	}, "\n")
	redacted, changed := RedactContent(input)
	if !changed {
		t.Fatal("expected unquoted sensitive values to be redacted")
	}
	for _, secret := range []string{"with spaces in value", "trailing value", "Bearer ab", "Basic xy", passwordSecret, apiSecret} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("unquoted redaction leaked %q: %q", secret, redacted)
		}
	}
	for _, want := range []string{
		"password: [REDACTED]",
		"api_key = [REDACTED]",
		"authorization: [REDACTED]",
		"proxy-authorization: [REDACTED]",
		"keep: safe value",
	} {
		if !strings.Contains(redacted, want) {
			t.Fatalf("unquoted redaction missing %q: %q", want, redacted)
		}
	}
	if again, changedAgain := RedactContent(redacted); changedAgain || again != redacted {
		t.Fatalf("unquoted redaction is not idempotent: changed=%v\n%s", changedAgain, again)
	}
}

func TestSanitizePreviewRespectsTinyBudgetsAndUTF8Boundaries(t *testing.T) {
	content := strings.Repeat("é", 32) + "\nAPI_KEY=synthetic-preview-secret-444\n" + strings.Repeat("🙂", 16)
	markerLen := len("[preview truncated]")
	for _, limit := range []int{1, 2, 3, 4, 5, 7, 10, markerLen - 1, markerLen, markerLen + 1, 21} {
		preview, changed := SanitizePreview(content, limit)
		if len(preview) > limit {
			t.Fatalf("SanitizePreview(limit=%d) returned %d bytes: %q", limit, len(preview), preview)
		}
		if !utf8.ValidString(preview) {
			t.Fatalf("SanitizePreview(limit=%d) returned invalid UTF-8: %q", limit, preview)
		}
		if !changed {
			t.Fatalf("SanitizePreview(limit=%d) did not report truncation/redaction", limit)
		}
		if strings.Contains(preview, "synthetic-preview-secret-444") {
			t.Fatalf("SanitizePreview(limit=%d) leaked secret: %q", limit, preview)
		}
	}
	preview, _ := SanitizePreview(strings.Repeat("🙂", 20), 7)
	if len(preview) > 7 || !utf8.ValidString(preview) {
		t.Fatalf("multibyte preview boundary = %q (%d bytes)", preview, len(preview))
	}
}

func TestSanitizePreviewBoundsAndEscapes(t *testing.T) {
	content := "line\x1b[31m\nAPI_KEY=preview-secret-value\n" + strings.Repeat("a", 500)
	preview, _ := SanitizePreview(content, 64)
	if strings.Contains(preview, "preview-secret-value") || strings.ContainsRune(preview, '\x1b') {
		t.Fatalf("unsafe preview: %q", preview)
	}
	if len(preview) > 128 {
		t.Fatalf("preview not bounded: %d bytes", len(preview))
	}
}

func TestRedactContentUnquotedValuesWithQuotesAndPunctuation(t *testing.T) {
	const secret = "synthetic-delimiter-secret-555"
	input := strings.Join([]string{
		`password: foo"bar`,
		"password: foo,bar",
		"password: foo;bar(baz)",
		`authorization: Bearer ab"cd`,
		"authorization: Basic xy,zw",
		`password: [REDACTED]"` + secret,
		`skipped sensitive-content Git path "API_KEY=[REDACTED]"`,
	}, "\n")
	redacted, changed := RedactContent(input)
	if !changed {
		t.Fatal("expected quote/punctuation values to be redacted")
	}
	for _, leaked := range []string{`foo"bar`, "foo,bar", "foo;bar(baz)", `ab"cd`, "xy,zw", secret} {
		if strings.Contains(redacted, leaked) {
			t.Fatalf("redaction leaked %q: %q", leaked, redacted)
		}
	}
	lines := strings.Split(redacted, "\n")
	for i, want := range []string{
		"password: [REDACTED]",
		"password: [REDACTED]",
		"password: [REDACTED]",
		"authorization: [REDACTED]",
		"authorization: [REDACTED]",
		"password: [REDACTED]",
		`skipped sensitive-content Git path "API_KEY=[REDACTED]"`,
	} {
		if i >= len(lines) || lines[i] != want {
			t.Fatalf("line %d = %q, want %q\nfull:\n%s", i, lines[i], want, redacted)
		}
	}
	if again, changedAgain := RedactContent(redacted); changedAgain || again != redacted {
		t.Fatalf("quote/punctuation redaction is not idempotent: changed=%v\n%s", changedAgain, again)
	}
}
