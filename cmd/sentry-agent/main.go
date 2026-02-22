package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/glamour"
	"github.com/urfave/cli/v3"
	"google.golang.org/genai"

	agentpkg "github.com/ivanvanderbyl/sentry-agent/internal/agent"
	"github.com/ivanvanderbyl/sentry-agent/internal/config"
	"github.com/ivanvanderbyl/sentry-agent/internal/db"
	gh "github.com/ivanvanderbyl/sentry-agent/internal/github"
	"github.com/ivanvanderbyl/sentry-agent/internal/sentry"
	"github.com/ivanvanderbyl/sentry-agent/internal/slack"
	"github.com/ivanvanderbyl/sentry-agent/internal/webhook"

	"google.golang.org/adk/model/gemini"
	adksession "google.golang.org/adk/session"
)

func main() {
	cmd := &cli.Command{
		Name:  "sentry-agent",
		Usage: "Autonomous Sentry issue remediation agent",
		Commands: []*cli.Command{
			serveCmd(),
			fixCmd(),
		},
	}

	if err := cmd.Run(context.Background(), os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func serveCmd() *cli.Command {
	return &cli.Command{
		Name:  "serve",
		Usage: "Start the webhook server",
		Action: func(ctx context.Context, cmd *cli.Command) error {
			logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
			return runServe(ctx, logger)
		},
	}
}

func fixCmd() *cli.Command {
	return &cli.Command{
		Name:      "fix",
		Usage:     "Process a Sentry issue from a URL",
		UsageText: "sentry-agent fix [--repo REPO] <sentry-issue-url>",
		Description: `Runs the full fix pipeline synchronously for a single Sentry issue.

Example:
  sentry-agent fix --repo my-backend https://myorg.sentry.io/issues/7264301066/`,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "repo",
				Aliases: []string{"r"},
				Usage:   "GitHub repository name (required unless REPO_MAPPING is set)",
				Sources: cli.EnvVars("FIX_REPO"),
			},
			&cli.BoolFlag{
				Name:  "skip-pr",
				Usage: "Skip creating a GitHub pull request",
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() < 1 {
				return fmt.Errorf("missing required argument: sentry issue URL")
			}
			sentryURL := cmd.Args().First()
			repo := cmd.String("repo")
			skipPR := cmd.Bool("skip-pr")

			logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
			return runFix(ctx, logger, sentryURL, repo, skipPR)
		},
	}
}

// --- Sentry URL parsing ---

// sentryIssueInfo holds parsed info from a Sentry issue URL.
type sentryIssueInfo struct {
	Org     string
	IssueID string
}

// issuePathRe matches /issues/{id}/ or /issues/{id}
var issuePathRe = regexp.MustCompile(`/issues/(\d+)`)

// parseSentryURL parses a Sentry issue URL like:
//
//	https://alcova.sentry.io/issues/7264301066/?project=4508049536057344&query=is:unresolved
//
// Returns the org slug and numeric issue ID.
func parseSentryURL(rawURL string) (*sentryIssueInfo, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}

	// Extract org from hostname: {org}.sentry.io
	host := u.Hostname()
	if !strings.HasSuffix(host, ".sentry.io") {
		return nil, fmt.Errorf("expected a *.sentry.io URL, got %q", host)
	}
	org := strings.TrimSuffix(host, ".sentry.io")
	if org == "" {
		return nil, fmt.Errorf("could not extract org from URL %q", rawURL)
	}

	// Extract issue ID from path: /issues/{id}
	matches := issuePathRe.FindStringSubmatch(u.Path)
	if len(matches) < 2 {
		return nil, fmt.Errorf("could not extract issue ID from URL path %q", u.Path)
	}

	return &sentryIssueInfo{
		Org:     org,
		IssueID: matches[1],
	}, nil
}

// --- fix command ---

func runFix(ctx context.Context, logger *slog.Logger, sentryURL, repo string, skipPR bool) error {
	// Parse the Sentry URL
	info, err := parseSentryURL(sentryURL)
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "🔍 Sentry issue %s (org: %s)\n", info.IssueID, info.Org)

	// Load config (CLI mode — Slack is optional)
	cfg, err := config.LoadForCLI()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	// Override org from the URL if it differs from env
	if info.Org != cfg.SentryOrg {
		fmt.Fprintf(os.Stderr, "⚠  URL org %q differs from SENTRY_ORG %q, using URL org\n", info.Org, cfg.SentryOrg)
		cfg.SentryOrg = info.Org
	}

	// Initialize database
	store, err := db.New(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("initializing database: %w", err)
	}
	defer store.Close()

	// Initialize LLM
	mdl, err := gemini.NewModel(ctx, cfg.GeminiModel, &genai.ClientConfig{
		APIKey: cfg.GeminiAPIKey,
	})
	if err != nil {
		return fmt.Errorf("initializing gemini model: %w", err)
	}

	// Initialize API clients
	sentryClient := sentry.NewClient(cfg.SentryAuthToken, cfg.SentryOrg)
	var ghClient *gh.Client
	if cfg.GitHubToken != "" {
		ghClient = gh.NewClient(cfg.GitHubToken, cfg.GitHubOwner, cfg.GitHubBaseURL)
	} else {
		fmt.Fprintf(os.Stderr, "⚠  No GITHUB_TOKEN set — changes will be staged locally for manual PR\n")
	}

	// Slack is optional in CLI mode
	var slackClient *slack.Client
	if cfg.SlackBotToken != "" && cfg.SlackChannel != "" {
		slackClient = slack.NewClient(cfg.SlackBotToken, cfg.SlackChannel)
	}

	// Fetch the issue to get the project slug
	fmt.Fprintf(os.Stderr, "📡 Fetching issue details from Sentry...\n")
	issue, err := sentryClient.GetIssue(ctx, info.IssueID)
	if err != nil {
		return fmt.Errorf("fetching sentry issue: %w", err)
	}

	projectSlug := issue.Project.Slug
	fmt.Fprintf(os.Stderr, "📋 Issue: %s\n", issue.Title)
	fmt.Fprintf(os.Stderr, "   Project: %s | Level: %s | Occurrences: %s\n", projectSlug, issue.Level, issue.Count)

	// Determine repo: flag > REPO_MAPPING > error
	if repo == "" {
		repoMapping, _ := loadRepoMapping()
		repo = repoMapping[projectSlug]
	}
	if repo == "" {
		return fmt.Errorf("--repo flag is required (no REPO_MAPPING entry for project %q)", projectSlug)
	}

	if cfg.GitHubOwner != "" {
		fmt.Fprintf(os.Stderr, "🏗  Repository: %s/%s\n", cfg.GitHubOwner, repo)
	} else {
		fmt.Fprintf(os.Stderr, "🏗  Repository: %s\n", repo)
	}

	// Create tracking entry
	tracked := &db.TrackedIssue{
		SentryIssueID:     info.IssueID,
		SentryProjectSlug: projectSlug,
		Title:             issue.Title,
		Status:            db.StatusNew,
		ErrorMessage:      issue.Metadata.Value,
	}
	if err := store.CreateIssue(ctx, tracked); err != nil {
		logger.Warn("failed to create tracked issue (may already exist)", "error", err)
	}

	// Create pipeline
	cfg.SkipPR = skipPR
	pipeline, err := agentpkg.NewPipeline(cfg, mdl, sentryClient, ghClient, slackClient, store, logger)
	if err != nil {
		return fmt.Errorf("creating pipeline: %w", err)
	}

	// Set up coloured progress writer for terminal feedback.
	pipeline.SetProgressWriter(agentpkg.NewProgressWriter())

	// Set up CLI event handler for live output with glamour markdown rendering.
	renderer, _ := glamour.NewTermRenderer(
		glamour.WithAutoStyle(),
		glamour.WithWordWrap(100),
	)
	pipeline.SetEventHandler(func(event *adksession.Event) {
		if event.IsFinalResponse() && event.Content != nil {
			fmt.Fprintf(os.Stderr, "\n━━━ %s ━━━\n", event.Author)
			for _, part := range event.Content.Parts {
				if part.Text != "" {
					if rendered, err := renderer.Render(part.Text); err == nil {
						fmt.Print(rendered)
					} else {
						fmt.Println(part.Text)
					}
				}
			}
		}
	})

	// Run the pipeline synchronously
	fmt.Fprintf(os.Stderr, "\n🚀 Starting fix pipeline...\n")
	if err := pipeline.ProcessIssue(ctx, info.IssueID, projectSlug, repo); err != nil {
		fmt.Fprintf(os.Stderr, "\n❌ Pipeline failed: %v\n", err)
		return err
	}

	fmt.Fprintf(os.Stderr, "\n✅ Pipeline completed successfully\n")
	if cfg.GitHubToken == "" {
		sandboxDir := fmt.Sprintf("%s/%s/sentry-fix/%s", cfg.SandboxDir, repo, info.IssueID)
		fmt.Fprintf(os.Stderr, "\n📂 Changes staged locally at: %s\n", sandboxDir)
		fmt.Fprintf(os.Stderr, "   To open a PR manually:\n")
		fmt.Fprintf(os.Stderr, "     cd %s\n", sandboxDir)
		fmt.Fprintf(os.Stderr, "     git remote set-url origin <your-remote-url>\n")
		fmt.Fprintf(os.Stderr, "     git push -u origin sentry-fix/%s\n", info.IssueID)
	}
	return nil
}

// --- serve command ---

func runServe(ctx context.Context, logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	store, err := db.New(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("initializing database: %w", err)
	}
	defer store.Close()

	mdl, err := gemini.NewModel(ctx, cfg.GeminiModel, &genai.ClientConfig{
		APIKey: cfg.GeminiAPIKey,
	})
	if err != nil {
		return fmt.Errorf("initializing gemini model: %w", err)
	}

	sentryClient := sentry.NewClient(cfg.SentryAuthToken, cfg.SentryOrg)
	ghClient := gh.NewClient(cfg.GitHubToken, cfg.GitHubOwner, cfg.GitHubBaseURL)
	slackClient := slack.NewClient(cfg.SlackBotToken, cfg.SlackChannel)

	repoMapping, err := loadRepoMapping()
	if err != nil {
		return fmt.Errorf("loading repo mapping: %w", err)
	}

	pipeline, err := agentpkg.NewPipeline(cfg, mdl, sentryClient, ghClient, slackClient, store, logger)
	if err != nil {
		return fmt.Errorf("creating pipeline: %w", err)
	}

	mux := http.NewServeMux()

	wh := webhook.NewHandler(webhook.HandlerConfig{
		Pipeline:     pipeline,
		Store:        store,
		SentrySecret: cfg.SentryWebhookSecret,
		GHClient:     ghClient,
		SlackClient:  slackClient,
		SentryClient: sentryClient,
		Logger:       logger,
		RepoMapping:  repoMapping,
	})
	wh.RegisterRoutes(mux)

	server := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      mux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 120 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("starting server", "port", cfg.Port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		logger.Info("received signal, shutting down", "signal", sig)
	case err := <-errCh:
		return err
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(ctx, 30*time.Second)
	defer shutdownCancel()

	return server.Shutdown(shutdownCtx)
}

func loadRepoMapping() (map[string]string, error) {
	mappingJSON := os.Getenv("REPO_MAPPING")
	if mappingJSON == "" {
		return map[string]string{}, nil
	}

	var mapping map[string]string
	if err := json.Unmarshal([]byte(mappingJSON), &mapping); err != nil {
		return nil, fmt.Errorf("parsing REPO_MAPPING: %w", err)
	}
	return mapping, nil
}
