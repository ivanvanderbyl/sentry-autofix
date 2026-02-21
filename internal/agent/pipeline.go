package agent

import (
	"context"
	"fmt"
	"log/slog"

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

const appName = "sentry-agent"

// EventHandler is called for each event emitted by the pipeline.
type EventHandler func(event *session.Event)

// Pipeline is the main agent pipeline that processes Sentry issues.
type Pipeline struct {
	runner       *runner.Runner
	sessSvc      session.Service
	deps         *tools.Dependencies
	cfg          *config.Config
	logger       *slog.Logger
	sandboxCfg   sandbox.Config
	eventHandler EventHandler
}

// SetEventHandler sets a callback that receives each pipeline event.
func (p *Pipeline) SetEventHandler(h EventHandler) {
	p.eventHandler = h
}

// NewPipeline creates the full agent pipeline.
func NewPipeline(
	cfg *config.Config,
	mdl model.LLM,
	sentryClient *sentry.Client,
	ghClient *gh.Client,
	slackClient *slack.Client,
	store *db.Store,
	logger *slog.Logger,
) (*Pipeline, error) {
	deps := &tools.Dependencies{
		Sentry: sentryClient,
		GitHub: ghClient,
		Slack:  slackClient,
		Store:  store,
	}

	sandboxCfg := sandbox.Config{
		BaseDir: cfg.SandboxDir,
		Token:   cfg.GitHubToken,
		Owner:   cfg.GitHubOwner,
	}

	// --- Build tools ---

	getSentryEventTool, err := functiontool.New(functiontool.Config{
		Name:        "get_sentry_event",
		Description: "Fetch detailed information about a Sentry issue including the latest event, stacktrace, breadcrumbs, and tags.",
	}, tools.GetSentryEvent(deps))
	if err != nil {
		return nil, fmt.Errorf("creating get_sentry_event tool: %w", err)
	}

	searchCodeTool, err := functiontool.New(functiontool.Config{
		Name:        "search_code",
		Description: "Search the codebase for a pattern using ripgrep. Returns matching lines with file paths and line numbers.",
	}, tools.SearchCode(deps))
	if err != nil {
		return nil, fmt.Errorf("creating search_code tool: %w", err)
	}

	searchCodeGitHubTool, err := functiontool.New(functiontool.Config{
		Name:        "search_code_github",
		Description: "Search a GitHub repository for code matching a query. Use this for initial discovery before the sandbox is set up.",
	}, tools.SearchCodeGitHub(deps))
	if err != nil {
		return nil, fmt.Errorf("creating search_code_github tool: %w", err)
	}

	readFileTool, err := functiontool.New(functiontool.Config{
		Name:        "read_file",
		Description: "Read the contents of a file from the sandbox working copy.",
	}, tools.ReadFile(deps))
	if err != nil {
		return nil, fmt.Errorf("creating read_file tool: %w", err)
	}

	readFileFromRepoTool, err := functiontool.New(functiontool.Config{
		Name:        "read_file_from_repo",
		Description: "Read a file's content from a GitHub repository at a specific ref.",
	}, tools.ReadFileFromRepo(deps))
	if err != nil {
		return nil, fmt.Errorf("creating read_file_from_repo tool: %w", err)
	}

	writeFileTool, err := functiontool.New(functiontool.Config{
		Name:        "write_file",
		Description: "Write content to a file in the sandbox working copy. Provide the complete file content.",
	}, tools.WriteFile(deps))
	if err != nil {
		return nil, fmt.Errorf("creating write_file tool: %w", err)
	}

	listFilesTool, err := functiontool.New(functiontool.Config{
		Name:        "list_files",
		Description: "List files in the sandbox matching a glob pattern (e.g., '*.go', '*.py').",
	}, tools.ListFiles(deps))
	if err != nil {
		return nil, fmt.Errorf("creating list_files tool: %w", err)
	}

	commitAndPushTool, err := functiontool.New(functiontool.Config{
		Name:        "commit_and_push",
		Description: "Stage all changes, commit with a message, and push to the remote branch.",
	}, tools.CommitAndPush(deps))
	if err != nil {
		return nil, fmt.Errorf("creating commit_and_push tool: %w", err)
	}

	getDiffTool, err := functiontool.New(functiontool.Config{
		Name:        "get_diff",
		Description: "Get the git diff of all current changes in the sandbox.",
	}, tools.GetDiff(deps))
	if err != nil {
		return nil, fmt.Errorf("creating get_diff tool: %w", err)
	}

	createPRTool, err := functiontool.New(functiontool.Config{
		Name:        "create_pull_request",
		Description: "Create a GitHub pull request from the fix branch to the base branch.",
	}, tools.CreatePR(deps))
	if err != nil {
		return nil, fmt.Errorf("creating create_pull_request tool: %w", err)
	}

	slackPostTool, err := functiontool.New(functiontool.Config{
		Name:        "slack_post",
		Description: "Post a message to the Slack channel. Optionally reply in a thread.",
	}, tools.SlackPost(deps))
	if err != nil {
		return nil, fmt.Errorf("creating slack_post tool: %w", err)
	}

	updateStatusTool, err := functiontool.New(functiontool.Config{
		Name:        "update_issue_status",
		Description: "Update the tracking status of a Sentry issue in our database.",
	}, tools.UpdateIssueStatus(deps))
	if err != nil {
		return nil, fmt.Errorf("creating update_issue_status tool: %w", err)
	}

	// --- Build agents ---

	globalInstruction := `You are an autonomous Sentry issue remediation agent. You work methodically:
1. Analyze errors thoroughly before acting
2. Search for context across the codebase
3. Make minimal, targeted fixes
4. Write clear PR descriptions
5. Always update tracking status

The current issue data is available in session state. Use tools to gather more context as needed.`

	triageAgent, err := llmagent.New(llmagent.Config{
		Name:  "triage",
		Model: mdl,
		Instruction: `You are the triage agent. Your job is to analyze a Sentry error event and produce a clear summary.

The Sentry issue ID is: {sentry_issue_id}
The repository is: {repo}
The project slug is: {project_slug}

Steps:
1. Use get_sentry_event to fetch the full issue details
2. Analyze the stacktrace to identify the root cause
3. Identify the specific files and functions involved
4. Determine if this is a bug that can be fixed programmatically
5. Update the issue status to "triaging"

Produce a structured analysis including:
- Error type and message
- Root cause hypothesis
- Affected files and line numbers
- Severity assessment
- Whether an automated fix is feasible`,
		Description:       "Analyzes incoming Sentry events and produces triage summaries.",
		GlobalInstruction: globalInstruction,
		Tools:             []tool.Tool{getSentryEventTool, updateStatusTool},
		OutputKey:         "triage",
	})
	if err != nil {
		return nil, fmt.Errorf("creating triage agent: %w", err)
	}

	searchAgent, err := llmagent.New(llmagent.Config{
		Name:  "code_search",
		Model: mdl,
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
		Description: "Searches the codebase for context around the error.",
		Tools:       []tool.Tool{searchCodeTool, searchCodeGitHubTool, readFileTool, readFileFromRepoTool, listFilesTool},
		OutputKey:   "code_context",
	})
	if err != nil {
		return nil, fmt.Errorf("creating code search agent: %w", err)
	}

	planAgent, err := llmagent.New(llmagent.Config{
		Name:  "planner",
		Model: mdl,
		Instruction: `You are the fix planner. Based on the triage and code context, create a detailed fix plan.

Triage: {triage}
Code Context: {code_context}

Create a plan that includes:
1. Root cause explanation
2. Proposed fix with specific file changes
3. What tests should be added or modified
4. Risk assessment of the change
5. Any edge cases to consider

Be specific about exactly which lines to change and what the new code should look like.
Keep the fix minimal — only change what's necessary to resolve the error.`,
		Description: "Plans the code fix based on triage and context.",
		OutputKey:   "fix_plan",
	})
	if err != nil {
		return nil, fmt.Errorf("creating planner agent: %w", err)
	}

	fixAgent, err := llmagent.New(llmagent.Config{
		Name:  "fixer",
		Model: mdl,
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
		Description: "Implements the code fix in the sandbox and pushes changes.",
		Tools:       []tool.Tool{readFileTool, writeFileTool, searchCodeTool, listFilesTool, getDiffTool, commitAndPushTool, updateStatusTool},
		OutputKey:   "fix_result",
	})
	if err != nil {
		return nil, fmt.Errorf("creating fixer agent: %w", err)
	}

	prAgent, err := llmagent.New(llmagent.Config{
		Name:  "pr_creator",
		Model: mdl,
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
		Description: "Creates a GitHub PR with the fix and notifies via Slack.",
		Tools:       []tool.Tool{createPRTool, slackPostTool, updateStatusTool},
		OutputKey:   "pr_result",
	})
	if err != nil {
		return nil, fmt.Errorf("creating PR creator agent: %w", err)
	}

	// --- Assemble the sequential pipeline ---

	pipeline, err := sequentialagent.New(sequentialagent.Config{
		AgentConfig: agent.Config{
			Name:        "sentry_fix_pipeline",
			Description: "End-to-end pipeline: triage → search → plan → fix → PR",
			SubAgents:   []agent.Agent{triageAgent, searchAgent, planAgent, fixAgent, prAgent},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("creating pipeline: %w", err)
	}

	// --- Create the runner ---

	sessSvc := session.InMemoryService()

	r, err := runner.New(runner.Config{
		AppName:        appName,
		Agent:          pipeline,
		SessionService: sessSvc,
	})
	if err != nil {
		return nil, fmt.Errorf("creating runner: %w", err)
	}

	return &Pipeline{
		runner:     r,
		sessSvc:    sessSvc,
		deps:       deps,
		cfg:        cfg,
		logger:     logger,
		sandboxCfg: sandboxCfg,
	}, nil
}

// ProcessIssue runs the full pipeline for a Sentry issue.
func (p *Pipeline) ProcessIssue(ctx context.Context, issueID, projectSlug, repo string) error {
	p.logger.Info("processing sentry issue", "issue_id", issueID, "project", projectSlug, "repo", repo)

	// Determine branch name
	branchName := fmt.Sprintf("sentry-fix/%s", issueID)

	// Set up sandbox
	sb := sandbox.New(p.sandboxCfg, repo, branchName)
	p.deps.Sandbox = sb

	// Get the default branch info
	var baseBranch string
	if p.deps.GitHub != nil {
		var err error
		baseBranch, _, err = p.deps.GitHub.GetDefaultBranch(ctx, repo)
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

	// Create a session with initial state
	sessResp, err := p.sessSvc.Create(ctx, &session.CreateRequest{
		AppName: appName,
		UserID:  "sentry-webhook",
		State: map[string]any{
			"sentry_issue_id": issueID,
			"project_slug":    projectSlug,
			"repo":            repo,
			"branch":          branchName,
			"base_branch":     baseBranch,
		},
	})
	if err != nil {
		return fmt.Errorf("creating session: %w", err)
	}

	// Update tracking
	if err := p.deps.Store.UpdateSessionID(ctx, issueID, sessResp.Session.ID()); err != nil {
		p.logger.Warn("failed to update session ID in tracker", "error", err)
	}

	// Notify Slack about starting (if configured)
	if p.deps.Slack != nil {
		issue, err := p.deps.Sentry.GetIssue(ctx, issueID)
		if err == nil {
			threadTS, slackErr := p.deps.Slack.PostNewIssue(ctx, issue.Title, issue.PermalinkURL, projectSlug, issue.Level)
			if slackErr != nil {
				p.logger.Warn("failed to post to slack", "error", slackErr)
			} else {
				p.deps.Store.UpdateSlackThread(ctx, issueID, threadTS)
			}
		}
	}

	// Run the pipeline
	msg := genai.NewContentFromText(
		fmt.Sprintf("Fix Sentry issue %s in repository %s. The project slug is %s.", issueID, repo, projectSlug),
		genai.RoleUser,
	)

	var lastErr error
	for event, err := range p.runner.Run(ctx, sessResp.Session.UserID(), sessResp.Session.ID(), msg, agent.RunConfig{}) {
		if err != nil {
			p.logger.Error("pipeline event error", "error", err)
			lastErr = err
			continue
		}

		if p.eventHandler != nil {
			p.eventHandler(event)
		}

		if event.IsFinalResponse() {
			p.logger.Info("pipeline step completed",
				"agent", event.Author,
				"has_content", event.Content != nil,
			)
		}

		// Track state changes for PR creation
		if prURL, ok := event.Actions.StateDelta["pr_url"]; ok {
			p.logger.Info("PR created", "url", prURL)
		}
	}

	if lastErr != nil {
		p.deps.Store.UpdateStatus(ctx, issueID, db.StatusFailed)
		return fmt.Errorf("pipeline failed: %w", lastErr)
	}

	p.logger.Info("pipeline completed successfully", "issue_id", issueID)
	return nil
}
