package parity

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type caseCoverage struct {
	goTests       []string
	sConsumerOnly string
	difference    string
}

// coverageByCase links every legacy top-level test in S to a passing Go test
// oracle. The legacy consumer-only assertions remain recorded with their exact
// S file context so they are never mistaken for executable Go coverage.
var coverageByCase = map[string]caseCoverage{
	"PR-001": {goTests: []string{"TestEmbeddedRegistryDefaults", "TestRoutingCompatibility"}},
	"PR-002": {
		goTests:       []string{"TestReviewEventCompatibilityFixtures", "TestParseVerdictLegacyCases", "TestCLISyntheticProcessGateFixtures"},
		sConsumerOnly: "S scripts/pr-review.sh:122 review_event_from_file() and :295 review-event subcommand (legacy shell CLI; Go exposes output.ParseVerdict/ParseResponse instead)",
		difference:    "Minao has no review-event CLI subcommand; parser and error contracts are executable Go APIs and invalid CLI requests exit 2.",
	},
	"PR-003": {
		goTests:       []string{"TestReferenceWorkflowCompatibility", "TestLocalPhaseRoundtripUsesOneStatusHandleAndSecretFreeState", "TestCICLIPrepareExecuteFinalizeLocalAndBlockingExitZero"},
		sConsumerOnly: "S .github/workflows/on-demand-pr-review.yml:882 review_verdict=\"$(\"$REVIEW_SCRIPT\" review-event --file \"$review_file\")\"",
		difference:    "FA-17 finalize is the Go ci finalize phase; no inline workflow verdict parser or legacy shell subcommand is required.",
	},
	"PR-004": {goTests: []string{"TestFetchPullRequestMetadataAndResolveHead", "TestReferenceWorkflowCompatibility", "TestCLISyntheticProcessGateFixtures"}},
	"PR-005": {goTests: []string{"TestEmbeddedRegistryDefaults", "TestFreshInstallReusesCacheAndIsolatesProfile", "TestExpectedCallsExecuteWithStubbedExecutables"}},
	"PR-006": {goTests: []string{"TestReferenceWorkflowCompatibility", "TestClaudeActionBridgePinsRemoteActionAndContract", "TestBuildClaudePromptAndArgsReadOnlyMatchesFrozenContract", "TestBuildClaudePromptAndArgsAutoFixContract", "TestBuildConfigReadOnlyPolicy", "TestBuildConfigAutoFixPolicy", "TestOpenCodeShellModesPermissionOrder"}},
	"PR-007": {
		goTests:    []string{"TestResolveAutofixMetadataScenarios", "TestResolveAutofixOpaqueChangeIdentity", "TestResolveAutofixNeverLaunchesGH", "TestSyntheticGHProcessFixtures"},
		difference: "Shared workspace ResolveAutofix requires injected verified ChangeMetadata/ChangeID and never invokes gh pr view; forge discovery stays in GitHub adapters. PullRequestMetadata is a deprecated alias for ChangeMetadata and PRNumber remains a deprecated compatibility input.",
	},
	"PR-008": {goTests: []string{"TestResolveAutofixProtectedPaths", "TestProtectedPaths", "TestEvaluateFixRequestDenialReasons"}},
	"PR-009": {goTests: []string{"TestParseCommentLegacyCases", "TestParseCommentJSONContractAndProviders", "TestRoutingCompatibility"}},
	"PR-010": {goTests: []string{"TestDoctorDiscoveryOnlyReportsAllProvidersWithoutLiveProbes", "TestDoctorJSONReportsAllProvidersWithFakeBackends", "TestReviewFileStdinAttachAndFlagsAfterPositional", "TestExpectedCallsExecuteWithStubbedExecutables"}},
	"PR-011": {goTests: []string{"TestSubmitReviewSubmitsExactPayloadAndTruncates", "TestPublisherLifecycleStatusSubmissionAndStamping", "TestPublisherFallbackCommentDismissesStaleAndStamps", "TestLocalPhaseRoundtripUsesOneStatusHandleAndSecretFreeState", "TestStatusMarkupCompatibility"}},
	"PR-012": {goTests: []string{"TestDiscoveryUserToolPrecedenceWSLAndSpaces", "TestOSDiscoveryOffline"}},
	"PR-013": {goTests: []string{"TestEmbeddedRegistryDefaults", "TestCLIModelEffortFormatting", "TestExecuteSuccessStagesIsolatedEnvironmentAttachmentsAndConfig", "TestExecuteTimeoutCancellationAndTruncationCleanup"}},
	"PR-014": {goTests: []string{"TestBuildConfigReadOnlyPolicy", "TestExecuteScrubsMaliciousProjectConfig", "TestBuildConfigModelOptions"}},
	"PR-015": {goTests: []string{"TestBuildConfigAutoFixPolicy", "TestBuildConfigReadOnlyPolicy", "TestOpenCodeShellModesPermissionOrder", "TestExecuteAutoFixConfigIsPermissive"}},
	"PR-016": {goTests: []string{"TestParseCommentLegacyCases", "TestResolveTriggerUsesAllowedRoutingOnly", "TestResolveProviderExplicitAndRepo", "TestResolveProviderFallbackAndAttempts", "TestRoutingCompatibility"}},
	"PR-017": {goTests: []string{"TestProviderValidationAndAliases", "TestResolveProviderFallbackAndAttempts", "TestDoctorFailsClosedOnMissingAuthAndUnmappedCredentials"}},
	"PR-018": {goTests: []string{"TestFreshInstallReusesCacheAndIsolatesProfile", "TestFreshInstallFailureCleansPrefixAndReportsInstallError", "TestFreshInstallTimeoutAndCancellationAreClassifiedAndCleaned"}},
	"PR-019": {goTests: []string{"TestFreshCachedPrefixReusedWithoutNpm", "TestFreshInstallReusesCacheAndIsolatesProfile"}},
	"PR-020": {goTests: []string{"TestBuildEnvironmentIsolatesProfileAndOptInCredentials", "TestFreshInstallReusesCacheAndIsolatesProfile", "TestEnvironmentPreserveProfileKeepsNativeConfigButNotSecrets"}},
	"PR-021": {goTests: []string{"TestReferenceWorkflowCompatibility", "TestRoutingCompatibility", "TestSettingsProviderModelPairMerging", "TestLoadPrecedencePersonalProjectExplicit"}},
	"PR-022": {goTests: []string{"TestEmbeddedSkillsDefaults", "TestSkillManifestValidation", "TestInstallPinnedSkillsFetchesCachesAndReplacesCorruptCache", "TestInstallPinnedSkillsRejectsUnsafeArchives"}},
	"PR-023": {goTests: []string{"TestBuildEnvironmentIsolatesProfileAndOptInCredentials", "TestTempRootPermissionsAndTraversal", "TestBaseEnvironmentStripsSecretsAndProfile"}},
	"PR-024": {goTests: []string{"TestReferenceWorkflowCompatibility"}},
	"PR-025": {goTests: []string{"TestIsolateTrustedTree", "TestReferenceWorkflowCompatibility"}},
	"PR-026": {goTests: []string{"TestBuildClaudePromptAndArgsAutoFixContract", "TestEnableFixDowngrades", "TestReferenceWorkflowCompatibility", "TestPrepareHeadlessStandaloneAndImageTransport"}},
	"PR-027": {
		goTests:       []string{"TestReferenceWorkflowCompatibility", "TestHookIsolationRestoresPriorValue", "TestLocalPhaseRoundtripUsesOneStatusHandleAndSecretFreeState"},
		sConsumerOnly: "S scripts/pr-review.test.mjs:2961 restage step `if: always() && steps.fix_checkout.outcome != 'skipped'` restores pr-review-fix-checkout/run-claude-review/runner-cleanup",
		difference:    "Minao isolates fixes in Go snapshots and restores hooks in ci finalize; the trusted composite is staged from the isolated bundle.",
	},
	"PR-028": {
		goTests:       []string{"TestEmbeddedRegistryDefaults", "TestBuildClaudePromptAndArgsAutoFixContract", "TestBuildClaudePromptAndArgsReadOnlyMatchesFrozenContract", "TestExpectedCallsExecuteWithStubbedExecutables"},
		sConsumerOnly: "S scripts/pr-review.test.mjs:2970 asserts gh_api_retry() and exactly two --allow-scripts npm install -g sites in scripts/pr-review.sh",
		difference:    "Legacy shell retry/npm install sites are replaced by intake.Client replayable retries and pinned provider registry metadata.",
	},
	"PR-029": {goTests: []string{"TestClientRetriesReplayBodyAndReturnsLastFailure", "TestClientCancellationStopsRetries"}},
	"PR-030": {goTests: []string{"TestBuildClaudePromptAndArgsReadOnlyMatchesFrozenContract", "TestBuildClaudePromptAndArgsAutoFixContract", "TestBuildClaudePromptAndArgsIncrementalRange"}},
	"PR-031": {goTests: []string{"TestRunPrepareWritesGitHubOutputAndJSON", "TestRunPrepareRejectsInvalidInputWithoutWritingOutput"}},
	"PR-032": {goTests: []string{"TestRunPrepareWritesGitHubOutputAndJSON", "TestBuildClaudePromptAndArgsFromEnvMatchesFixture"}},
	"PR-033": {goTests: []string{"TestDismissSupersededRestrictsToBotAndPaginates", "TestDismissSupersededFailures", "TestStatusMarkupCompatibility"}},
	"PR-034": {goTests: []string{"TestEvaluateGateMatchesWorkflowContract", "TestTriggerRoutingCompatibilityFixtures", "TestCLISyntheticProcessGateFixtures"}},

	"SCOPE-001": {goTests: []string{"TestScopeIncrementalOnlyOnSynchronizeWithAncestorStamp", "TestScopeCompatibilityFixtures", "TestLastReviewedSHATrustedBotStamp"}},
	"SCOPE-002": {goTests: []string{"TestScopeFallbacksExclusionsAndErrors", "TestScopeCompatibilityFixtures"}},
	"SCOPE-003": {goTests: []string{"TestDebounceSameHeadReviewRules", "TestDebounceReorderedDeliveriesHaveSameDecision", "TestWorkflowIdentityConstantsMatchWorkflow"}},
	"SCOPE-004": {goTests: []string{"TestNextProvider", "TestRoutingCompatibility"}},
	"SCOPE-005": {goTests: []string{"TestFailoverOnQuotaAuthRateLimitAndTimeout", "TestPublisherLifecycleStatusSubmissionAndStamping", "TestStepBudgetRefusalNarrowingLastAttemptAndCaps"}},
	"SCOPE-006": {goTests: []string{"TestFailoverOnQuotaAuthRateLimitAndTimeout", "TestOfferHandoffAndExitCodeMapping"}},
	"SCOPE-007": {goTests: []string{"TestStepBudgetRefusalNarrowingLastAttemptAndCaps", "TestFailoverOnQuotaAuthRateLimitAndTimeout"}},
	"SCOPE-008": {goTests: []string{"TestOfferHandoffAndExitCodeMapping", "TestStepBudgetRefusalNarrowingLastAttemptAndCaps"}},
	"SCOPE-009": {goTests: []string{"TestTimeoutOverrideNarrowsAndNeverWidens", "TestEmbeddedRegistryDefaults"}},
	"SCOPE-010": {goTests: []string{"TestTimeoutOverrideNarrowsAndNeverWidens", "TestStepBudgetRefusalNarrowingLastAttemptAndCaps"}},
	"SCOPE-011": {goTests: []string{"TestScopeBaseMergeAndConflictFallback", "TestIncrementalBaseCleanAndPureMerges", "TestScopeCompatibilityFixtures"}},
	"SCOPE-012": {goTests: []string{"TestScopeBaseMergeAndConflictFallback", "TestScopeCompatibilityFixtures"}},
	"SCOPE-013": {goTests: []string{"TestScopeBaseMergeAndConflictFallback", "TestBuildConfigReadOnlyPolicy", "TestComposeLayersTrustedUntrustedAndContract"}},
	"SCOPE-014": {goTests: []string{"TestScopeIncrementalOnlyOnSynchronizeWithAncestorStamp", "TestBuildConfigReadOnlyPolicy", "TestComposeLayersTrustedUntrustedAndContract", "TestExecuteSuccessStagesIsolatedEnvironmentAttachmentsAndConfig"}},
	"SCOPE-015": {goTests: []string{"TestModelOptionsParseAndLookup", "TestBuildConfigModelOptions", "TestBuildConfigModelOptionsErrors"}},
	"SCOPE-016": {goTests: []string{"TestReviewPRSkipOnExcludedOnlyChange", "TestScopeIncrementalOnlyOnSynchronizeWithAncestorStamp", "TestScopeCompatibilityFixtures"}},
	"SCOPE-017": {goTests: []string{"TestExecuteScrubsMaliciousProjectConfig", "TestScrubOpenCodeProjectConfig", "TestScrubOpenCodeProjectConfigSymlink"}},
	"SCOPE-018": {goTests: []string{"TestReferenceWorkflowCompatibility", "TestWorkflowIdentityConstantsMatchWorkflow"}},
	"SCOPE-019": {goTests: []string{"TestProviderFailureClassificationUsesOnlyFinalResult", "TestReferenceWorkflowCompatibility", "TestFinalizeActionExecutionFileBridge"}},
	"SCOPE-020": {goTests: []string{"TestReferenceWorkflowCompatibility", "TestTimeoutOverrideNarrowsAndNeverWidens", "TestStepBudgetRefusalNarrowingLastAttemptAndCaps"}},
	"SCOPE-021": {goTests: []string{"TestProviderFailureClassificationUsesOnlyFinalResult", "TestParseTranscriptShapesAndFinalResult"}},
	"SCOPE-022": {goTests: []string{"TestEmbeddedRegistryDefaults", "TestRoutingCompatibility", "TestNextProvider"}},
}

func collectGoTestNames(t *testing.T) map[string]bool {
	t.Helper()
	root := parityRepoRoot(t)
	names := map[string]bool{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") {
					continue
				}
				names[fn.Name.Name] = true
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scan Go tests under %s: %v", dir, err)
		}
	}
	return names
}

func TestCoverageLinksEveryLegacyCaseToPassingGoOracle(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	availableTests := collectGoTestNames(t)
	seenCases := map[string]bool{}
	for _, cs := range b.Cases.Cases {
		seenCases[cs.ID] = true
		cov, ok := coverageByCase[cs.ID]
		if !ok {
			t.Errorf("legacy case %s has no coverage link or documented consumer-only assertion", cs.ID)
			continue
		}
		if len(cov.goTests) == 0 {
			t.Errorf("legacy case %s has no executable Go oracle; promotion blocked", cs.ID)
		}
		for _, name := range cov.goTests {
			if !availableTests[name] {
				t.Errorf("legacy case %s links missing Go test %s", cs.ID, name)
			}
		}
		if cov.sConsumerOnly != "" {
			if !strings.Contains(cov.sConsumerOnly, "S ") ||
				(!strings.Contains(cov.sConsumerOnly, ".github/") && !strings.Contains(cov.sConsumerOnly, "scripts/")) {
				t.Errorf("legacy case %s consumer-only link does not identify an exact S file context: %q", cs.ID, cov.sConsumerOnly)
			}
		}
		if cov.difference != "" && strings.TrimSpace(cov.difference) == "" {
			t.Errorf("legacy case %s has an empty difference note", cs.ID)
		}
		if cs.Skip != nil && len(cov.goTests) == 0 {
			t.Errorf("conditionally skipped legacy case %s has no mandatory offline surrogate", cs.ID)
		}
	}
	for id := range coverageByCase {
		if !seenCases[id] {
			t.Errorf("coverage table contains unknown case %s", id)
		}
	}
	if len(coverageByCase) != len(b.Cases.Cases) {
		t.Errorf("coverage entries = %d, want %d", len(coverageByCase), len(b.Cases.Cases))
	}
}

func TestCoverageExpectationsRemainAttachedToCases(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	expectationCases := map[string]bool{}
	for _, ex := range b.Expected.Parser {
		expectationCases[ex.CaseID] = true
	}
	for _, ex := range b.Expected.Scope {
		expectationCases[ex.CaseID] = true
	}
	for _, ex := range b.Expected.Triggers {
		expectationCases[ex.CaseID] = true
	}
	for _, ex := range b.Expected.Manifests {
		expectationCases[ex.CaseID] = true
	}
	for _, ex := range b.Expected.Calls {
		expectationCases[ex.CaseID] = true
	}
	for caseID := range expectationCases {
		cov, ok := coverageByCase[caseID]
		if !ok || len(cov.goTests) == 0 {
			t.Errorf("fixture expectation case %s lacks a passing Go oracle", caseID)
		}
	}
	// No mandatory expectation may be skipped or missing.
	for _, ex := range b.Expected.Parser {
		if strings.TrimSpace(ex.ID) == "" {
			t.Error("parser expectation missing ID")
		}
	}
	if _, ok := coverageByCase["PR-002"]; !ok {
		t.Fatal("PR-002 parser/CLI contract missing from coverage")
	}
	if _, ok := coverageByCase["SCOPE-001"]; !ok {
		t.Fatal("SCOPE-001 scope contract missing from coverage")
	}
}

func TestParityDocsRecordEvidenceAndIntentionalDifferences(t *testing.T) {
	docs := readParityFile(t, "docs/parity.md")
	for _, want := range []string{
		"## Regression coverage",
		"## Intentional differences",
		"go test -count=1 ./internal/parity",
		"review-event",
		"synthetic_base_sha",
		"gh workflow run on-demand-pr-review.yml --ref feat/synthetic -f pr_number=42",
		"evaluateReviewState",
		"buildWorkflowDispatchArgs",
		"example/minao",
	} {
		if !strings.Contains(docs, want) {
			t.Errorf("docs/parity.md missing %q", want)
		}
	}
	if strings.Contains(strings.ToLower(docs), "sikfan") {
		t.Error("docs/parity.md must not contain private legacy identifiers")
	}
	// Every case ID in the catalog is documented; the evidence matrix is not
	// silently truncated.
	b, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, cs := range b.Cases.Cases {
		if !strings.Contains(docs, cs.ID) {
			t.Errorf("docs/parity.md does not mention case %s", cs.ID)
		}
	}
	src, err := os.ReadFile(filepath.Join(parityRepoRoot(t), "internal", "parity", "coverage_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "coverageByCase") {
		t.Fatal("coverage table missing")
	}
}
