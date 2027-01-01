package policy

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	maxShellAllowedCommands     = 64
	maxShellAllowedCommandChars = 256
)

// NormalizeShellPermissions trims and validates trusted review shell
// permissions shared by provider configuration and backend adapters. Shell
// must be "", "read-only", "allowlist", or "full"; an allowlist requires
// between 1 and 64 bounded command patterns and every other mode must not
// carry allowedCommands. An unspecified mode stays "" so callers can apply
// their own default, distinct from an explicit "read-only".
func NormalizeShellPermissions(shellMode string, commands []string) (string, []string, error) {
	mode := strings.TrimSpace(shellMode)
	switch mode {
	case "", "read-only", "allowlist", "full":
	default:
		return "", nil, fmt.Errorf("permissions.shell must be read-only, allowlist, or full")
	}
	if len(commands) > maxShellAllowedCommands {
		return "", nil, fmt.Errorf("permissions.allowedCommands must contain at most %d entries", maxShellAllowedCommands)
	}
	var cleaned []string
	if len(commands) > 0 {
		cleaned = make([]string, 0, len(commands))
		for i, raw := range commands {
			if containsShellControlChar(raw) {
				return "", nil, fmt.Errorf("permissions.allowedCommands[%d] contains control characters", i)
			}
			command := strings.TrimSpace(raw)
			if command == "" {
				return "", nil, fmt.Errorf("permissions.allowedCommands[%d] must not be empty", i)
			}
			if utf8.RuneCountInString(command) > maxShellAllowedCommandChars {
				return "", nil, fmt.Errorf("permissions.allowedCommands[%d] must be at most %d characters", i, maxShellAllowedCommandChars)
			}
			if strings.ContainsAny(command, "():") {
				return "", nil, fmt.Errorf("permissions.allowedCommands[%d] must not contain '(', ')', or ':'", i)
			}
			if isWildcardOnlyCommand(command) {
				return "", nil, fmt.Errorf("permissions.allowedCommands[%d] must not be wildcard-only; use shell \"full\" for unrestricted shell", i)
			}
			cleaned = append(cleaned, command)
		}
	}
	switch mode {
	case "allowlist":
		if len(cleaned) == 0 {
			return "", nil, fmt.Errorf("permissions.allowedCommands must not be empty when shell is \"allowlist\"")
		}
	default:
		if len(cleaned) > 0 {
			return "", nil, fmt.Errorf("permissions.allowedCommands requires shell \"allowlist\"")
		}
		cleaned = nil
	}
	return mode, cleaned, nil
}

func isWildcardOnlyCommand(command string) bool {
	for _, r := range command {
		if r != '*' && r != ' ' && r != '\t' {
			return false
		}
	}
	return command != ""
}

func containsShellControlChar(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
