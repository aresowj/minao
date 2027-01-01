package ci

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/input/privacy"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/rules"
	"github.com/aresowj/minao/internal/workspace"
)

// Prepare resolves the trigger, head, scope, provider route, auto-fix grant,
// action prompt, durable status handle, and credential-free phase state.
func (r *Runner) Prepare(ctx context.Context, req PrepareRequest) (PrepareResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PrepareResult{}, wrapContext("ci.prepare", err)
	}
	stateDir, err := cleanAbsPath(req.StateDir, "state-dir")
	if err != nil {
		return PrepareResult{}, err
	}
	trustedRoot, err := cleanAbsPath(req.TrustedRoot, "trusted-root")
	if err != nil {
		return PrepareResult{}, err
	}
	policyRoot, err := cleanAbsPath(req.PolicyRoot, "policy-root")
	if err != nil {
		return PrepareResult{}, err
	}
	workspaceDir, err := cleanAbsPath(firstNonEmpty(req.Workspace, r.opts.WorkDir), "workspace")
	if err != nil {
		return PrepareResult{}, err
	}
	if err := validateTrustedRoots(trustedRoot, policyRoot, workspaceDir, stateDir); err != nil {
		return PrepareResult{}, err
	}
	if err := EnsureStateDir(stateDir); err != nil {
		return PrepareResult{}, err
	}
	if _, err := os.Lstat(StateFilePath(stateDir)); err == nil {
		return PrepareResult{}, invalid("ci.prepare", "state directory already contains phase state")
	} else if !errors.Is(err, os.ErrNotExist) {
		return PrepareResult{}, invalid("ci.prepare", "inspect state directory: %v", err)
	}
	if _, err := os.Lstat(StatusHandlePath(stateDir)); err == nil {
		return PrepareResult{}, invalid("ci.prepare", "state directory already contains a status handle")
	} else if !errors.Is(err, os.ErrNotExist) {
		return PrepareResult{}, invalid("ci.prepare", "inspect state directory: %v", err)
	}

	eventName := strings.TrimSpace(req.EventName)
	if eventName == "" {
		eventName = r.env("GITHUB_EVENT_NAME")
	}
	if eventName == "" {
		return PrepareResult{}, invalid("ci.prepare", "event name is required")
	}
	payload, err := r.eventPayload(req.EventPath, req.EventData)
	if err != nil {
		return PrepareResult{}, err
	}
	event, err := intake.ParseWebhook(eventName, payload)
	if err != nil {
		return PrepareResult{}, invalid("ci.prepare", "%v", err)
	}
	repo := strings.TrimSpace(firstNonEmpty(req.Repository, event.Repository, r.env("GITHUB_REPOSITORY")))
	if _, err := intake.RepositoryPath(repo); err != nil {
		return PrepareResult{}, invalid("ci.prepare", "repository: %v", err)
	}
	event.Repository = repo
	runID := strings.TrimSpace(firstNonEmpty(req.RunID, r.env("GITHUB_RUN_ID")))
	event.RunID = runID
	prNumber := req.PRNumber
	if prNumber <= 0 {
		prNumber = event.Number()
	}
	if prNumber <= 0 {
		return PrepareResult{}, invalid("ci.prepare", "PR number is required")
	}
	event.IssueNumber = 0
	event.PRNumber = prNumber

	explicitSettings, err := r.envSettings(provider.Settings{})
	if err != nil {
		return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.config", err)
	}
	cfg, err := r.loadConfig(ctx, policyRoot, workspaceDir, explicitSettings)
	if err != nil {
		return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.config", err)
	}
	triggerPolicy, err := intake.NewTriggerPolicy(cfg.Registry)
	if err != nil {
		return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.config", err)
	}
	trigger, err := intake.ResolveTriggerWithPolicy(event, triggerPolicy)
	if err != nil {
		return PrepareResult{}, invalid("ci.prepare", "trigger: %v", err)
	}
	reviewers, err := parseDispatchReviewers(eventName, payload)
	if err != nil {
		return PrepareResult{}, invalid("ci.prepare", "%v", err)
	}
	approvalPolicy := cfg.Publication.Approval
	if override, err := parseDispatchApprovalPolicy(eventName, payload); err != nil {
		return PrepareResult{}, invalid("ci.prepare", "%v", err)
	} else if override != "" {
		approvalPolicy = override
	}
	normalizedApproval, err := publish.NormalizeApprovalPolicy(approvalPolicy)
	if err != nil {
		return PrepareResult{}, invalid("ci.prepare", "%v", err)
	}
	client, err := r.githubClient()
	if err != nil {
		return PrepareResult{}, wrapClass(err, review.ClassInvalidRequest, "ci.prepare")
	}
	pr, err := intake.FetchPullRequest(ctx, client, repo, prNumber)
	if err != nil {
		return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.pr", err)
	}
	resolved, err := intake.ResolveHead(ctx, client, repo, event)
	if err != nil {
		return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.head", err)
	}
	if resolved.SHA != pr.HeadSHA {
		return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.head",
			fmt.Errorf("%w: PR head is %s but event head is %s", ErrHeadMoved, pr.HeadSHA, resolved.SHA))
	}

	title, titleRedacted := privacy.RedactContent(pr.Title)
	state := PhaseState{
		Version:        StateVersion,
		Phase:          PhasePrepared,
		RunID:          runID,
		Repository:     repo,
		PRNumber:       pr.Number,
		Trigger:        trigger.Trigger,
		EventName:      eventName,
		Title:          title,
		TitleRedacted:  titleRedacted,
		Author:         pr.Author,
		HeadSHA:        pr.HeadSHA,
		BaseSHA:        pr.BaseSHA,
		HeadRef:        pr.HeadRef,
		BaseRef:        pr.BaseRef,
		HeadRepository: pr.HeadRepository,
		Fork:           pr.Fork || resolved.Fork,
		TrustedHead:    pr.TrustedHead() && !pr.Fork && resolved.Trusted,
		Reviewers:      append([]string(nil), reviewers...),
		ApprovalPolicy: string(normalizedApproval),
		TrustedRoot:    trustedRoot,
		PolicyRoot:     policyRoot,
		Workspace:      workspaceDir,
		UpdatedAt:      r.nowString(),
	}
	if state.TrustedHead {
		state.CheckoutRef = pr.HeadSHA
	}

	// Fork or untrusted heads are skipped secret-free: no provider/auth
	// resolution, no workspace mutation, no status comment, no model call.
	if !state.TrustedHead {
		state.AuthMode = AuthModeSkip
		state.Phase = PhaseSkipped
		state.SkipReason = "fork or untrusted PR head is not eligible for review"
		state.Scope = ScopeState{HeadSHA: pr.HeadSHA, Skip: true, Reason: state.SkipReason}
		if err := r.saveCheckedState(stateDir, &state, client); err != nil {
			return PrepareResult{}, err
		}
		return PrepareResult{
			StateVersion: StateVersion,
			AuthMode:     AuthModeSkip,
			Skip:         true,
			SkipReason:   state.SkipReason,
		}, nil
	}

	headNow, err := r.gitOutput(ctx, workspaceDir, nil, "rev-parse", "HEAD")
	if err != nil || !strings.EqualFold(headNow, state.HeadSHA) {
		return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.workspace",
			errors.New("workspace checkout does not match the resolved same-repository PR head"))
	}
	state.RepositoryContext = req.RepositoryContext
	originURL, originErr := r.gitOutput(ctx, workspaceDir, nil, "remote", "get-url", "origin")
	if originErr != nil || strings.TrimSpace(originURL) == "" {
		return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.origin",
			errors.New("workspace origin remote could not be resolved"))
	}
	rawFetches, fetchErr := r.gitRawOutput(ctx, workspaceDir, nil, "config", "--local", "--null", "--get-all", "remote.origin.fetch")
	var originFetches []string
	if fetchErr == nil {
		for _, item := range strings.Split(string(rawFetches), "\x00") {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			if err := validateSafeConfigValue("remote.origin.fetch", trimmed); err != nil {
				return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.origin", err)
			}
			originFetches = append(originFetches, trimmed)
		}
	}
	if fetchErr != nil || len(originFetches) == 0 {
		return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.origin",
			errors.New("workspace origin fetch refspec could not be resolved"))
	}
	sanitizedOrigin := sanitizeOriginURL(originURL)
	if sanitizedOrigin == "" {
		return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.origin",
			errors.New("workspace origin remote contained unsafe or credential-bearing content"))
	}
	state.OriginURL = sanitizedOrigin
	state.OriginFetch = originFetches[len(originFetches)-1]
	state.OriginFetches = originFetches

	snapshot, err := r.newSnapshot(ctx, stateDir, workspaceDir, state.HeadSHA, state.BaseSHA)
	if err != nil {
		return PrepareResult{}, err
	}
	defer func() { _ = snapshot.Close() }()
	baseSHA := state.BaseSHA
	if baseSHA == "" {
		resolvedBase, resolveErr := gitinput.ResolveCommit(ctx, snapshot.Dir(), "origin/"+state.BaseRef)
		if resolveErr != nil {
			return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.base", resolveErr)
		}
		baseSHA = resolvedBase
		state.BaseSHA = baseSHA
	}
	eventForScope := gitinput.EventManual
	if eventName == intake.EventPullRequest && event.Action == intake.ActionSynchronize {
		eventForScope = gitinput.EventSynchronize
	}
	lastReviewed := ""
	if eventForScope == gitinput.EventSynchronize {
		if sha, lastErr := intake.LastReviewedSHA(ctx, client, repo, pr.Number); lastErr == nil {
			lastReviewed = sha
		}
	}
	resolver, err := gitinput.NewScopeResolver(snapshot.Dir(), gitinput.DiffOptions{
		TrustedExclusions: cfg.InputExclusions(),
	})
	if err != nil {
		return PrepareResult{}, err
	}
	scope, err := resolver.Resolve(ctx, gitinput.ScopeRequest{
		HeadSHA:         state.HeadSHA,
		BaseSHA:         baseSHA,
		BaseName:        state.BaseRef,
		Event:           eventForScope,
		LastReviewedSHA: lastReviewed,
	})
	if err != nil {
		return PrepareResult{}, err
	}
	state.Scope = ScopeState{
		Mode:            string(scope.Mode),
		BaseSHA:         scope.BaseSHA,
		HeadSHA:         scope.HeadSHA,
		LastReviewedSHA: scope.LastReviewedSHA,
		MergeBase:       scope.MergeBase,
		BaseMerged:      scope.BaseMerged,
		Skip:            scope.Skip,
		Reason:          scope.Reason,
	}
	if scope.Skip {
		state.AuthMode = AuthModeSkip
		state.Phase = PhaseSkipped
		state.SkipReason = scope.Reason
		if err := r.saveCheckedState(stateDir, &state, client); err != nil {
			return PrepareResult{}, err
		}
		return PrepareResult{
			StateVersion: StateVersion,
			AuthMode:     AuthModeSkip,
			Skip:         true,
			SkipReason:   scope.Reason,
		}, nil
	}

	explicitProvider := ""
	if trigger.ExplicitProvider {
		explicitProvider = trigger.Provider
	}
	checkOpts := provider.CheckOptions{FreshOpenCode: r.envBool("MINAO_FRESH_OPENCODE", "PR_REVIEW_FRESH_OPENCODE")}
	selection, err := cfg.Resolve(ctx, provider.Settings{
		Provider: explicitProvider,
		Model:    trigger.ModelOverride,
	}, r.discovery(), checkOpts)
	if err != nil {
		class := review.ClassInvalidRequest
		var noUsable *provider.NoUsableProviderError
		if errors.As(err, &noUsable) {
			class = review.ClassUnavailable
		}
		return PrepareResult{}, review.WrapError(class, "ci.prepare.route", err)
	}
	effort := selection.Effort
	effortOverride := ""
	if strings.TrimSpace(cfg.Settings.Effort) != "" {
		effort = strings.TrimSpace(cfg.Settings.Effort)
		effortOverride = effort
	}
	if strings.TrimSpace(trigger.EffortOverride) != "" {
		effort = strings.TrimSpace(trigger.EffortOverride)
		effortOverride = effort
	}
	if len(effort) > 64 || !effortTokenRE.MatchString(effort) {
		return PrepareResult{}, invalid("ci.prepare", "effort override is invalid")
	}
	authMode := AuthModeLocal
	if selection.Harness == "claude" {
		switch {
		case r.env("CLAUDE_CODE_OAUTH_TOKEN") != "":
			authMode = AuthModeOAuth
		case r.env("ANTHROPIC_FEDERATION_RULE_ID") != "":
			authMode = AuthModeWIF
		}
	}
	if authMode == AuthModeOAuth || authMode == AuthModeWIF {
		if err := validateTrustedComposite(trustedRoot); err != nil {
			return PrepareResult{}, err
		}
	}

	fixRequested := trigger.AutoFix
	state.AutoFixRequested = fixRequested
	grant := policy.FixGrant{}
	if fixRequested {
		meta := policy.PullRequestMetadata{
			HeadRefName:       pr.HeadRef,
			BaseRefName:       pr.BaseRef,
			HeadRefOID:        pr.HeadSHA,
			IsCrossRepository: pr.Fork || !state.TrustedHead,
		}
		var fetchErr error
		grant, fetchErr = workspace.ResolveAutofix(ctx, workspace.AutofixOptions{
			RepoDir:  workspaceDir,
			PRNumber: strconv.Itoa(pr.Number),
			FetchMetadata: func(context.Context) (policy.PullRequestMetadata, error) {
				return meta, nil
			},
			GitPath: r.opts.GitPath,
			Env:     isolatedGitEnv(r.opts.Environ),
			Timeout: 2 * time.Minute,
		})
		if fetchErr != nil {
			if ctx.Err() != nil {
				return PrepareResult{}, wrapContext("ci.prepare.fix", ctx.Err())
			}
			return PrepareResult{}, fetchErr
		}
		if !grant.AllowFix {
			reason := strings.TrimSpace(grant.DenyReason)
			if reason == "" {
				reason = "auto-fix was not authorized for this target"
			}
			state.AutoFix = false
			state.AutoFixDeniedReason = reason
		} else if !policy.BackendFixCapable(selection.Harness) {
			downgraded := policy.ValidateFixForBackend(grant, true, true, selection.Harness)
			state.AutoFix = false
			state.AutoFixDeniedReason = firstNonEmpty(downgraded.DenyReason, "auto-fix is not available for this backend")
			grant = downgraded
		} else {
			state.AutoFix = true
		}
	}
	state.FixGrant = grant
	if state.AutoFix && !grant.AllowFix {
		state.AutoFix = false
		state.AutoFixDeniedReason = firstNonEmpty(grant.DenyReason, "auto-fix was not authorized for this target")
	}

	// Neutralize untrusted workspace config and isolate hooks before the
	// Claude composite action runs in the checkout. Local backends use the
	// isolated snapshot instead.
	var restoreHooksOnError bool
	if authMode == AuthModeOAuth || authMode == AuthModeWIF {
		hooks, hookErr := workspace.IsolateHooks(ctx, workspace.HookIsolationOptions{
			RepoDir:  workspaceDir,
			HooksDir: filepath.Join(stateDir, "empty-hooks"),
			GitPath:  r.opts.GitPath,
			Env:      isolatedGitEnv(r.opts.Environ),
			Timeout:  30 * time.Second,
		})
		if hookErr != nil {
			return PrepareResult{}, hookErr
		}
		prior, hadPrior := hooks.Prior()
		state.Hooks = HooksState{
			Captured:  hooks.Captured(),
			HadPrior:  hadPrior,
			PriorPath: prior,
			Isolated:  hooks.Active(),
		}
		preservedHooks, preserveErr := captureWorkspaceGitHooks(workspaceDir, filepath.Join(stateDir, hooksBackupDirName))
		if preserveErr != nil {
			_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.HeadSHA, state.Hooks)
			return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.hooks", preserveErr)
		}
		state.Hooks.Preserved = true
		state.Hooks.GitHooks = preservedHooks
		restoreHooksOnError = true
		if err := neutralizeWorkspaceConfig(ctx, r, workspaceDir); err != nil {
			_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.HeadSHA, state.Hooks)
			return PrepareResult{}, err
		}
		if state.AutoFix {
			if downgraded, setupErr := r.prepareActionFixCheckout(ctx, stateDir, workspaceDir, grant); setupErr != nil {
				_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.HeadSHA, state.Hooks)
				return PrepareResult{}, setupErr
			} else if !downgraded.AllowFix {
				grant = downgraded
				state.FixGrant = grant
				state.AutoFix = false
				state.AutoFixDeniedReason = firstNonEmpty(grant.DenyReason, "auto-fix could not be prepared")
			}
		}
	}

	state.Provider = selection.Provider
	state.Harness = selection.Harness
	state.Model = selection.Model
	state.Effort = effort
	state.EffortOverride = effortOverride
	state.AuthMode = authMode
	var profile *provider.ResolvedProfile
	if selectedName := strings.TrimSpace(cfg.Settings.Profile); selectedName != "" {
		active, activeErr := cfg.ActiveProfile()
		if activeErr != nil {
			return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.profile", activeErr)
		}
		state.Profile = selectedName
		if active != nil {
			canonical := active.Clone()
			if override := strings.TrimSpace(trigger.EffortOverride); override != "" {
				canonical.Effort = override
			}
			profile = &canonical
			state.ProfileSnapshot = snapshotProfile(selectedName, canonical)
		}
	}
	repoProvider, repoModel := cfg.RepoOverride()
	state.ProfileRoute = profile != nil && repoProvider == "" && repoModel == "" &&
		strings.TrimSpace(explicitProvider) == "" && strings.TrimSpace(trigger.ModelOverride) == ""
	state.Request = review.ReviewRequest{
		ID:           fmt.Sprintf("minao-pr-%d-%s", pr.Number, state.HeadSHA[:12]),
		Repository:   repo,
		Subject:      fmt.Sprintf("pull request #%d", pr.Number),
		Instructions: defaultReviewInstructions(pr.Number),
		Metadata: map[string]string{
			"input_mode": "pr",
			"pr_number":  strconv.Itoa(pr.Number),
			"trigger":    state.Trigger,
		},
	}
	if err := state.Request.Validate(); err != nil {
		return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.request", err)
	}

	reviewChanges, changeLimitations := scope.Changes.ReviewChanges()
	applicableRules, prepareLimitations := evaluatePreparePathRules(cfg.PathRules, reviewChanges, changeLimitations)
	prepareResult := PrepareResult{
		StateVersion:        StateVersion,
		AuthMode:            authMode,
		Provider:            state.Provider,
		Harness:             state.Harness,
		Model:               state.Model,
		Effort:              state.Effort,
		AutoFix:             state.AutoFix,
		AutoFixDeniedReason: state.AutoFixDeniedReason,
		Skip:                false,
		Limitations:         prepareLimitations,
	}
	if authMode == AuthModeOAuth || authMode == AuthModeWIF {
		if r.opts.ActionPlanner == nil {
			return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.action", errors.New("Claude action planner is not configured"))
		}
		planInput := ActionPlanInput{
			ProjectInstructions:  cfg.ProjectInstructions,
			PathRules:            rules.RenderTrustedMarkdown(applicableRules),
			PRNumber:             strconv.Itoa(pr.Number),
			AutoFix:              state.AutoFix,
			ReviewMode:           state.Scope.Mode,
			LastReviewedSHA:      state.Scope.LastReviewedSHA,
			ReviewHead:           state.HeadSHA,
			ReviewBase:           state.Scope.BaseSHA,
			Model:                state.Model,
			Effort:               state.Effort,
			GitHubRepository:     repo,
			GitHubWorkspace:      workspaceDir,
			Home:                 r.opts.Home,
			ShellMode:            cfg.Settings.Permissions.Shell,
			AllowedShellCommands: append([]string(nil), cfg.Settings.Permissions.AllowedCommands...),
		}
		if profile != nil {
			planInput.Focus = profile.Focus
			planInput.Criteria = profile.Criteria
		}
		plan, planErr := r.opts.ActionPlanner(planInput)
		if planErr != nil {
			if restoreHooksOnError {
				_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.HeadSHA, state.Hooks)
			}
			return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.action", planErr)
		}
		prepareResult.ClaudePrompt = plan.Prompt
		prepareResult.ClaudeArgs = plan.Args
		prepareResult.PromptBytes = len(plan.Prompt)
		prepareResult.PromptSHA256 = sha256Hex(plan.Prompt)
	}

	// Persist prepared state before creating the status comment, then save the
	// durable handle immediately after creation.
	state.Finalized = false
	if err := r.saveCheckedState(stateDir, &state, client); err != nil {
		if restoreHooksOnError {
			_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.HeadSHA, state.Hooks)
		}
		return PrepareResult{}, err
	}
	meta := publish.RunMetadata{
		Provider:       state.Provider,
		Harness:        state.Harness,
		Model:          state.Model,
		Effort:         state.Effort,
		WorkflowRunURL: r.workflowRunURL(repo, runID),
	}
	notes := r.statusNotes(&state)
	writer, err := publish.NewStatusWriter(publish.StatusWriterOptions{
		Client:     client,
		Repository: state.Repository,
		PRNumber:   state.PRNumber,
		Metadata:   meta,
	})
	if err != nil {
		if restoreHooksOnError {
			_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.HeadSHA, state.Hooks)
		}
		return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.status", err)
	}
	if err := writer.Finalize(ctx, publish.StatusReport{
		Kind:     publish.StatusInProgress,
		Metadata: meta,
		Notes:    notes,
	}, ""); err != nil {
		if restoreHooksOnError {
			_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.HeadSHA, state.Hooks)
		}
		return PrepareResult{}, err
	}
	handle := writer.Handle()
	if handle.CommentID <= 0 {
		return PrepareResult{}, review.WrapError(review.ClassInternal, "ci.prepare.status", errors.New("status comment creation returned no handle"))
	}
	if err := SaveStatusHandle(stateDir, handle); err != nil {
		return PrepareResult{}, err
	}
	state.StatusHandleWritten = true
	state.UpdatedAt = r.nowString()
	if err := r.saveCheckedState(stateDir, &state, client); err != nil {
		return PrepareResult{}, err
	}
	prepareResult.CommentID = handle.CommentID
	return prepareResult, nil
}

func evaluatePreparePathRules(ruleList []rules.Rule, changes []review.ChangedFile, changeLimitations []string) ([]rules.Rule, []string) {
	matched, matchLimitations := rules.MatchWithLimitations(ruleList, changes)
	limitations := append([]string(nil), changeLimitations...)
	for _, limitation := range matchLimitations {
		if !slices.Contains(limitations, limitation) {
			limitations = append(limitations, limitation)
		}
	}
	return matched, limitations
}

func defaultReviewInstructions(prNumber int) string {
	return fmt.Sprintf("Review pull request #%d for correctness, security vulnerabilities, regressions, and maintainability. Focus on the changed lines and their direct impact, report only actionable findings with exact locations, and end with the required review verdict line.", prNumber)
}
