package provider

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/brand"
)

func TestVerifyFindingsRequiresV2AndMergesWithPrecedence(t *testing.T) {
	for _, value := range []string{"true", "false"} {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, brand.ConfigFileName), `{
		  "version": 1,
		  "provider": "deepseek",
		  "model": "deepseek/deepseek-flash",
		  "verifyFindings": `+value+`
		}`)
		_, err := Load(LoadOptions{ConfigDir: dir})
		if err == nil || !strings.Contains(err.Error(), "verifyFindings requires config version 2") {
			t.Fatalf("v1 verifyFindings=%s err = %v", value, err)
		}
	}

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, brand.ConfigFileName), `{
	  "version": 2,
	  "profile": "verified",
	  "profiles": {
	    "verified": {
	      "provider": "deepseek",
	      "model": "deepseek/deepseek-flash",
	      "verifyFindings": true
	    },
	    "plain": {
	      "provider": "openrouter",
	      "model": "openrouter/deepseek/deepseek-v4.1-flash"
	    }
	  }
	}`)
	cfg, err := Load(LoadOptions{ConfigDir: dir})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Settings.VerifyFindings == nil || !*cfg.Settings.VerifyFindings {
		t.Fatalf("profile verifyFindings = %v, want true", cfg.Settings.VerifyFindings)
	}
	disabled := false
	overridden, err := cfg.ApplyExplicit(Settings{VerifyFindings: &disabled})
	if err != nil {
		t.Fatalf("ApplyExplicit: %v", err)
	}
	if overridden.Settings.VerifyFindings == nil || *overridden.Settings.VerifyFindings {
		t.Fatalf("explicit verifyFindings override = %v, want false", overridden.Settings.VerifyFindings)
	}
	if _, err := Load(LoadOptions{
		ConfigDir: dir,
		Explicit:  Settings{Profile: "plain"},
	}); err != nil {
		t.Fatalf("Load plain profile: %v", err)
	}
	plain, err := Load(LoadOptions{ConfigDir: dir, Explicit: Settings{Profile: "plain"}})
	if err != nil {
		t.Fatalf("Load plain profile: %v", err)
	}
	if plain.Settings.VerifyFindings == nil || !*plain.Settings.VerifyFindings {
		t.Fatalf("plain profile verifyFindings = %v, want inherited true", plain.Settings.VerifyFindings)
	}
	disabledExplicit := false
	explicitOff, err := Load(LoadOptions{ConfigDir: dir, Explicit: Settings{VerifyFindings: &disabledExplicit}})
	if err != nil {
		t.Fatalf("Load explicit false: %v", err)
	}
	if explicitOff.Settings.VerifyFindings == nil || *explicitOff.Settings.VerifyFindings {
		t.Fatalf("explicit false verifyFindings = %v, want false", explicitOff.Settings.VerifyFindings)
	}

	// A lower trusted layer enabling verification is preserved when a higher
	// layer selects a profile that omits verifyFindings.
	personalDir := t.TempDir()
	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), `{
	  "version": 2,
	  "provider": "deepseek",
	  "model": "deepseek/deepseek-flash",
	  "verifyFindings": true
	}`)
	projectRoot := t.TempDir()
	writeTestFile(t, projectConfigPath(projectRoot), `{
	  "version": 2,
	  "profile": "plain",
	  "profiles": {
	    "plain": {
	      "provider": "openrouter",
	      "model": "openrouter/deepseek/deepseek-v4.1-flash"
	    }
	  }
	}`)
	inherited, err := Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        projectRoot,
		TrustProjectConfig: true,
	})
	if err != nil {
		t.Fatalf("Load inherited profile: %v", err)
	}
	if inherited.Settings.VerifyFindings == nil || !*inherited.Settings.VerifyFindings {
		t.Fatalf("selected profile erased inherited verifyFindings: %v", inherited.Settings.VerifyFindings)
	}
	if inherited.Settings.Provider != "openrouter" {
		t.Fatalf("selected profile provider = %q, want openrouter", inherited.Settings.Provider)
	}
}
