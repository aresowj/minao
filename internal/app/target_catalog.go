package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/aresowj/minao/internal/review"
)

// TargetKey is the explicit catalog key for one integration and target kind.
type TargetKey struct {
	IntegrationID string
	Kind          TargetKind
}

// TargetDefinition registers one preparer for an integration and target kind.
type TargetDefinition struct {
	IntegrationID string
	Kind          TargetKind
	Preparer      TargetPreparer
}

// TargetCatalog is an explicit, instance-owned set of target preparers. It has
// no global registration and does not mutate after construction.
type TargetCatalog struct {
	preparers map[TargetKey]TargetPreparer
}

var _ TargetPreparer = (*TargetCatalog)(nil)

// NewTargetCatalog validates definitions and returns an independent catalog.
// Duplicate integration ID/kind pairs are rejected.
func NewTargetCatalog(definitions ...TargetDefinition) (*TargetCatalog, error) {
	catalog := &TargetCatalog{preparers: make(map[TargetKey]TargetPreparer, len(definitions))}
	for i, def := range definitions {
		integrationID := def.IntegrationID
		if !validIntegrationID(integrationID) {
			return nil, fmt.Errorf("target catalog: definition %d has invalid integration ID %q", i, def.IntegrationID)
		}
		if !def.Kind.Valid() {
			return nil, fmt.Errorf("target catalog: definition %d has invalid target kind %q", i, def.Kind)
		}
		if integrationID == LocalIntegrationID && def.Kind == TargetKindChange {
			return nil, fmt.Errorf("target catalog: definition %d uses reserved integration ID %q for kind %q", i, integrationID, def.Kind)
		}
		if def.Preparer == nil {
			return nil, fmt.Errorf("target catalog: definition %q/%q has no preparer", integrationID, def.Kind)
		}
		key := TargetKey{IntegrationID: integrationID, Kind: def.Kind}
		if _, exists := catalog.preparers[key]; exists {
			return nil, fmt.Errorf("target catalog: duplicate definition for integration %q kind %q", integrationID, def.Kind)
		}
		catalog.preparers[key] = def.Preparer
	}
	return catalog, nil
}

// Lookup returns the preparer registered for target's integration and kind.
func (c *TargetCatalog) Lookup(target TargetSpec) (TargetPreparer, error) {
	if err := target.Validate(); err != nil {
		return nil, err
	}
	return c.LookupKey(target.IntegrationID(), target.Kind)
}

// LookupKey returns the preparer registered for an integration ID and target
// kind without validating a complete target spec. It lets callers resolve
// adapter-owned locator fields that a compatibility flag may omit before
// constructing a validated TargetSpec.
func (c *TargetCatalog) LookupKey(integrationID string, kind TargetKind) (TargetPreparer, error) {
	if c == nil {
		return nil, review.WrapError(review.ClassUnsupported, "target.catalog",
			errors.New("target catalog is nil"))
	}
	key := TargetKey{IntegrationID: integrationID, Kind: kind}
	preparer, ok := c.preparers[key]
	if !ok {
		return nil, review.WrapError(review.ClassUnsupported, "target.catalog",
			fmt.Errorf("unknown target integration %q kind %q", key.IntegrationID, key.Kind))
	}
	return preparer, nil
}

// Prepare validates target and dispatches preparation to its registered
// preparer.
func (c *TargetCatalog) Prepare(ctx context.Context, target TargetSpec, opts PrepareOptions) (*PreparedTarget, error) {
	preparer, err := c.Lookup(target)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prepared, err := preparer.Prepare(ctx, target, opts)
	if err != nil {
		if prepared != nil {
			_ = prepared.Close()
		}
		return nil, err
	}
	if prepared == nil {
		return nil, review.WrapError(review.ClassInternal, "target.catalog",
			errors.New("target preparer returned no prepared target"))
	}
	return prepared, nil
}
