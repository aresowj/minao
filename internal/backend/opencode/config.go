package opencode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/review"
)

const (
	// DefaultBinary is the OpenCode CLI executable name.
	DefaultBinary = "opencode"
	// DefaultInstallNpmPackage is the pinned OpenCode CLI package.
	DefaultInstallNpmPackage = "@opencode/cli"
	// DefaultInstallNpmVersion is the exact pinned OpenCode CLI version.
	DefaultInstallNpmVersion = "2.4.2"
	// DefaultMaxSteps bounds the OpenCode build agent step budget.
	DefaultMaxSteps = 20
	// DefaultMaxTimeoutSeconds is the default and maximum attempt timeout.
	DefaultMaxTimeoutSeconds = 1200
	// DefaultMaxInputBytes bounds the composed prompt sent to OpenCode.
	DefaultMaxInputBytes int64 = 2 << 20
	// DefaultMaxImageBytes bounds one image attachment.
	DefaultMaxImageBytes int64 = 5 << 20
	// DefaultReviewTitle is the explicit OpenCode session title for reviews.
	DefaultReviewTitle = "AI PR review"
	// DefaultDoctorTitle is the explicit OpenCode session title for probes.
	DefaultDoctorTitle = "AI PR review doctor"
	// DefaultSkillBaseURL is the codeload base URL for pinned skill tarballs.
	DefaultSkillBaseURL = "https://codeload.github.com"
)

// PermissionRule is one OpenCode permission entry. Rules are evaluated in
// order and the last match wins.
type PermissionRule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// AgentConfig configures one OpenCode build agent.
type AgentConfig struct {
	Steps       int              `json:"steps"`
	Permissions []PermissionRule `json:"permissions"`
}

// HarnessConfig is the per-run OpenCode config passed through
// OPENCODE_CONFIG_CONTENT. It never contains target-authored settings.
type HarnessConfig struct {
	Agents      map[string]AgentConfig `json:"agents"`
	Websearch   map[string]string      `json:"websearch"`
	Permissions []PermissionRule       `json:"permissions"`
	Providers   map[string]any         `json:"providers,omitempty"`
}

// ConfigOptions describes the trusted inputs for build_opencode_config_content.
// AutoFix defaults to false, which produces a read-only review policy. Model
// options are approved provider overrides (for example OpenRouter routing
// options); callers may pass provider.ModelOptions, a JSON object map, or a
// json.RawMessage.
type ConfigOptions struct {
	MaxSteps             int
	AutoFix              bool
	ShellMode            string
	AllowedShellCommands []string
	Model                string
	Provider             string
	Effort               string
	DiffBase             string
	DiffTip              string
	RangeBase            string
	RangeHead            string
	ModelOptions         any
}

const (
	maxAllowedShellCommands     = 64
	maxAllowedShellCommandChars = 256
)

func normalizeShellOptions(shellMode string, commands []string) (string, []string, error) {
	mode := strings.TrimSpace(shellMode)
	switch mode {
	case "", "read-only", "allowlist", "full":
	default:
		return "", nil, errors.New("permissions.shell must be read-only, allowlist, or full")
	}
	if len(commands) > maxAllowedShellCommands {
		return "", nil, fmt.Errorf("permissions.allowedCommands must contain at most %d entries", maxAllowedShellCommands)
	}
	var cleaned []string
	if len(commands) > 0 {
		cleaned = make([]string, 0, len(commands))
		for i, raw := range commands {
			for _, r := range raw {
				if r < 0x20 || r == 0x7f {
					return "", nil, fmt.Errorf("permissions.allowedCommands[%d] contains control characters", i)
				}
			}
			command := strings.TrimSpace(raw)
			if command == "" {
				return "", nil, fmt.Errorf("permissions.allowedCommands[%d] must not be empty", i)
			}
			if utf8.RuneCountInString(command) > maxAllowedShellCommandChars {
				return "", nil, fmt.Errorf("permissions.allowedCommands[%d] must be at most %d characters", i, maxAllowedShellCommandChars)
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
			return "", nil, errors.New("permissions.allowedCommands must not be empty when shell is \"allowlist\"")
		}
	default:
		if len(cleaned) > 0 {
			return "", nil, errors.New("permissions.allowedCommands requires shell \"allowlist\"")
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

// ParseModelOptions parses a JSON object of provider model options. An empty
// string yields no options.
func ParseModelOptions(raw string) (map[string]any, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	normalized, err := normalizeAny(json.RawMessage(raw))
	if err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "opencode.ParseModelOptions",
			errors.New("PR_REVIEW_MODEL_OPTIONS must be a JSON object"))
	}
	if normalized == nil {
		return nil, nil
	}
	obj, ok := normalized.(map[string]any)
	if !ok {
		return nil, review.WrapError(review.ClassInvalidRequest, "opencode.ParseModelOptions",
			errors.New("PR_REVIEW_MODEL_OPTIONS must be a JSON object"))
	}
	return obj, nil
}

func normalizeAny(value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	switch typed := value.(type) {
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil, nil
		}
		return decodeJSONValue([]byte(typed))
	case []byte:
		if len(bytes.TrimSpace(typed)) == 0 {
			return nil, nil
		}
		return decodeJSONValue(typed)
	case json.RawMessage:
		if len(bytes.TrimSpace(typed)) == 0 {
			return nil, nil
		}
		return decodeJSONValue(typed)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return decodeJSONValue(encoded)
}

func decodeJSONValue(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("trailing JSON value")
		}
		return nil, err
	}
	return value, nil
}

func normalizeModelOptions(value any) (map[string]any, error) {
	normalized, err := normalizeAny(value)
	if err != nil || normalized == nil {
		if err != nil {
			return nil, review.WrapError(review.ClassInvalidRequest, "opencode.BuildConfig",
				errors.New("PR_REVIEW_MODEL_OPTIONS must be a JSON object"))
		}
		return nil, nil
	}
	obj, ok := normalized.(map[string]any)
	if !ok {
		return nil, review.WrapError(review.ClassInvalidRequest, "opencode.BuildConfig",
			errors.New("PR_REVIEW_MODEL_OPTIONS must be a JSON object"))
	}
	return obj, nil
}

// BuildConfig produces the approved OpenCode harness configuration. Read-only
// is the default; AutoFix only changes the policy after separate authorization.
func BuildConfig(options ConfigOptions) (HarnessConfig, error) {
	const op = "opencode.BuildConfig"

	shellMode, allowedShellCommands, err := normalizeShellOptions(options.ShellMode, options.AllowedShellCommands)
	if err != nil {
		return HarnessConfig{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	maxSteps := options.MaxSteps
	if maxSteps == 0 {
		maxSteps = DefaultMaxSteps
	}
	if maxSteps < 0 || maxSteps > 1000 {
		return HarnessConfig{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("max steps is out of range"))
	}

	diffTip := options.DiffTip
	if diffTip == "" {
		diffTip = "HEAD"
	}
	firstRange := options.DiffBase + ".." + diffTip
	diffRanges := []string{firstRange}
	if options.RangeBase != "" && options.RangeHead != "" {
		incremental := options.RangeBase + ".." + options.RangeHead
		if incremental != firstRange {
			diffRanges = append(diffRanges, incremental)
		}
	}

	readOnly := !options.AutoFix
	rules := make([]PermissionRule, 0, 48)
	rules = append(rules,
		PermissionRule{Action: "read", Resource: "*", Effect: "allow"},
		PermissionRule{Action: "read", Resource: "*.env", Effect: "deny"},
		PermissionRule{Action: "read", Resource: "*.env.*", Effect: "deny"},
		PermissionRule{Action: "read", Resource: "*.env.example", Effect: "allow"},
		PermissionRule{Action: "glob", Resource: "*", Effect: "allow"},
		PermissionRule{Action: "grep", Resource: "*", Effect: "allow"},
		PermissionRule{Action: "skill", Resource: "*", Effect: "allow"},
	)
	if readOnly {
		rules = append(rules, PermissionRule{Action: "external_directory", Resource: "*", Effect: "deny"})
		if shellMode == "full" {
			rules = append(rules, PermissionRule{Action: "shell", Resource: "*", Effect: "allow"})
		} else {
			rules = append(rules, PermissionRule{Action: "shell", Resource: "*", Effect: "deny"})
		}
		for _, diffRange := range diffRanges {
			rules = append(rules,
				PermissionRule{Action: "shell", Resource: "git diff " + diffRange + "*", Effect: "allow"},
				PermissionRule{Action: "shell", Resource: "git diff --stat " + diffRange + "*", Effect: "allow"},
				PermissionRule{Action: "shell", Resource: "git diff --name-only " + diffRange + "*", Effect: "allow"},
			)
		}
	} else {
		rules = append(rules,
			PermissionRule{Action: "external_directory", Resource: "*", Effect: "allow"},
			PermissionRule{Action: "shell", Resource: "git diff *", Effect: "allow"},
		)
	}
	rules = append(rules,
		PermissionRule{Action: "shell", Resource: "git log *", Effect: "allow"},
		PermissionRule{Action: "shell", Resource: "git show *", Effect: "allow"},
		PermissionRule{Action: "shell", Resource: "git status *", Effect: "allow"},
		PermissionRule{Action: "shell", Resource: "git rev-parse *", Effect: "allow"},
		PermissionRule{Action: "shell", Resource: "git ls-files *", Effect: "allow"},
		PermissionRule{Action: "shell", Resource: "git merge-base *", Effect: "allow"},
	)
	if readOnly && shellMode == "allowlist" {
		for _, command := range allowedShellCommands {
			rules = append(rules, PermissionRule{Action: "shell", Resource: command, Effect: "allow"})
		}
	}
	if readOnly && shellMode != "full" {
		rules = append(rules,
			PermissionRule{Action: "shell", Resource: "git *--no-index*", Effect: "deny"},
			PermissionRule{Action: "shell", Resource: "git *--output*", Effect: "deny"},
			PermissionRule{Action: "shell", Resource: "git *--ext-diff*", Effect: "deny"},
		)
	}
	// Arbitrary outbound agent tools are denied by default in every mode.
	// Intended model-provider API transport is unaffected by tool rules.
	rules = append(rules,
		PermissionRule{Action: "webfetch", Resource: "*", Effect: "deny"},
		PermissionRule{Action: "websearch", Resource: "*", Effect: "deny"},
	)
	rules = append(rules, PermissionRule{Action: "question", Resource: "*", Effect: "deny"})
	if readOnly {
		rules = append(rules, PermissionRule{Action: "subagent", Resource: "*", Effect: "deny"})
	}

	config := HarnessConfig{
		Agents: map[string]AgentConfig{
			"build": {
				Steps: maxSteps,
				Permissions: []PermissionRule{
					{Action: "question", Resource: "*", Effect: "deny"},
				},
			},
		},
		Websearch:   map[string]string{"provider": "exa"},
		Permissions: rules,
	}

	modelOptions, err := normalizeModelOptions(options.ModelOptions)
	if err != nil || len(modelOptions) == 0 {
		return config, err
	}

	ocProvider, ocModel, override, found, err := lookupModelOverride(modelOptions, options.Provider, options.Model)
	if err != nil {
		return HarnessConfig{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	if found {
		if strings.TrimSpace(ocProvider) == "" {
			return HarnessConfig{}, review.WrapError(review.ClassInvalidRequest, op,
				errors.New("provider options must name an OpenCode provider"))
		}
		modelConfig, err := modelConfiguration(override, options.Model)
		if err != nil {
			return HarnessConfig{}, review.WrapError(review.ClassInvalidRequest, op, err)
		}
		config.Providers = map[string]any{
			ocProvider: map[string]any{
				"models": map[string]any{
					ocModel: modelConfig,
				},
			},
		}
	}
	return config, nil
}

// BuildConfigContent returns the compact JSON document for
// OPENCODE_CONFIG_CONTENT.
func BuildConfigContent(options ConfigOptions) (string, error) {
	config, err := BuildConfig(options)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return "", review.WrapError(review.ClassInternal, "opencode.BuildConfigContent", err)
	}
	return string(encoded), nil
}

func lookupModelOverride(options map[string]any, providerName, model string) (string, string, any, bool, error) {
	modelBase := model
	if hash := strings.IndexByte(modelBase, '#'); hash >= 0 {
		modelBase = modelBase[:hash]
	}
	var ocProvider, ocModel string
	if parts := strings.Split(modelBase, "/"); len(parts) > 1 {
		ocProvider = parts[0]
		ocModel = strings.Join(parts[1:], "/")
	} else {
		ocProvider = providerName
		ocModel = modelBase
	}

	var byProvider map[string]any
	selector := ""
	for _, candidate := range []string{model, modelBase, ocModel} {
		if candidate == "" {
			continue
		}
		raw, ok := options[candidate]
		if !ok || raw == nil {
			continue
		}
		object, ok := raw.(map[string]any)
		if !ok {
			return "", "", nil, false, fmt.Errorf("provider options for %q must be an object", candidate)
		}
		byProvider = object
		selector = candidate
		break
	}
	if byProvider == nil {
		return ocProvider, ocModel, nil, false, nil
	}
	if value, ok := byProvider[ocProvider]; ok && value != nil {
		return ocProvider, ocModel, value, true, nil
	}
	if len(byProvider) == 1 {
		for _, value := range byProvider {
			if value != nil {
				return ocProvider, ocModel, value, true, nil
			}
		}
	}
	_ = selector
	return ocProvider, ocModel, nil, false, nil
}

func modelConfiguration(value any, selector string) (map[string]any, error) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("provider options for %q must be an object", selector)
	}
	structured := false
	for _, key := range []string{"settings", "headers", "body"} {
		if _, exists := object[key]; exists {
			structured = true
			break
		}
	}
	if !structured {
		return map[string]any{"body": cloneJSON(object)}, nil
	}
	out := make(map[string]any, 3)
	for _, key := range []string{"settings", "headers", "body"} {
		raw, exists := object[key]
		if !exists {
			continue
		}
		nested, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s for %q must be an object", key, selector)
		}
		out[key] = cloneJSON(nested)
	}
	return out, nil
}

func cloneJSON(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = cloneJSON(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneJSON(item)
		}
		return out
	default:
		return typed
	}
}

var sensitiveConfigKey = regexp.MustCompile(`(?i)^(api[-_]?key|x[-_]?api[-_]?key|key|access[-_]?key|secret[-_]?access[-_]?key|(access|api|secret|private|signing)[-_]?key[-_]?id|secret[-_]?key|private[-_]?key|auth[-_]?token|bearer[-_]?token|id[-_]?token|session[-_]?token|access[-_]?token|refresh[-_]?token|token|secret|client[-_]?secret|api[-_]?secret|password|passphrase|passwd|auth|authorization|cookie|set[-_]?cookie|credentials?)$`)

// RedactHarnessConfig returns a deep copy of a harness config/options value
// with header values and credential-shaped keys replaced by "<redacted>". It
// is safe to print in a request manifest; the original value is not modified.
func RedactHarnessConfig(value any) any {
	switch typed := value.(type) {
	case nil:
		return nil
	case map[string]any, []any:
		return redactAny(typed)
	default:
		normalized, err := normalizeAny(value)
		if err != nil {
			return "<redacted>"
		}
		return redactAny(normalized)
	}
}

func redactAny(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			if strings.EqualFold(key, "headers") {
				switch headerMap := item.(type) {
				case map[string]any:
					redactedHeaders := make(map[string]any, len(headerMap))
					for header := range headerMap {
						redactedHeaders[header] = "<redacted>"
					}
					out[key] = redactedHeaders
				case map[string]string:
					redactedHeaders := make(map[string]string, len(headerMap))
					for header := range headerMap {
						redactedHeaders[header] = "<redacted>"
					}
					out[key] = redactedHeaders
				default:
					out[key] = "<redacted>"
				}
				continue
			}
			if sensitiveConfigKey.MatchString(key) {
				out[key] = "<redacted>"
				continue
			}
			out[key] = redactAny(item)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(typed))
		for key, item := range typed {
			if sensitiveConfigKey.MatchString(key) {
				out[key] = "<redacted>"
			} else {
				out[key] = item
			}
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = redactAny(item)
		}
		return out
	default:
		return value
	}
}
