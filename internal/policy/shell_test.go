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

func TestNormalizeShellPermissionsUnspecifiedIsNotExplicitOverrideLocal(t *testing.T) {
	blankMode, blankCommands, err := NormalizeShellPermissions("", nil)
	if err != nil {
		t.Fatalf("blank mode: %v", err)
	}
	explicitMode, explicitCommands, err := NormalizeShellPermissions("read-only", nil)
	if err != nil {
		t.Fatalf("explicit read-only: %v", err)
	}
	if blankMode != "" || len(blankCommands) != 0 {
		t.Fatalf("blank permissions = %q, %v; want unspecified mode", blankMode, blankCommands)
	}
	if explicitMode != "read-only" || len(explicitCommands) != 0 {
		t.Fatalf("explicit permissions = %q, %v; want read-only", explicitMode, explicitCommands)
	}
	if blankMode == explicitMode {
		t.Fatal("unspecified mode must remain distinct from explicit read-only override")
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
		{
			name: "unknown mode",
			mode: "sandbox",
			want: "permissions.shell must be read-only, allowlist, or full",
		},
		{
			name: "unknown padded mode",
			mode: " sandbox ",
			want: "permissions.shell must be read-only, allowlist, or full",
		},
		{
			name: "allowlist missing commands",
			mode: "allowlist",
			want: "permissions.allowedCommands must not be empty when shell is \"allowlist\"",
		},
		{
			name: "allowlist empty commands",
			mode: "allowlist",
			want: "permissions.allowedCommands must not be empty when shell is \"allowlist\"",
		},
		{
			name:     "blank mode with commands",
			mode:     "",
			commands: []string{"go test *"},
			want:     "permissions.allowedCommands requires shell \"allowlist\"",
		},
		{
			name:     "read-only with commands",
			mode:     "read-only",
			commands: []string{"go test *"},
			want:     "permissions.allowedCommands requires shell \"allowlist\"",
		},
		{
			name:     "full with commands",
			mode:     "full",
			commands: []string{"go test *"},
			want:     "permissions.allowedCommands requires shell \"allowlist\"",
		},
		{
			name:     "control character before trimming",
			mode:     "allowlist",
			commands: []string{"\tgo test *"},
			want:     "permissions.allowedCommands[0] contains control characters",
		},
		{
			name:     "newline before trimming",
			mode:     "allowlist",
			commands: []string{"\n go test * "},
			want:     "permissions.allowedCommands[0] contains control characters",
		},
		{
			name:     "delete character",
			mode:     "allowlist",
			commands: []string{"go test *\x7f"},
			want:     "permissions.allowedCommands[0] contains control characters",
		},
		{
			name:     "empty command",
			mode:     "allowlist",
			commands: []string{"   "},
			want:     "permissions.allowedCommands[0] must not be empty",
		},
		{
			name:     "second command empty",
			mode:     "allowlist",
			commands: []string{"go test *", " "},
			want:     "permissions.allowedCommands[1] must not be empty",
		},
		{
			name:     "parenthesis",
			mode:     "allowlist",
			commands: []string{"echo (x)"},
			want:     "permissions.allowedCommands[0] must not contain '(', ')', or ':'",
		},
		{
			name:     "colon",
			mode:     "allowlist",
			commands: []string{"go test:*"},
			want:     "permissions.allowedCommands[0] must not contain '(', ')', or ':'",
		},
		{
			name:     "wildcard only",
			mode:     "allowlist",
			commands: []string{"*"},
			want:     "permissions.allowedCommands[0] must not be wildcard-only; use shell \"full\" for unrestricted shell",
		},
		{
			name:     "padded wildcard only",
			mode:     "allowlist",
			commands: []string{"  *  "},
			want:     "permissions.allowedCommands[0] must not be wildcard-only; use shell \"full\" for unrestricted shell",
		},
		{
			name:     "spaced wildcards only",
			mode:     "allowlist",
			commands: []string{"* * *"},
			want:     "permissions.allowedCommands[0] must not be wildcard-only; use shell \"full\" for unrestricted shell",
		},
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
