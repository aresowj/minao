package git

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aresowj/freshayes/internal/review"
)

type linearScopeRepo struct {
	repo               *testRepo
	c1, c2, c3, c4, c5 string
}

func makeLinearScopeRepo(t *testing.T) linearScopeRepo {
	t.Helper()
	repo := newTestRepo(t)
	c1 := repo.commit(map[string]string{"src/a.ts": "a1\n", "package-lock.json": "{}\n"}, "base")
	c2 := repo.commit(map[string]string{"src/a.ts": "a2\n"}, "change a")
	c3 := repo.commit(map[string]string{"src/b.ts": "b1\n"}, "add b")
	c4 := repo.commit(map[string]string{"package-lock.json": "{\"v\": 2}\n"}, "bump lock")
	c5 := repo.commit(map[string]string{"package-lock.json": "{\"v\": 3}\n"}, "bump lock again")
	return linearScopeRepo{repo: repo, c1: c1, c2: c2, c3: c3, c4: c4, c5: c5}
}

func TestScopeIncrementalOnlyOnSynchronizeWithAncestorStamp(t *testing.T) {
	ctx := context.Background()
	fixture := makeLinearScopeRepo(t)
	resolver, err := NewScopeResolver(fixture.repo.dir, DiffOptions{})
	if err != nil {
		t.Fatalf("NewScopeResolver: %v", err)
	}

	incremental, err := resolver.Resolve(ctx, ScopeRequest{
		HeadSHA:         fixture.c3,
		BaseSHA:         fixture.c1,
		BaseName:        "main",
		Event:           EventSynchronize,
		LastReviewedSHA: fixture.c2,
	})
	if err != nil {
		t.Fatalf("Resolve(incremental): %v", err)
	}
	if incremental.Mode != ScopeIncremental || incremental.BaseSHA != fixture.c2 ||
		incremental.LastReviewedSHA != fixture.c2 || incremental.HeadSHA != fixture.c3 ||
		incremental.Skip || incremental.BaseMerged {
		t.Fatalf("incremental result = %+v", incremental)
	}
	if !strings.Contains(incremental.Reason, "new commits since "+shortOID(fixture.c2)) {
		t.Fatalf("incremental reason = %q", incremental.Reason)
	}
	if got, want := incremental.Changes.Files, []string{"src/b.ts"}; !equalStrings(got, want) {
		t.Fatalf("incremental Files = %v, want %v", got, want)
	}
	if incremental.Changes.Base != fixture.c2 || incremental.Changes.Head != fixture.c3 {
		t.Fatalf("incremental ChangeSet range = %q..%q", incremental.Changes.Base, incremental.Changes.Head)
	}

	first, err := resolver.Resolve(ctx, ScopeRequest{
		HeadSHA:  fixture.c3,
		BaseSHA:  fixture.c1,
		BaseName: "main",
		Event:    EventSynchronize,
	})
	if err != nil {
		t.Fatalf("Resolve(first): %v", err)
	}
	if first.Mode != ScopeFull || first.BaseSHA != fixture.c1 || first.Skip || first.LastReviewedSHA != "" {
		t.Fatalf("first review result = %+v", first)
	}
	if first.Reason != "no previous AI review stamp: full review" {
		t.Fatalf("first review reason = %q", first.Reason)
	}
	if got, want := sortedCopy(first.Changes.Files), []string{"src/a.ts", "src/b.ts"}; !equalStrings(got, want) {
		t.Fatalf("first review Files = %v, want %v", got, want)
	}

	manual, err := resolver.Resolve(ctx, ScopeRequest{
		HeadSHA:         fixture.c3,
		BaseSHA:         fixture.c1,
		BaseName:        "main",
		Event:           EventManual,
		LastReviewedSHA: fixture.c2,
	})
	if err != nil {
		t.Fatalf("Resolve(manual): %v", err)
	}
	if manual.Mode != ScopeFull || manual.BaseSHA != fixture.c1 || manual.LastReviewedSHA != "" {
		t.Fatalf("manual result = %+v", manual)
	}
	if manual.Reason != "manual trigger: full review" {
		t.Fatalf("manual reason = %q", manual.Reason)
	}

	forged, err := resolver.Resolve(ctx, ScopeRequest{
		HeadSHA:         fixture.c3,
		BaseSHA:         fixture.c1,
		BaseName:        "main",
		Event:           EventSynchronize,
		LastReviewedSHA: "not-a-commit-id",
	})
	if err != nil {
		t.Fatalf("Resolve(invalid stamp): %v", err)
	}
	if forged.Mode != ScopeFull || forged.LastReviewedSHA != "" || forged.Reason != "no previous AI review stamp: full review" {
		t.Fatalf("invalid stamp result = %+v", forged)
	}

	// A force-push rewrites history, so the stamped commit is no longer an
	// ancestor of the head and the review falls back to full.
	fixture.repo.run("checkout", "-q", "-b", "rewritten", fixture.c1)
	rewritten := fixture.repo.commit(map[string]string{"src/c.ts": "c1\n"}, "rewritten")
	forced, err := resolver.Resolve(ctx, ScopeRequest{
		HeadSHA:         rewritten,
		BaseSHA:         fixture.c1,
		BaseName:        "main",
		Event:           EventSynchronize,
		LastReviewedSHA: fixture.c2,
	})
	if err != nil {
		t.Fatalf("Resolve(force push): %v", err)
	}
	if forced.Mode != ScopeFull || forced.BaseSHA != fixture.c1 || forced.LastReviewedSHA != fixture.c2 {
		t.Fatalf("force-push result = %+v", forced)
	}
	if !strings.Contains(forced.Reason, "not an ancestor of the head") {
		t.Fatalf("force-push reason = %q", forced.Reason)
	}
	if !containsPath(forced.Changes.Files, "src/c.ts") {
		t.Fatalf("force-push files = %v", forced.Changes.Files)
	}

	// Only excluded files changed since the stamp: incremental scope is
	// empty and the review is skipped, not an error.
	lockOnly, err := resolver.Resolve(ctx, ScopeRequest{
		HeadSHA:         fixture.c4,
		BaseSHA:         fixture.c1,
		BaseName:        "main",
		Event:           EventSynchronize,
		LastReviewedSHA: fixture.c3,
	})
	if err != nil {
		t.Fatalf("Resolve(lock only): %v", err)
	}
	if lockOnly.Mode != ScopeIncremental || lockOnly.BaseSHA != fixture.c3 || !lockOnly.Skip {
		t.Fatalf("lock-only result = %+v", lockOnly)
	}
	if !lockOnly.Changes.Empty() || lockOnly.Changes.Diff != "" || lockOnly.Changes.Stat != "" {
		t.Fatalf("lock-only changes = %+v, want empty", lockOnly.Changes)
	}
	if !strings.Contains(lockOnly.Reason, "only excluded or generated files changed since") {
		t.Fatalf("lock-only reason = %q", lockOnly.Reason)
	}

	// Full review with only excluded changes is skipped with the full reason.
	fullLock, err := resolver.Resolve(ctx, ScopeRequest{
		HeadSHA:  fixture.c5,
		BaseSHA:  fixture.c4,
		BaseName: "main",
		Event:    EventManual,
	})
	if err != nil {
		t.Fatalf("Resolve(full lock only): %v", err)
	}
	if fullLock.Mode != ScopeFull || !fullLock.Skip || fullLock.Reason != "no reviewable files changed" {
		t.Fatalf("full lock-only result = %+v", fullLock)
	}
}

func TestScopeBaseMergeAndConflictFallback(t *testing.T) {
	ctx := context.Background()
	fixture := makeBaseMergeRepo(t, false)
	resolver, err := NewScopeResolver(fixture.repo.dir, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	merged, err := resolver.Resolve(ctx, ScopeRequest{
		HeadSHA:         fixture.head,
		BaseSHA:         fixture.mainTip,
		BaseName:        "main",
		Event:           EventSynchronize,
		LastReviewedSHA: fixture.reviewed,
	})
	if err != nil {
		t.Fatalf("Resolve(base merge): %v", err)
	}
	if merged.Mode != ScopeIncremental || merged.LastReviewedSHA != fixture.reviewed ||
		merged.BaseSHA == fixture.reviewed || !merged.BaseMerged || merged.Skip {
		t.Fatalf("base merge result = %+v", merged)
	}
	if !strings.Contains(merged.Reason, "excluding the merged main changes") {
		t.Fatalf("base merge reason = %q", merged.Reason)
	}
	if got, want := merged.Changes.Files, []string{"src/feat.ts"}; !equalStrings(got, want) {
		t.Fatalf("base merge Files = %v, want %v", got, want)
	}
	raw, err := DiffCommits(ctx, fixture.repo.dir, fixture.reviewed, fixture.head, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(raw.Files, "src/main.ts") {
		t.Fatalf("raw stamp..head should include merged main file: %v", raw.Files)
	}
	again, err := resolver.Resolve(ctx, ScopeRequest{
		HeadSHA:         fixture.head,
		BaseSHA:         fixture.mainTip,
		BaseName:        "main",
		Event:           EventSynchronize,
		LastReviewedSHA: fixture.reviewed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.BaseSHA != merged.BaseSHA {
		t.Fatalf("synthetic scope base not deterministic: %q != %q", again.BaseSHA, merged.BaseSHA)
	}

	mergeOnly := makeBaseMergeRepo(t, false)
	mergeOnlyResolver, err := NewScopeResolver(mergeOnly.repo.dir, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	skipped, err := mergeOnlyResolver.Resolve(ctx, ScopeRequest{
		HeadSHA:         mergeOnly.head,
		BaseSHA:         mergeOnly.mainTip,
		BaseName:        "main",
		Event:           EventSynchronize,
		LastReviewedSHA: mergeOnly.own,
	})
	if err != nil {
		t.Fatalf("Resolve(pure base merge): %v", err)
	}
	if skipped.Mode != ScopeIncremental || !skipped.BaseMerged || !skipped.Skip {
		t.Fatalf("pure base merge result = %+v", skipped)
	}
	if !strings.Contains(skipped.Reason, "only a main merge or excluded files changed since") {
		t.Fatalf("pure base merge reason = %q", skipped.Reason)
	}
	if !skipped.Changes.Empty() {
		t.Fatalf("pure base merge changes = %+v, want empty", skipped.Changes)
	}

	conflict := makeBaseMergeRepo(t, true)
	conflictResolver, err := NewScopeResolver(conflict.repo.dir, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fallback, err := conflictResolver.Resolve(ctx, ScopeRequest{
		HeadSHA:         conflict.head,
		BaseSHA:         conflict.mainTip,
		BaseName:        "main",
		Event:           EventSynchronize,
		LastReviewedSHA: conflict.preMerge,
	})
	if err != nil {
		t.Fatalf("Resolve(conflict): %v", err)
	}
	if fallback.Mode != ScopeFull || fallback.BaseSHA != conflict.mainTip || fallback.Skip {
		t.Fatalf("conflict fallback result = %+v", fallback)
	}
	if !strings.Contains(fallback.Reason, "merged in since") || !strings.Contains(fallback.Reason, "full review") {
		t.Fatalf("conflict reason = %q", fallback.Reason)
	}
	if !containsPath(fallback.Changes.Files, "src/a.ts") {
		t.Fatalf("conflict fallback should review resolved file: %v", fallback.Changes.Files)
	}
}

func TestScopeFallbacksExclusionsAndErrors(t *testing.T) {
	ctx := context.Background()
	fixture := makeLinearScopeRepo(t)

	originResolver, err := NewScopeResolver(fixture.repo.dir, DiffOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// A metadata base missing from the local clone falls back to origin/<base>.
	fixture.repo.run("update-ref", "refs/remotes/origin/main", fixture.c1)
	origin, err := originResolver.Resolve(ctx, ScopeRequest{
		HeadSHA:  fixture.c3,
		BaseName: "main",
		Event:    EventManual,
	})
	if err != nil {
		t.Fatalf("Resolve(origin fallback): %v", err)
	}
	if origin.Mode != ScopeFull || origin.BaseSHA != fixture.c1 {
		t.Fatalf("origin fallback result = %+v", origin)
	}
	if got, want := sortedCopy(origin.Changes.Files), []string{"src/a.ts", "src/b.ts"}; !equalStrings(got, want) {
		t.Fatalf("origin fallback Files = %v, want %v", got, want)
	}
	// A metadata base commit absent from the clone also falls back to origin/<base>.
	shallowFallback, err := originResolver.Resolve(ctx, ScopeRequest{
		HeadSHA:  fixture.c3,
		BaseSHA:  strings.Repeat("8", 40),
		BaseName: "main",
		Event:    EventManual,
	})
	if err != nil {
		t.Fatalf("Resolve(missing base_sha fallback): %v", err)
	}
	if shallowFallback.Mode != ScopeFull || shallowFallback.BaseSHA != fixture.c1 {
		t.Fatalf("missing base_sha fallback result = %+v", shallowFallback)
	}

	// Missing revision in the local object database is not an ancestor, so a
	// synchronize review is full rather than failing or approving a partial diff.
	missingStamp := strings.Repeat("1", 40)
	missing, err := originResolver.Resolve(ctx, ScopeRequest{
		HeadSHA:         fixture.c3,
		BaseSHA:         fixture.c1,
		BaseName:        "main",
		Event:           EventSynchronize,
		LastReviewedSHA: missingStamp,
	})
	if err != nil {
		t.Fatalf("Resolve(missing stamp): %v", err)
	}
	if missing.Mode != ScopeFull || !strings.Contains(missing.Reason, "not an ancestor of the head") {
		t.Fatalf("missing stamp result = %+v", missing)
	}

	// Extra exclusions are honored and can turn a non-empty range into a skip.
	excludedResolver, err := NewScopeResolver(fixture.repo.dir, DiffOptions{Exclusions: []string{":!src/b.ts"}})
	if err != nil {
		t.Fatal(err)
	}
	filtered, err := excludedResolver.Resolve(ctx, ScopeRequest{
		HeadSHA:  fixture.c3,
		BaseSHA:  fixture.c1,
		BaseName: "main",
		Event:    EventManual,
	})
	if err != nil {
		t.Fatalf("Resolve(filtered): %v", err)
	}
	if containsPath(filtered.Changes.Files, "src/b.ts") {
		t.Fatalf("extra exclusion did not remove src/b.ts: %v", filtered.Changes.Files)
	}
	onlyB := makeLinearScopeRepo(t)
	// Move head to c3 but base to c2; excluding b.ts empties the range.
	filteredEmptyResolver, err := NewScopeResolver(onlyB.repo.dir, DiffOptions{Exclusions: []string{":!src/b.ts"}})
	if err != nil {
		t.Fatal(err)
	}
	empty, err := filteredEmptyResolver.Resolve(ctx, ScopeRequest{
		HeadSHA:  onlyB.c3,
		BaseSHA:  onlyB.c2,
		BaseName: "main",
		Event:    EventManual,
	})
	if err != nil {
		t.Fatalf("Resolve(filtered empty): %v", err)
	}
	if !empty.Skip || !empty.Changes.Empty() {
		t.Fatalf("filtered empty result = %+v", empty)
	}

	if _, err := originResolver.Resolve(ctx, ScopeRequest{HeadSHA: "not-an-oid", BaseSHA: fixture.c1, Event: EventManual}); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("invalid head error = %v", err)
	}
	if _, err := originResolver.Resolve(ctx, ScopeRequest{HeadSHA: strings.Repeat("9", 40), BaseSHA: fixture.c1, Event: EventManual}); !errors.Is(err, ErrRevisionNotFound) {
		t.Fatalf("missing head error = %v, want ErrRevisionNotFound", err)
	}
	if _, err := originResolver.Resolve(ctx, ScopeRequest{HeadSHA: fixture.c3, BaseSHA: "not-an-oid", BaseName: "main", Event: EventManual}); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("invalid base error = %v", err)
	}
	if _, err := originResolver.Resolve(ctx, ScopeRequest{HeadSHA: fixture.c3, BaseName: "no-such-base", Event: EventManual}); !errors.Is(err, ErrRevisionNotFound) {
		t.Fatalf("missing base error = %v, want ErrRevisionNotFound", err)
	}
	if _, err := originResolver.Resolve(ctx, ScopeRequest{HeadSHA: fixture.c3, Event: EventManual}); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("missing base error = %v", err)
	}
	if _, err := NewScopeResolver(fixture.repo.dir, DiffOptions{Exclusions: []string{"bad\x00"}}); review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("invalid resolver options error = %v", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := originResolver.Resolve(canceled, ScopeRequest{HeadSHA: fixture.c3, BaseSHA: fixture.c1, Event: EventManual}); review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("canceled Resolve error = %v", err)
	}
}
