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
	if plain.Settings.VerifyFindings == nil || *plain.Settings.VerifyFindings {
		t.Fatalf("plain profile verifyFindings = %v, want false", plain.Settings.VerifyFindings)
	}
}
