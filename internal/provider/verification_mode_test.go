package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/brand"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

func TestVerificationModeConfigValidationAndTrust(t *testing.T) {
	reg := mustDefaultRegistry(t)
	for _, mode := range []string{"fast", "standard", "deep"} {
		resolved, err := ResolveProfile(reg, ReviewProfile{Provider: "deepseek", VerificationMode: strings.ToUpper(mode)})
		if err != nil {
			t.Fatalf("ResolveProfile(%s): %v", mode, err)
		}
		if resolved.VerificationMode != mode {
			t.Fatalf("mode = %q, want %q", resolved.VerificationMode, mode)
		}
		clone := resolved.Clone()
		if clone.VerificationMode != mode {
			t.Fatalf("clone mode = %q", clone.VerificationMode)
		}
	}
	if _, err := ResolveProfile(reg, ReviewProfile{VerificationMode: "thorough"}); err == nil || !strings.Contains(err.Error(), "verificationMode") {
		t.Fatalf("invalid profile mode error = %v", err)
	}

	configDir := t.TempDir()
	writeTestFile(t, filepath.Join(configDir, brand.ConfigFileName), `{
	  "version": 1,
	  "provider": "deepseek",
	  "verificationMode": "fast"
	}`)
	if _, err := Load(LoadOptions{ConfigDir: configDir}); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("v1 verificationMode error = %v", err)
	}

	writeTestFile(t, filepath.Join(configDir, brand.ConfigFileName), `{
	  "version": 2,
	  "provider": "deepseek",
	  "verificationMode": "STANDARD",
	  "profile": "reviewed",
	  "profiles": {
	    "reviewed": {
	      "provider": "deepseek",
	      "model": "deepseek/deepseek-flash",
	      "verificationMode": "deep"
	    }
	  }
	}`)
	loaded, err := Load(LoadOptions{ConfigDir: configDir})
	if err != nil {
		t.Fatalf("Load v2 mode: %v", err)
	}
	if loaded.Settings.VerificationMode != "standard" {
		t.Fatalf("top-level mode = %q", loaded.Settings.VerificationMode)
	}
	active, err := loaded.ActiveProfile()
	if err != nil || active == nil || active.VerificationMode != "deep" {
		t.Fatalf("active profile mode = %+v, %v", active, err)
	}
	explicit, err := loaded.ApplyExplicit(Settings{Profile: "reviewed", VerificationMode: "fast"})
	if err != nil {
		t.Fatalf("ApplyExplicit: %v", err)
	}
	if explicit.Settings.VerificationMode != "fast" {
		t.Fatalf("explicit mode override = %q", explicit.Settings.VerificationMode)
	}
}

func TestVerificationModeSchemaValidation(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "schemas", "config.schema.json")
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("config.schema.json", strings.NewReader(string(data))); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("config.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	valid := []string{
		`{"version":2,"verificationMode":"fast"}`,
		`{"version":2,"profiles":{"p":{"verificationMode":"standard"}}}`,
		`{"version":2,"profiles":{"p":{"verificationMode":"deep"}}}`,
	}
	for _, raw := range valid {
		var doc any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(doc); err != nil {
			t.Errorf("schema rejected %s: %v", raw, err)
		}
	}
	for _, raw := range []string{
		`{"version":1,"verificationMode":"fast"}`,
		`{"version":2,"verificationMode":"thorough"}`,
		`{"version":2,"profiles":{"p":{"verificationMode":"thorough"}}}`,
	} {
		var doc any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(doc); err == nil {
			t.Errorf("schema accepted invalid %s", raw)
		}
	}
}
