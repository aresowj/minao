package policy

import (
	"reflect"
	"strings"
	"testing"
)

func TestNormalizeShellPermissionsModesAndOrderLocal(t *testing.T) {
	valid := []struct {
		name     string
		mode     string
		commands []string
		wantMode string
		wantCmds []string
	}{
		{name: "blank mode", mode: "", wantMode: ""},
		{name: "whitespace mode", mode: " \t ", wantMode: ""},
		{name: "read-only", mode: "read-only", wantMode: "read-only"},
		{name: "trimmed explicit read-only", mode: " read-only ", wantMode: "read-only"},
		{name: "full", mode: "full", wantMode: "full"},
		{
			name:     "allowlist trims and preserves order",
			mode:     " allowlist ",
			commands: []string{" go test * ", "npm run lint", "git status *"},
			wantMode: "allowlist",
			wantCmds: []string{"go test *", "npm run lint", "git status *"},
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			mode, commands, err := NormalizeShellPermissions(tc.mode, tc.commands)
			if err != nil {
				t.Fatalf("NormalizeShellPermissions: %v", err)
			}
			if mode != tc.wantMode {
				t.Fatalf("mode = %q, want %q", mode, tc.wantMode)
			}
			if !reflect.DeepEqual(commands, tc.wantCmds) {
				t.Fatalf("commands = %v, want %v", commands, tc.wantCmds)
			}
		})
	}
}

func TestNormalizeShellPermissionsBoundsLocal(t *testing.T) {
	maxCommands := make([]string, 64)
	for i := range maxCommands {
		maxCommands[i] = "go test *"
	}
	mode, commands, err := NormalizeShellPermissions("allowlist", maxCommands)
	if err != nil {
		t.Fatalf("64 commands rejected: %v", err)
	}
	if mode != "allowlist" || len(commands) != 64 || commands[0] != "go test *" || commands[63] != "go test *" {
		t.Fatalf("64 commands normalized = %q, %d entries", mode, len(commands))
	}

	tooMany := append(append([]string(nil), maxCommands...), "go test *")
	if _, _, err := NormalizeShellPermissions("allowlist", tooMany); err == nil ||
		err.Error() != "permissions.allowedCommands must contain at most 64 entries" {
		t.Fatalf("65 commands error = %v", err)
	}

	maxChars := strings.Repeat("é", 256)
	mode, commands, err = NormalizeShellPermissions("allowlist", []string{maxChars})
	if err != nil {
		t.Fatalf("256 Unicode characters rejected: %v", err)
	}
	if mode != "allowlist" || len(commands) != 1 || commands[0] != maxChars {
		t.Fatalf("256-character command = %q, %d entries", mode, len(commands))
	}
	tooLong := strings.Repeat("é", 257)
	if _, _, err := NormalizeShellPermissions("allowlist", []string{tooLong}); err == nil ||
		err.Error() != "permissions.allowedCommands[0] must be at most 256 characters" {
		t.Fatalf("257 Unicode characters error = %v", err)
	}
}

func TestNormalizeShellPermissionsErrorsLocal(t *testing.T) {
	cases := []struct {
		name     string
		mode     string
		commands []string
		want     string
	}{
		{"unknown mode", "sandbox", nil, "permissions.shell must be read-only, allowlist, or full"},
		{"unknown padded mode", " sandbox ", nil, "permissions.shell must be read-only, allowlist, or full"},
		{"allowlist missing commands", "allowlist", nil, "permissions.allowedCommands must not be empty when shell is \"allowlist\""},
		{"allowlist empty commands", "allowlist", nil, "permissions.allowedCommands must not be empty when shell is \"allowlist\""},
		{"blank mode with commands", "", []string{"go test *"}, "permissions.allowedCommands requires shell \"allowlist\""},
		{"read-only with commands", "read-only", []string{"go test *"}, "permissions.allowedCommands requires shell \"allowlist\""},
		{"full with commands", "full", []string{"go test *"}, "permissions.allowedCommands requires shell \"allowlist\""},
		{"control character before trimming", "allowlist", []string{"\tgo test *"}, "permissions.allowedCommands[0] contains control characters"},
		{"newline before trimming", "allowlist", []string{"\n go test * "}, "permissions.allowedCommands[0] contains control characters"},
		{"delete character", "allowlist", []string{"go test *\x7f"}, "permissions.allowedCommands[0] contains control characters"},
		{"empty command", "allowlist", []string{"   "}, "permissions.allowedCommands[0] must not be empty"},
		{"second command empty", "allowlist", []string{"go test *", " "}, "permissions.allowedCommands[1] must not be empty"},
		{"parenthesis", "allowlist", []string{"echo (x)"}, "permissions.allowedCommands[0] must not contain '(', ')', or ':'"},
		{"colon", "allowlist", []string{"go test:*"}, "permissions.allowedCommands[0] must not contain '(', ')', or ':'"},
		{"wildcard only", "allowlist", []string{"*"}, "permissions.allowedCommands[0] must not be wildcard-only; use shell \"full\" for unrestricted shell"},
		{"padded wildcard only", "allowlist", []string{"  *  "}, "permissions.allowedCommands[0] must not be wildcard-only; use shell \"full\" for unrestricted shell"},
		{"spaced wildcards only", "allowlist", []string{"* * *"}, "permissions.allowedCommands[0] must not be wildcard-only; use shell \"full\" for unrestricted shell"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode, commands, err := NormalizeShellPermissions(tc.mode, tc.commands)
			if err == nil {
				t.Fatalf("NormalizeShellPermissions(%q, %q) succeeded: %q, %v", tc.mode, tc.commands, mode, commands)
			}
			if err.Error() != tc.want {
				t.Fatalf("error = %q, want %q", err.Error(), tc.want)
			}
			if mode != "" || commands != nil {
				t.Fatalf("invalid result = %q, %v; want empty", mode, commands)
			}
		})
	}
}
