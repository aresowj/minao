package provider

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/brand"
	"github.com/aresowj/minao/internal/rules"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

func TestLoadPathRulesTrustLayersAndProfileInheritanceData(t *testing.T) {
	temp := t.TempDir()
	personalDir := filepath.Join(temp, "personal")
	projectRoot := filepath.Join(temp, "project")
	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), `{
	  "version": 2,
	  "pathRules": [
	    {"id": "shared", "paths": ["personal/**"], "instructions": "personal shared rule"},
	    {"id": "tests", "paths": ["**/*_test.go"], "instructions": "personal tests rule"}
	  ]
	}`)
	writeTestFile(t, projectConfigPath(projectRoot), `{
	  "version": 2,
	  "pathRules": [
	    {"id": "shared", "paths": ["project/**"], "instructions": "project shared rule"},
	    {"id": "migrations", "paths": ["db/migrations/**"], "instructions": "Check forward-only migrations."}
	  ]
	}`)

	trusted, err := Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        projectRoot,
		TrustProjectConfig: true,
	})
	if err != nil {
		t.Fatalf("Load trusted project: %v", err)
	}
	if len(trusted.PathRules) != 3 {
		t.Fatalf("trusted path rules = %+v", trusted.PathRules)
	}
	// Personal order is inherited; the project layer replaces "shared" in
	// place and appends "migrations".
	wantIDs := []string{"shared", "tests", "migrations"}
	for i, id := range wantIDs {
		if trusted.PathRules[i].ID != id {
			t.Fatalf("rule[%d] = %q, want %q (%+v)", i, trusted.PathRules[i].ID, id, trusted.PathRules)
		}
	}
	if trusted.PathRules[0].Paths[0] != "project/**" || trusted.PathRules[0].Instructions != "project shared rule" {
		t.Fatalf("project layer did not replace shared rule: %+v", trusted.PathRules[0])
	}

	untrusted, err := Load(LoadOptions{ConfigDir: personalDir, ProjectRoot: projectRoot})
	if err != nil {
		t.Fatalf("Load untrusted project: %v", err)
	}
	if len(untrusted.PathRules) != 2 || untrusted.PathRules[0].ID != "shared" || untrusted.PathRules[0].Paths[0] != "personal/**" {
		t.Fatalf("untrusted project path rules leaked: %+v", untrusted.PathRules)
	}

	// A separate trusted root is read instead of the workspace checkout.
	policyRoot := filepath.Join(temp, "policy")
	writeTestFile(t, projectConfigPath(policyRoot), `{
	  "version": 2,
	  "pathRules": [
	    {"id": "sensitive", "paths": [".github/workflows/**"], "instructions": "Review workflow permissions."}
	  ]
	}`)
	ci, err := Load(LoadOptions{
		ConfigDir:          emptyConfigDir(t),
		ProjectRoot:        projectRoot,
		TrustedRoot:        policyRoot,
		TrustProjectConfig: true,
		CI:                 true,
	})
	if err != nil {
		t.Fatalf("Load CI policy root: %v", err)
	}
	if len(ci.PathRules) != 1 || ci.PathRules[0].ID != "sensitive" {
		t.Fatalf("CI path rules = %+v", ci.PathRules)
	}

	localTrusted, err := Load(LoadOptions{
		ConfigDir:   emptyConfigDir(t),
		ProjectRoot: projectRoot,
		TrustedRoot: policyRoot,
	})
	if err != nil {
		t.Fatalf("Load local trusted root: %v", err)
	}
	if len(localTrusted.PathRules) != 1 || localTrusted.PathRules[0].ID != "sensitive" {
		t.Fatalf("local trusted root path rules = %+v", localTrusted.PathRules)
	}
}

func pathRuleJSON(prefix string, count int) string {
	var b strings.Builder
	b.WriteString(`{"version":2,"pathRules":[`)
	for i := 0; i < count; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":"%s-%02d","paths":["services/payments/**"],"instructions":"%s instruction %d"}`, prefix, i, prefix, i)
	}
	b.WriteString(`]}`)
	return b.String()
}

func TestLoadMergedPathRulesAllowsEffective64AndBoundsLayers(t *testing.T) {
	temp := t.TempDir()
	personalDir := filepath.Join(temp, "personal")
	projectRoot := filepath.Join(temp, "project")
	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), pathRuleJSON("personal", 20))
	writeTestFile(t, projectConfigPath(projectRoot), pathRuleJSON("project", 20))
	cfg, err := Load(LoadOptions{ConfigDir: personalDir, ProjectRoot: projectRoot, TrustProjectConfig: true})
	if err != nil {
		t.Fatalf("Load 40 merged rules: %v", err)
	}
	if len(cfg.PathRules) != 40 {
		t.Fatalf("merged 40 rules len = %d", len(cfg.PathRules))
	}

	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), pathRuleJSON("personal", 32))
	writeTestFile(t, projectConfigPath(projectRoot), pathRuleJSON("project", 32))
	cfg, err = Load(LoadOptions{ConfigDir: personalDir, ProjectRoot: projectRoot, TrustProjectConfig: true})
	if err != nil {
		t.Fatalf("Load 64 merged rules: %v", err)
	}
	if len(cfg.PathRules) != rules.MaxEffectiveRules {
		t.Fatalf("merged 64 rules len = %d", len(cfg.PathRules))
	}

	writeTestFile(t, filepath.Join(projectRoot, ".minao", "config.json"), pathRuleJSON("project", 33))
	if _, err := Load(LoadOptions{ConfigDir: personalDir, ProjectRoot: projectRoot, TrustProjectConfig: true}); err == nil || !strings.Contains(err.Error(), "at most 32") {
		t.Fatalf("per-layer 33 rules error = %v", err)
	}
}

func TestLoadRejectsSelectedProfileInheritingBeyondEffectivePathRuleLimit(t *testing.T) {
	temp := t.TempDir()
	personalDir := filepath.Join(temp, "personal")
	projectRoot := filepath.Join(temp, "project")
	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), pathRuleJSON("personal", 32))
	profileField := `"profiles":{"overflow":{"pathRules":[{"id":"overflow","paths":["extra/**"],"instructions":"extra rule"}]}}`
	selectedDoc := strings.TrimSuffix(pathRuleJSON("project", 32), "}") +
		`,"profile":"overflow",` + profileField + `}`
	writeTestFile(t, projectConfigPath(projectRoot), selectedDoc)
	if _, err := Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        projectRoot,
		TrustProjectConfig: true,
	}); err == nil || !strings.Contains(err.Error(), `selected profile "overflow"`) ||
		!strings.Contains(err.Error(), "at most 64") {
		t.Fatalf("Load overflowing selected profile error = %v, want effective limit", err)
	}

	unselectedDoc := strings.TrimSuffix(pathRuleJSON("project", 32), "}") + `,` + profileField + `}`
	writeTestFile(t, projectConfigPath(projectRoot), unselectedDoc)
	cfg, err := Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        projectRoot,
		TrustProjectConfig: true,
	})
	if err != nil {
		t.Fatalf("Load unselected overflowing profile: %v", err)
	}
	if _, err := cfg.ApplyExplicit(Settings{Profile: "overflow"}); err == nil ||
		!strings.Contains(err.Error(), "at most 64") {
		t.Fatalf("ApplyExplicit overflowing profile error = %v, want effective limit", err)
	}
	cfg.Settings.Profile = "overflow"
	if _, ok, err := cfg.SelectedProfile(); err == nil || ok ||
		!strings.Contains(err.Error(), "at most 64") {
		t.Fatalf("SelectedProfile overflowing profile error = %v, ok=%v", err, ok)
	}
}

func TestPathRulesStrictValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		want string
	}{
		{
			name: "v1 rejected",
			doc:  `{"version":1,"pathRules":[{"id":"go","paths":["**/*.go"],"instructions":"x"}]}`,
			want: "pathRules require config version 2",
		},
		{
			name: "unversioned empty key rejected",
			doc:  `{"pathRules":[]}`,
			want: "pathRules require config version 2",
		},
		{
			name: "unknown rule field",
			doc:  `{"version":2,"pathRules":[{"id":"go","paths":["**/*.go"],"instructions":"x","run":"go test"}]}`,
			want: "unknown field",
		},
		{
			name: "executable shaped field rejected",
			doc:  `{"version":2,"pathRules":[{"id":"go","paths":["**/*.go"],"instructions":"x","command":"rm -rf /"}]}`,
			want: "unknown field",
		},
		{
			name: "duplicate rule id",
			doc:  `{"version":2,"pathRules":[{"id":"go","paths":["**/*.go"],"instructions":"x"},{"id":"go","paths":["**/*.ts"],"instructions":"y"}]}`,
			want: "duplicate rule id",
		},
		{
			name: "invalid pattern",
			doc:  `{"version":2,"pathRules":[{"id":"go","paths":["../secret/**"],"instructions":"x"}]}`,
			want: "'.' or '..'",
		},
		{
			name: "empty instructions",
			doc:  `{"version":2,"pathRules":[{"id":"go","paths":["**/*.go"],"instructions":"   "}]}`,
			want: "instructions must not be empty",
		},
		{
			name: "too many rules",
			doc:  `{"version":2,"pathRules":[` + strings.Repeat(`{"id":"r","paths":["a"],"instructions":"x"},`, 32) + `{"id":"r2","paths":["b"],"instructions":"y"}]}`,
			want: "at most 32",
		},
		{
			name: "profile invalid rule",
			doc:  `{"version":2,"profiles":{"secure":{"pathRules":[{"id":"secure","paths":["/abs/**"],"instructions":"x"}]}}}`,
			want: "without leading or trailing",
		},
		{
			name: "profile unknown rule field",
			doc:  `{"version":2,"profiles":{"secure":{"pathRules":[{"id":"secure","paths":["a/**"],"instructions":"x","hook":"x"}]}}}`,
			want: "unknown field",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, projectConfigPath(root), tc.doc)
			_, err := Load(LoadOptions{
				ConfigDir:          emptyConfigDir(t),
				ProjectRoot:        root,
				TrustProjectConfig: true,
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestProfileResolveClonesAndValidatesPathRules(t *testing.T) {
	reg, err := DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	profile := ReviewProfile{
		PathRules: []rules.Rule{
			{ID: "go", Paths: []string{"**/*.go"}, ExcludePaths: []string{"**/*_test.go"}, Instructions: "Check Go code."},
		},
	}
	resolved, err := ResolveProfile(reg, profile)
	if err != nil {
		t.Fatalf("ResolveProfile: %v", err)
	}
	if len(resolved.PathRules) != 1 || resolved.PathRules[0].ID != "go" {
		t.Fatalf("resolved path rules = %+v", resolved.PathRules)
	}
	resolved.PathRules[0].Paths[0] = "mutated/**"
	if profile.PathRules[0].Paths[0] != "**/*.go" {
		t.Fatal("ResolveProfile aliased input path rules")
	}
	cloned := resolved.Clone()
	cloned.PathRules[0].Instructions = "changed"
	if resolved.PathRules[0].Instructions != "Check Go code." {
		t.Fatal("ResolvedProfile.Clone aliased path rules")
	}

	invalid := profile
	invalid.PathRules = []rules.Rule{{ID: "go", Paths: []string{"a/../b"}, Instructions: "x"}}
	if _, err := ResolveProfile(reg, invalid); err == nil || !strings.Contains(err.Error(), "pathRules[0]") {
		t.Fatalf("ResolveProfile invalid rules = %v", err)
	}
}

func TestPathRulesSchemaValidation(t *testing.T) {
	schemaData, err := os.ReadFile(filepath.Join("..", "..", "schemas", "config.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft2020
	if err := compiler.AddResource("config.schema.json", strings.NewReader(string(schemaData))); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("config.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	validate := func(doc string) error {
		var value any
		if err := json.Unmarshal([]byte(doc), &value); err != nil {
			return err
		}
		return schema.Validate(value)
	}
	valid := []string{
		`{"version":2,"pathRules":[{"id":"go-module","paths":["services/payments/**","**/*.go"],"excludePaths":["**/*_test.go"],"instructions":"Check module boundaries."}]}`,
		`{"version":2,"profiles":{"security":{"pathRules":[{"id":"auth","paths":["internal/auth/**"],"instructions":"Check authorization."}]}}}`,
	}
	for _, doc := range valid {
		if err := validate(doc); err != nil {
			t.Fatalf("schema rejected valid document %s: %v", doc, err)
		}
	}
	invalid := []string{
		`{"version":1,"pathRules":[]}`,
		`{"pathRules":[{"id":"x","paths":["a"],"instructions":"b"}]}`,
		`{"version":2,"pathRules":[{"id":"x","paths":["a"],"instructions":"b","command":"sh"}]}`,
		`{"version":2,"pathRules":[{"id":"x","paths":[],"instructions":"b"}]}`,
		`{"version":2,"pathRules":[{"id":"x","paths":["a"]}]}`,
		`{"version":2,"pathRules":[{"id":"x","paths":["a"],"instructions":""}]}`,
		`{"version":2,"pathRules":[{"id":"x","paths":["` + strings.Repeat("a", 257) + `"],"instructions":"b"}]}`,
		`{"version":2,"pathRules":[{"id":"Bad","paths":["a"],"instructions":"b"}]}`,
	}
	for _, doc := range invalid {
		if err := validate(doc); err == nil {
			t.Fatalf("schema accepted invalid document %s", doc)
		}
	}
}
