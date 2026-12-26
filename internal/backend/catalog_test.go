package backend

import (
	"context"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

type catalogStubBackend struct {
	id   string
	caps review.Capabilities
}

func (b catalogStubBackend) ID() string                        { return b.id }
func (b catalogStubBackend) Capabilities() review.Capabilities { return b.caps }
func (b catalogStubBackend) Doctor(context.Context, review.Model) error {
	return nil
}
func (b catalogStubBackend) Execute(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
	return review.ExecutionResult{}, nil
}

func TestNewCatalogRejectsInvalidDefinitions(t *testing.T) {
	factory := func(provider.ResolvedProvider, BuildOptions) (review.Backend, error) {
		return catalogStubBackend{id: "stub"}, nil
	}
	cases := []struct {
		name        string
		definitions []Definition
		want        string
	}{
		{
			name:        "empty ID",
			definitions: []Definition{{Factory: factory}},
			want:        "invalid ID",
		},
		{
			name:        "invalid ID whitespace",
			definitions: []Definition{{ID: "bad id", Factory: factory}},
			want:        "invalid ID",
		},
		{
			name:        "missing factory",
			definitions: []Definition{{ID: "stub"}},
			want:        "no factory",
		},
		{
			name: "duplicate ID",
			definitions: []Definition{
				{ID: "stub", Factory: factory},
				{ID: "stub", Factory: factory},
			},
			want: "duplicate definition ID",
		},
		{
			name: "repeated mode in one definition",
			definitions: []Definition{{
				ID: "stub", InvokeModes: []string{"legacy", "legacy"}, Factory: factory,
			}},
			want: "repeats invoke mode",
		},
		{
			name: "duplicate mode across definitions",
			definitions: []Definition{
				{ID: "one", InvokeModes: []string{"legacy"}, Factory: factory},
				{ID: "two", InvokeModes: []string{"legacy"}, Factory: factory},
			},
			want: "duplicate invoke mode",
		},
		{
			name: "mode collides with ID",
			definitions: []Definition{
				{ID: "one", InvokeModes: []string{"two"}, Factory: factory},
				{ID: "two", Factory: factory},
			},
			want: "collides with a definition ID",
		},
		{
			name: "invalid mode",
			definitions: []Definition{{
				ID: "one", InvokeModes: []string{"bad mode"}, Factory: factory,
			}},
			want: "invalid invoke mode",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			catalog, err := NewCatalog(tc.definitions...)
			if err == nil || catalog != nil {
				t.Fatalf("NewCatalog() = %v, %v; want nil error result", catalog, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

func TestCatalogBuildMatchesIDModeAndKind(t *testing.T) {
	var gotRP provider.ResolvedProvider
	var gotOpts BuildOptions
	factory := func(rp provider.ResolvedProvider, opts BuildOptions) (review.Backend, error) {
		gotRP = rp
		gotOpts = opts
		return catalogStubBackend{
			id:   "built-" + rp.HarnessName,
			caps: review.Capabilities{ReadOnly: true, MaxInputBytes: 777},
		}, nil
	}
	catalog, err := NewCatalog(
		Definition{ID: "alpha", InvokeModes: []string{"legacy-alpha"}, Factory: factory},
		Definition{ID: "http", InvokeModes: []string{"openai-http"}, Factory: factory},
	)
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	opts := BuildOptions{Home: "/home/reviewer", FixEnabled: true}
	cases := []struct {
		name string
		rp   provider.ResolvedProvider
	}{
		{
			name: "canonical ID",
			rp: provider.ResolvedProvider{
				Name: "provider-a", HarnessName: "alpha",
				Harness: provider.Harness{Kind: "cli"},
			},
		},
		{
			name: "legacy invoke mode",
			rp: provider.ResolvedProvider{
				Name: "provider-a", HarnessName: "custom-name",
				Harness: provider.Harness{Kind: "cli", InvokeMode: "legacy-alpha"},
			},
		},
		{
			name: "harness kind",
			rp: provider.ResolvedProvider{
				Name: "provider-http", HarnessName: "custom-http",
				Harness: provider.Harness{Kind: "http"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotRP = provider.ResolvedProvider{}
			gotOpts = BuildOptions{}
			built, err := catalog.Build(tc.rp, opts)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if got := built.ID(); got != "built-"+tc.rp.HarnessName {
				t.Fatalf("backend ID = %q, want %q", got, "built-"+tc.rp.HarnessName)
			}
			if got := built.Capabilities().MaxInputBytes; got != 777 {
				t.Fatalf("capability max input = %d, want 777", got)
			}
			if gotRP.HarnessName != tc.rp.HarnessName || gotOpts.Home != opts.Home || !gotOpts.FixEnabled {
				t.Fatalf("factory inputs = rp %+v opts %+v", gotRP, gotOpts)
			}
		})
	}
}

func TestCatalogBuildRejectsUnknownHarness(t *testing.T) {
	called := false
	catalog, err := NewCatalog(Definition{
		ID: "alpha",
		Factory: func(provider.ResolvedProvider, BuildOptions) (review.Backend, error) {
			called = true
			return catalogStubBackend{id: "alpha"}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	_, err = catalog.Build(provider.ResolvedProvider{
		Name: "unknown-provider", HarnessName: "unknown",
		Harness: provider.Harness{Kind: "cli", InvokeMode: "unknown-mode"},
	}, BuildOptions{})
	if err == nil {
		t.Fatal("Build(unknown) = nil error, want unsupported")
	}
	if review.ErrorClassOf(err) != review.ClassUnsupported {
		t.Fatalf("class = %q, want %q", review.ErrorClassOf(err), review.ClassUnsupported)
	}
	if !strings.Contains(err.Error(), `unsupported harness "unknown"`) {
		t.Fatalf("error = %q, want unsupported harness detail", err)
	}
	if called {
		t.Fatal("factory called for unknown harness")
	}
}

func TestCatalogBuildNilCatalogAndNilResult(t *testing.T) {
	var nilCatalog *Catalog
	if _, err := nilCatalog.Build(provider.ResolvedProvider{HarnessName: "alpha"}, BuildOptions{}); err == nil {
		t.Fatal("nil catalog Build = nil error, want error")
	}
	catalog, err := NewCatalog(Definition{
		ID: "alpha",
		Factory: func(provider.ResolvedProvider, BuildOptions) (review.Backend, error) {
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	_, err = catalog.Build(provider.ResolvedProvider{HarnessName: "alpha"}, BuildOptions{})
	if err == nil || review.ErrorClassOf(err) != review.ClassUnavailable {
		t.Fatalf("Build(nil factory result) = %v, class %q; want unavailable", err, review.ErrorClassOf(err))
	}
}
