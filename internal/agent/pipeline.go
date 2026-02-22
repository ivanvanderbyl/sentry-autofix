package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
	"google.golang.org/adk/agent/workflowagents/sequentialagent"
	"google.golang.org/adk/model"
	"google.golang.org/adk/runner"
	"google.golang.org/adk/session"
	"google.golang.org/adk/tool"
	"google.golang.org/adk/tool/functiontool"
	"google.golang.org/genai"

	"github.com/ivanvanderbyl/sentry-agent/internal/config"
	"github.com/ivanvanderbyl/sentry-agent/internal/db"
	gh "github.com/ivanvanderbyl/sentry-agent/internal/github"
	"github.com/ivanvanderbyl/sentry-agent/internal/sandbox"
	"github.com/ivanvanderbyl/sentry-agent/internal/sentry"
	"github.com/ivanvanderbyl/sentry-agent/internal/slack"
	"github.com/ivanvanderbyl/sentry-agent/internal/tools"
)

const (
	appName            = "sentry-agent"
	maxPipelineRetries = 3
	maxConcurrentRuns  = 5
)

// EventHandler is called for each event emitted by the pipeline.
type EventHandler func(event *session.Event)

// Pipeline is the main agent pipeline that processes Sentry issues.
// Per-request agents and runners are built inside ProcessIssue to avoid
// shared mutable state between concurrent webhook requests.
type Pipeline struct {
	mdl          model.LLM
	sentryClient *sentry.Client
	ghClient     *gh.Client
	slackClient  *slack.Client
	store        *db.Store
	cfg          *config.Config
	logger       *slog.Logger
	sandboxCfg   sandbox.Config
	eventHandler EventHandler
	progress     *ProgressWriter
	sem          chan struct{}
}

// SetEventHandler sets a callback that receives each pipeline event.
func (p *Pipeline) SetEventHandler(h EventHandler) {
	p.eventHandler = h
}

// SetProgressWriter enables coloured terminal progress output.
func (p *Pipeline) SetProgressWriter(pw *ProgressWriter) {
	p.progress = pw
}

// NewPipeline creates the pipeline orchestrator. Per-request tools, agents,
// and runners are constructed in ProcessIssue via buildRunner.
func NewPipeline(
	cfg *config.Config,
	mdl model.LLM,
	sentryClient *sentry.Client,
	ghClient *gh.Client,
	slackClient *slack.Client,
	store *db.Store,
	logger *slog.Logger,
) (*Pipeline, error) {
	return &Pipeline{
		mdl:          mdl,
		sentryClient: sentryClient,
		ghClient:     ghClient,
		slackClient:  slackClient,
		store:        store,
		cfg:          cfg,
		logger:       logger,
		sandboxCfg: sandbox.Config{
			BaseDir: cfg.SandboxDir,
			Token:   cfg.GitHubToken,
			Owner:   cfg.GitHubOwner,
		},
		sem: make(chan struct{}, maxConcurrentRuns),
	}, nil
}

// buildRunner creates per-request tools, agents, and a runner. Each call
// produces an isolated set of closures bound to the provided sandbox,
// eliminating shared mutable state between concurrent requests.
func (p *Pipeline) buildRunner(sb *sandbox.Sandbox) (*runner.Runner, session.Service, error) {
	deps := &tools.Dependencies{
		Sentry:  p.sentryClient,
		GitHub:  p.ghClient,
		Slack:   p.slackClient,
		Store:   p.store,
		Sandbox: sb,
	}

	// --- Build tools ---

	getSentryEventTool, err := functiontool.New(functiontool.Config{
		Name:        "get_sentry_event",
		Description: "Fetch detailed information about a Sentry issue including the latest event, stacktrace, breadcrumbs, and tags.",
	}, tools.GetSentryEvent(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating get_sentry_event tool: %w", err)
	}

	searchCodeTool, err := functiontool.New(functiontool.Config{
		Name:        "search_code",
		Description: "Search the codebase for a pattern using ripgrep. Returns matching lines with file paths and line numbers.",
	}, tools.SearchCode(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating search_code tool: %w", err)
	}

	searchCodeGitHubTool, err := functiontool.New(functiontool.Config{
		Name:        "search_code_github",
		Description: "Search a GitHub repository for code matching a query. Use this for initial discovery before the sandbox is set up.",
	}, tools.SearchCodeGitHub(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating search_code_github tool: %w", err)
	}

	readFileTool, err := functiontool.New(functiontool.Config{
		Name:        "read_file",
		Description: "Read the contents of a file from the sandbox working copy.",
	}, tools.ReadFile(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating read_file tool: %w", err)
	}

	readFileFromRepoTool, err := functiontool.New(functiontool.Config{
		Name:        "read_file_from_repo",
		Description: "Read a file's content from a GitHub repository at a specific ref.",
	}, tools.ReadFileFromRepo(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating read_file_from_repo tool: %w", err)
	}

	writeFileTool, err := functiontool.New(functiontool.Config{
		Name:        "write_file",
		Description: "Write content to a file in the sandbox working copy. Provide the complete file content.",
	}, tools.WriteFile(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating write_file tool: %w", err)
	}

	listFilesTool, err := functiontool.New(functiontool.Config{
		Name:        "list_files",
		Description: "List files in the sandbox matching a glob pattern (e.g., '*.go', '*.py').",
	}, tools.ListFiles(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating list_files tool: %w", err)
	}

	commitAndPushTool, err := functiontool.New(functiontool.Config{
		Name:        "commit_and_push",
		Description: "Stage all changes, commit with a message, and push to the remote branch.",
	}, tools.CommitAndPush(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating commit_and_push tool: %w", err)
	}

	getDiffTool, err := functiontool.New(functiontool.Config{
		Name:        "get_diff",
		Description: "Get the git diff of all current changes in the sandbox.",
	}, tools.GetDiff(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating get_diff tool: %w", err)
	}

	createPRTool, err := functiontool.New(functiontool.Config{
		Name:        "create_pull_request",
		Description: "Create a GitHub pull request from the fix branch to the base branch.",
	}, tools.CreatePR(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating create_pull_request tool: %w", err)
	}

	slackPostTool, err := functiontool.New(functiontool.Config{
		Name:        "slack_post",
		Description: "Post a message to the Slack channel. Optionally reply in a thread.",
	}, tools.SlackPost(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating slack_post tool: %w", err)
	}

	updateStatusTool, err := functiontool.New(functiontool.Config{
		Name:        "update_issue_status",
		Description: "Update the tracking status of a Sentry issue in our database.",
	}, tools.UpdateIssueStatus(deps))
	if err != nil {
		return nil, nil, fmt.Errorf("creating update_issue_status tool: %w", err)
	}

	// --- Build agents ---

	// trimContentsCallback caps the number of messages in a single agent's
	// turn to prevent intra-agent context bloat from many tool calls.
	//
	// Gemini requires strict conversation structure:
	//   - function_call (model) must be immediately followed by function_response (user)
	//   - function_response (user) must be immediately preceded by function_call (model)
	//   - conversation must start with a user turn
	//
	// To satisfy these constraints we preserve contents[0] (the user-text
	// context message injected by ADK's ConvertForeignEvent) and append the
	// most recent messages starting from a model turn so that
	// function_call/response pairs remain intact.
	trimContentsCallback := llmagent.BeforeModelCallback(
		func(ctx agent.CallbackContext, req *model.LLMRequest) (*model.LLMResponse, error) {
			const maxMessages = 30
			if len(req.Contents) <= maxMessages {
				return nil, nil
			}

			// Always keep the first message (user-text context from the
			// prior agent's output, converted to role="user" by ADK).
			first := req.Contents[0]

			// Take the most recent messages as the tail.
			tail := req.Contents[len(req.Contents)-(maxMessages-1):]

			// Advance to the first model turn so the conversation flows as:
			//   user_text → model → user(fn_response) → model → …
			// This keeps function_call/response pairs intact.
			for i, c := range tail {
				if c.Role == "model" {
					tail = tail[i:]
					break
				}
			}

			req.Contents = append([]*genai.Content{first}, tail...)
			return nil, nil
		},
	)

	globalInstruction := `You are an autonomous Sentry issue remediation agent. You work methodically:
1. Analyze errors thoroughly before acting
2. Search for context across the codebase
3. Make minimal, targeted fixes
4. Write clear PR descriptions
5. Always update tracking status

The current issue data is available in session state. Use tools to gather more context as needed.`

	triageAgent, err := llmagent.New(llmagent.Config{
		Name:  "triage",
		Model: p.mdl,
		Instruction: `You are the triage agent. Your job is to analyze a Sentry error event and produce a clear summary.

The Sentry issue ID is: {sentry_issue_id}
The repository is: {repo}
The project slug is: {project_slug}

{prior_context}

Steps:
1. Use get_sentry_event to fetch the full issue details
2. Analyze the stacktrace to identify the root cause
3. Identify the specific files and functions involved
4. Determine if this is a bug that can be fixed programmatically
5. Update the issue status to "triaging"
6. If prior context is provided, note what was previously tried and why it may have failed

Produce a structured analysis including:
- Error type and message
- Root cause hypothesis
- Affected files and line numbers
- Severity assessment
- Whether an automated fix is feasible
- If this is a regression: what the previous attempt got wrong and what should change`,
		Description:       "Analyzes incoming Sentry events and produces triage summaries.",
		GlobalInstruction: globalInstruction,
		IncludeContents:   llmagent.IncludeContentsNone,
		Tools:             []tool.Tool{getSentryEventTool, updateStatusTool},
		OutputKey:         "triage",
	})
	if err != nil {
		return nil, nil, fmt.Errorf("creating triage agent: %w", err)
	}

	searchAgent, err := llmagent.New(llmagent.Config{
		Name:  "code_search",
		Model: p.mdl,
		Instruction: `You are the code search agent. Using the triage analysis, search the codebase for relevant context.

Triage analysis:
{triage}

Repository: {repo}

Steps:
1. Search for the error-producing function and its callers
2. Read the affected files to understand the full context
3. Search for related tests
4. Search for similar patterns that might inform the fix
5. Look at recent changes to the affected code

Produce a comprehensive code context report including:
- The full content of affected functions/methods
- Related code that provides context
- Existing tests for the affected code
- Any relevant configuration or constants`,
		Description:          "Searches the codebase for context around the error.",
		GlobalInstruction:    globalInstruction,
		IncludeContents:      llmagent.IncludeContentsNone,
		BeforeModelCallbacks: []llmagent.BeforeModelCallback{trimContentsCallback},
		Tools:                []tool.Tool{searchCodeTool, searchCodeGitHubTool, readFileTool, readFileFromRepoTool, listFilesTool},
		OutputKey:            "temp:code_context",
	})
	if err != nil {
		return nil, nil, fmt.Errorf("creating code search agent: %w", err)
	}

	planAgent, err := llmagent.New(llmagent.Config{
		Name:  "planner",
		Model: p.mdl,
		Instruction: `You are the fix planner. Based on the triage and code context, create a detailed fix plan.

Triage: {triage}
Code Context: {temp:code_context}

Create a plan that includes:
1. Root cause explanation
2. Proposed fix with specific file changes
3. What tests should be added or modified
4. Risk assessment of the change
5. Any edge cases to consider

Be specific about exactly which lines to change and what the new code should look like.
Keep the fix minimal — only change what's necessary to resolve the error.`,
		Description:       "Plans the code fix based on triage and context.",
		GlobalInstruction: globalInstruction,
		IncludeContents:   llmagent.IncludeContentsNone,
		OutputKey:         "fix_plan",
	})
	if err != nil {
		return nil, nil, fmt.Errorf("creating planner agent: %w", err)
	}

	fixAgent, err := llmagent.New(llmagent.Config{
		Name:  "fixer",
		Model: p.mdl,
		Instruction: `You are the fixer agent. Implement the fix plan in the sandbox.

Fix Plan: {fix_plan}
Repository: {repo}
Branch: {branch}

Steps:
1. Update the issue status to "fixing"
2. Read the files that need to be changed
3. Write the corrected versions of those files
4. Review the diff to make sure changes are correct
5. Commit and push the changes with a clear commit message

Important:
- Write complete file contents when using write_file (not just diffs)
- Make minimal changes — only fix what's needed
- Write clear commit messages referencing the Sentry issue
- If writing tests, put them in the appropriate test file`,
		Description:          "Implements the code fix in the sandbox and pushes changes.",
		GlobalInstruction:    globalInstruction,
		IncludeContents:      llmagent.IncludeContentsNone,
		BeforeModelCallbacks: []llmagent.BeforeModelCallback{trimContentsCallback},
		Tools:                []tool.Tool{readFileTool, writeFileTool, searchCodeTool, listFilesTool, getDiffTool, commitAndPushTool, updateStatusTool},
		OutputKey:            "fix_result",
	})
	if err != nil {
		return nil, nil, fmt.Errorf("creating fixer agent: %w", err)
	}

	prAgent, err := llmagent.New(llmagent.Config{
		Name:  "pr_creator",
		Model: p.mdl,
		Instruction: `You are the PR creation agent. Create a pull request with the fix.

Fix Result: {fix_result}
Fix Plan: {fix_plan}
Triage: {triage}
Repository: {repo}
Branch: {branch}
Base Branch: {base_branch}
Sentry Issue ID: {sentry_issue_id}

Steps:
1. Create a pull request with:
   - A clear title mentioning the Sentry issue
   - A detailed body explaining:
     - What the error was
     - Root cause analysis
     - What the fix does
     - How to verify
   - Reference the Sentry issue URL
2. Update the issue status to "pr_open"
3. Post a notification to Slack about the PR

Format the PR body in markdown.`,
		Description:       "Creates a GitHub PR with the fix and notifies via Slack.",
		GlobalInstruction: globalInstruction,
		IncludeContents:   llmagent.IncludeContentsNone,
		Tools:             []tool.Tool{createPRTool, slackPostTool, updateStatusTool},
		OutputKey:         "pr_result",
	})
	if err != nil {
		return nil, nil, fmt.Errorf("creating PR creator agent: %w", err)
	}

	// --- Assemble the sequential pipeline ---

	subAgents := []agent.Agent{triageAgent, searchAgent, planAgent, fixAgent}
	pipelineDesc := "End-to-end pipeline: triage → search → plan → fix"
	if !p.cfg.SkipPR {
		subAgents = append(subAgents, prAgent)
		pipelineDesc += " → PR"
	}

	pipeline, err := sequentialagent.New(sequentialagent.Config{
		AgentConfig: agent.Config{
			Name:        "sentry_fix_pipeline",
			Description: pipelineDesc,
			SubAgents:   subAgents,
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("creating pipeline: %w", err)
	}

	// --- Create the runner ---

	sessSvc := session.InMemoryService()

	r, err := runner.New(runner.Config{
		AppName:        appName,
		Agent:          pipeline,
		SessionService: sessSvc,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("creating runner: %w", err)
	}

	return r, sessSvc, nil
}

// ProcessIssue runs the full pipeline for a Sentry issue.
func (p *Pipeline) ProcessIssue(ctx context.Context, issueID, projectSlug, repo string) error {
	// Limit concurrent pipeline runs.
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	p.logger.Info("processing sentry issue", "issue_id", issueID, "project", projectSlug, "repo", repo)

	// Determine branch name
	branchName := fmt.Sprintf("sentry-fix/%s", issueID)

	// Set up sandbox (per-request, isolated)
	sb := sandbox.New(p.sandboxCfg, repo, branchName)

	// Get the default branch info
	var baseBranch string
	if p.ghClient != nil {
		var err error
		baseBranch, _, err = p.ghClient.GetDefaultBranch(ctx, repo)
		if err != nil {
			return fmt.Errorf("getting default branch: %w", err)
		}
	} else {
		baseBranch = "main"
	}

	// Clone and set up sandbox
	if err := sb.Setup(ctx, baseBranch); err != nil {
		return fmt.Errorf("setting up sandbox: %w", err)
	}
	if sb.HasToken() {
		defer sb.Cleanup()
	}

	// Build per-request runner with the isolated sandbox.
	r, sessSvc, err := p.buildRunner(sb)
	if err != nil {
		return fmt.Errorf("building pipeline: %w", err)
	}

	// Load prior context from DB if this issue was previously attempted.
	// This gives agents context about what was tried before (especially on regression).
	var priorContext string
	if tracked, err := p.store.GetByIssueID(ctx, issueID); err == nil && tracked != nil {
		if tracked.FixPlan != "" || tracked.TriageOutput != "" {
			priorContext = formatPriorContext(tracked)
			p.logger.Info("injecting prior attempt context", "issue_id", issueID, "attempt", tracked.AttemptCount+1)
		}
	}

	// Create a session with initial state.
	// Pre-populate all output keys so that {key} instruction templates
	// don't fail with "state key does not exist" if an earlier agent errors.
	sessResp, err := sessSvc.Create(ctx, &session.CreateRequest{
		AppName: appName,
		UserID:  "sentry-webhook",
		State: map[string]any{
			"sentry_issue_id": issueID,
			"project_slug":    projectSlug,
			"repo":            repo,
			"branch":          branchName,
			"base_branch":     baseBranch,
			"prior_context":   priorContext,
			// Output keys from sequential agents (populated as they complete)
			"triage":            "",
			"temp:code_context": "",
			"fix_plan":          "",
			"fix_result":        "",
			"pr_result":         "",
		},
	})
	if err != nil {
		return fmt.Errorf("creating session: %w", err)
	}

	// Update tracking
	if err := p.store.UpdateSessionID(ctx, issueID, sessResp.Session.ID()); err != nil {
		p.logger.Warn("failed to update session ID in tracker", "error", err)
	}

	// Notify Slack about starting (if configured)
	if p.slackClient != nil {
		issue, err := p.sentryClient.GetIssue(ctx, issueID)
		if err == nil {
			threadTS, slackErr := p.slackClient.PostNewIssue(ctx, issue.Title, issue.PermalinkURL, projectSlug, issue.Level)
			if slackErr != nil {
				p.logger.Warn("failed to post to slack", "error", slackErr)
			} else {
				p.store.UpdateSlackThread(ctx, issueID, threadTS)
			}
		}
	}

	// Run the pipeline with retry on rate-limit errors.
	msg := genai.NewContentFromText(
		fmt.Sprintf("Fix Sentry issue %s in repository %s. The project slug is %s.", issueID, repo, projectSlug),
		genai.RoleUser,
	)

	userID := sessResp.Session.UserID()
	sessionID := sessResp.Session.ID()

	var lastErr error
	for attempt := range maxPipelineRetries {
		lastErr = p.runPipeline(ctx, r, userID, sessionID, issueID, msg)
		if lastErr == nil {
			break
		}
		if !isRetriableError(lastErr) {
			break
		}
		delay := time.Duration(30*(attempt+1)) * time.Second
		p.logger.Warn("retriable error, backing off", "attempt", attempt+1, "delay", delay, "error", lastErr)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if lastErr != nil {
		// Persist whatever outputs we have even on failure, so regressions
		// have partial context.
		p.persistPipelineOutputs(ctx, sessSvc, userID, sessionID, issueID)
		p.store.UpdateStatus(ctx, issueID, db.StatusFailed)
		return fmt.Errorf("pipeline failed: %w", lastErr)
	}

	// Persist agent outputs to the database for regression context.
	p.persistPipelineOutputs(ctx, sessSvc, userID, sessionID, issueID)

	p.logger.Info("pipeline completed successfully", "issue_id", issueID)
	return nil
}

// agentStageInfo maps internal agent names to user-friendly descriptions and emojis.
var agentStageInfo = map[string]struct {
	emoji string
	label string
}{
	"triage":      {emoji: ":mag:", label: "Analyzing error"},
	"code_search": {emoji: ":microscope:", label: "Searching codebase"},
	"planner":     {emoji: ":bulb:", label: "Planning fix"},
	"fixer":       {emoji: ":wrench:", label: "Implementing fix"},
	"pr_creator":  {emoji: ":rocket:", label: "Creating pull request"},
}

// runPipeline executes a single attempt of the pipeline and returns the
// last error encountered (or nil on success).
func (p *Pipeline) runPipeline(ctx context.Context, r *runner.Runner, userID, sessionID, issueID string, msg *genai.Content) error {
	var lastErr error
	var currentAgent string

	// Look up Slack thread for progress updates.
	var slackThread string
	if tracked, err := p.store.GetByIssueID(ctx, issueID); err == nil && tracked != nil {
		slackThread = tracked.SlackThreadTS
	}

	for event, err := range r.Run(ctx, userID, sessionID, msg, agent.RunConfig{}) {
		if err != nil {
			p.logger.Error("pipeline event error", "error", err)
			if p.progress != nil {
				p.progress.Error(err.Error())
			}
			lastErr = err
			continue
		}

		if p.eventHandler != nil {
			p.eventHandler(event)
		}

		// Detect agent transitions.
		if event.Author != "" && event.Author != currentAgent {
			currentAgent = event.Author
			info, known := agentStageInfo[currentAgent]
			if known {
				p.logger.Info("agent stage started",
					"agent", currentAgent,
					"stage", info.label,
					"issue_id", issueID,
				)
				if p.progress != nil {
					p.progress.StageStarted(currentAgent, info)
				}
				if p.slackClient != nil && slackThread != "" {
					p.slackClient.PostStatus(ctx, slackThread,
						fmt.Sprintf("%s *%s* — stage started", info.emoji, info.label))
				}
			} else {
				p.logger.Info("agent stage started", "agent", currentAgent, "issue_id", issueID)
			}
		}

		// Log tool calls.
		if event.Content != nil {
			for _, part := range event.Content.Parts {
				if part.FunctionCall != nil {
					p.logger.Info("tool call",
						"agent", event.Author,
						"tool", part.FunctionCall.Name,
						"issue_id", issueID,
					)
					if p.progress != nil {
						p.progress.ToolCall(part.FunctionCall.Name, part.FunctionCall.Args)
					}
				}
			}
		}

		// Log agent thoughts (text output that isn't a final response).
		if event.Content != nil && !event.IsFinalResponse() {
			for _, part := range event.Content.Parts {
				if part.Text != "" && part.FunctionCall == nil && part.FunctionResponse == nil {
					thought := part.Text
					if len(thought) > 200 {
						thought = thought[:200] + "…"
					}
					p.logger.Debug("agent thinking", "agent", event.Author, "thought", thought)
					if p.progress != nil {
						p.progress.Thinking(event.Author, part.Text)
					}
				}
			}
		}

		if event.IsFinalResponse() {
			p.logger.Info("agent stage completed",
				"agent", event.Author,
				"issue_id", issueID,
			)
			if info, known := agentStageInfo[event.Author]; known {
				if p.progress != nil {
					p.progress.StageCompleted(event.Author, info)
				}
				if p.slackClient != nil && slackThread != "" {
					p.slackClient.PostStatus(ctx, slackThread,
						fmt.Sprintf(":white_check_mark: *%s* — complete", info.label))
				}
			}
		}

		// Track state changes for PR creation.
		if event.Actions.StateDelta != nil {
			if prURL, ok := event.Actions.StateDelta["pr_url"]; ok {
				p.logger.Info("PR created", "url", prURL, "issue_id", issueID)
			}
		}
	}
	return lastErr
}

// persistPipelineOutputs reads the agent output keys from the session and
// saves them to the database so they're available for future regression runs.
func (p *Pipeline) persistPipelineOutputs(ctx context.Context, sessSvc session.Service, userID, sessionID, issueID string) {
	resp, err := sessSvc.Get(ctx, &session.GetRequest{
		AppName:   appName,
		UserID:    userID,
		SessionID: sessionID,
	})
	if err != nil {
		p.logger.Warn("failed to get session for output persistence", "error", err)
		return
	}

	getStr := func(key string) string {
		v, err := resp.Session.State().Get(key)
		if err != nil {
			return ""
		}
		s, _ := v.(string)
		return s
	}

	triage := getStr("triage")
	fixPlan := getStr("fix_plan")
	fixResult := getStr("fix_result")

	if triage == "" && fixPlan == "" && fixResult == "" {
		return
	}

	if err := p.store.UpdatePipelineOutputs(ctx, issueID, triage, fixPlan, fixResult); err != nil {
		p.logger.Warn("failed to persist pipeline outputs", "error", err)
	}
}

// formatPriorContext builds a summary of previous attempts for agent injection.
func formatPriorContext(tracked *db.TrackedIssue) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Prior Attempt (attempt #%d, status: %s)\n\n", tracked.AttemptCount, tracked.Status)

	if tracked.PRURL != "" {
		fmt.Fprintf(&b, "Previous PR: %s\n\n", tracked.PRURL)
	}

	if tracked.TriageOutput != "" {
		fmt.Fprintf(&b, "### Previous Triage Analysis\n%s\n\n", tracked.TriageOutput)
	}

	if tracked.FixPlan != "" {
		fmt.Fprintf(&b, "### Previous Fix Plan\n%s\n\n", tracked.FixPlan)
	}

	if tracked.FixResult != "" {
		fmt.Fprintf(&b, "### Previous Fix Result\n%s\n\n", tracked.FixResult)
	}

	b.WriteString("The previous fix did not fully resolve the issue. Use this context to understand what was already tried and take a different or improved approach.\n")
	return b.String()
}

func isRetriableError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "RESOURCE_EXHAUSTED") || strings.Contains(msg, "429")
}
