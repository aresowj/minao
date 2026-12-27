package backend

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

// Factory constructs one review backend from a resolved provider and explicit
// host dependencies. Factories must perform no process or network I/O.
type Factory func(provider.ResolvedProvider, BuildOptions) (review.Backend, error)

// Definition describes one built-in backend adapter. ID is the canonical
// harness identifier; InvokeModes lists accepted legacy harness invoke modes
// that route to the same adapter.
type Definition struct {
	ID          string
	InvokeModes []string
	Factory     Factory
}

// BuildOptions carries the host dependencies needed to construct a backend.
// Definitions never hold credentials; credential values are looked up from the
// injected environment when a backend is built.
type BuildOptions struct {
	// Config is the trusted effective provider configuration.
	Config provider.Config
	// Registry resolves provider and model override selection.
	Registry *provider.Registry
	// ProviderOverride and ModelOverride are the explicit CLI selections.
	ProviderOverride string
	ModelOverride    string

	// LookupEnv reads credential environment values by declared variable name.
	LookupEnv func(string) (string, bool)
	// SourceEnv is the parent environment used for discovery and isolated
	// child environment construction.
	SourceEnv []string

	// Home and PathEnv are the runner discovery inputs.
	Home    string
	PathEnv string
	// TempParent is the parent for private per-execution temporary roots.
	TempParent string
	// HTTPClient injects the HTTP transport for HTTP backends.
	HTTPClient *http.Client
	// Binaries maps harness names to explicit executable overrides.
	Binaries map[string]string

	// AllowProfileAuth enables profile authentication for CLI adapters.
	AllowProfileAuth bool
	// FreshOpenCode installs the pinned OpenCode CLI for each run.
	FreshOpenCode bool
	// InstallSkills installs approved commit-pinned skills for OpenCode.
	InstallSkills bool

	// FixEnabled reports whether a validated guarded fix grant is active.
	FixEnabled bool
	// FixGrant is the already validated fix authorization.
	FixGrant policy.FixGrant
}

// Catalog is an explicit, instance-owned set of backend definitions.
type Catalog struct {
	byID   map[string]Definition
	byMode map[string]Definition
}

// NewCatalog validates definitions and returns a catalog with no global
// registration or implicit defaults.
func NewCatalog(definitions ...Definition) (*Catalog, error) {
	c := &Catalog{
		byID:   make(map[string]Definition, len(definitions)),
		byMode: make(map[string]Definition),
	}
	// First pass validates IDs so modes can be checked against all canonical
	// harness identifiers regardless of declaration order.
	for i, def := range definitions {
		id := strings.TrimSpace(def.ID)
		if id == "" || strings.ContainsAny(id, " \t\r\n\x00") {
			return nil, fmt.Errorf("backend: definition %d has invalid ID %q", i, def.ID)
		}
		if def.Factory == nil {
			return nil, fmt.Errorf("backend: definition %q has no factory", id)
		}
		if _, exists := c.byID[id]; exists {
			return nil, fmt.Errorf("backend: duplicate definition ID %q", id)
		}
		def.ID = id
		c.byID[id] = def
	}
	for _, def := range definitions {
		id := strings.TrimSpace(def.ID)
		seen := make(map[string]bool, len(def.InvokeModes))
		for _, raw := range def.InvokeModes {
			mode := strings.TrimSpace(raw)
			if mode == "" || strings.ContainsAny(mode, " \t\r\n\x00") {
				return nil, fmt.Errorf("backend: definition %q has invalid invoke mode %q", id, raw)
			}
			if seen[mode] {
				return nil, fmt.Errorf("backend: definition %q repeats invoke mode %q", id, mode)
			}
			seen[mode] = true
			if _, exists := c.byID[mode]; exists {
				return nil, fmt.Errorf("backend: definition %q invoke mode %q collides with a definition ID", id, mode)
			}
			if owner, exists := c.byMode[mode]; exists {
				return nil, fmt.Errorf("backend: duplicate invoke mode %q for definitions %q and %q", mode, owner.ID, id)
			}
			c.byMode[mode] = def
		}
	}
	return c, nil
}

// Build constructs a backend for rp using the matching definition. Matching
// checks the canonical harness name, legacy invoke modes, and harness kind
// (preserving HTTP harnesses with custom names).
func (c *Catalog) Build(rp provider.ResolvedProvider, opts BuildOptions) (review.Backend, error) {
	if c == nil {
		return nil, review.WrapError(review.ClassUnsupported, "backend.catalog",
			errors.New("backend catalog is nil"))
	}
	def, ok := c.byID[rp.HarnessName]
	if !ok && rp.Harness.InvokeMode != "" {
		def, ok = c.byMode[rp.Harness.InvokeMode]
	}
	if !ok && rp.Harness.Kind != "" {
		def, ok = c.byID[rp.Harness.Kind]
	}
	if !ok {
		return nil, review.WrapError(review.ClassUnsupported, "backend.catalog",
			fmt.Errorf("unsupported harness %q for provider %q", rp.HarnessName, rp.Name))
	}
	built, err := def.Factory(rp, opts)
	if err != nil {
		return nil, err
	}
	if built == nil {
		return nil, review.WrapError(review.ClassUnavailable, "backend.catalog",
			fmt.Errorf("backend definition %q returned no backend", def.ID))
	}
	return built, nil
}
