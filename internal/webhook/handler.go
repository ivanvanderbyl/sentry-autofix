package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	agentpkg "github.com/ivanvanderbyl/sentry-agent/internal/agent"
	"github.com/ivanvanderbyl/sentry-agent/internal/db"
	gh "github.com/ivanvanderbyl/sentry-agent/internal/github"
	"github.com/ivanvanderbyl/sentry-agent/internal/sentry"
	"github.com/ivanvanderbyl/sentry-agent/internal/slack"
)

// Handler handles incoming webhooks from Sentry and GitHub.
type Handler struct {
	pipeline       *agentpkg.Pipeline
	store          *db.Store
	sentrySecret   string
	ghClient       *gh.Client
	slackClient    *slack.Client
	sentryClient   *sentry.Client
	logger         *slog.Logger

	// repoMapping maps Sentry project slugs to GitHub repo names.
	// In production, this would come from a config file or database.
	repoMapping map[string]string
}

type HandlerConfig struct {
	Pipeline     *agentpkg.Pipeline
	Store        *db.Store
	SentrySecret string
	GHClient     *gh.Client
	SlackClient  *slack.Client
	SentryClient *sentry.Client
	Logger       *slog.Logger
	RepoMapping  map[string]string
}

func NewHandler(cfg HandlerConfig) *Handler {
	return &Handler{
		pipeline:     cfg.Pipeline,
		store:        cfg.Store,
		sentrySecret: cfg.SentrySecret,
		ghClient:     cfg.GHClient,
		slackClient:  cfg.SlackClient,
		sentryClient: cfg.SentryClient,
		logger:       cfg.Logger,
		repoMapping:  cfg.RepoMapping,
	}
}

// RegisterRoutes registers webhook routes on the given mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /webhooks/sentry", h.handleSentry)
	mux.HandleFunc("POST /webhooks/github", h.handleGitHub)
	mux.HandleFunc("GET /health", h.handleHealth)
	mux.HandleFunc("GET /issues", h.handleListIssues)
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (h *Handler) handleSentry(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}

	// Verify signature if secret is configured
	if h.sentrySecret != "" {
		sig := r.Header.Get("Sentry-Hook-Signature")
		if !verifySentrySignature(body, sig, h.sentrySecret) {
			h.logger.Warn("invalid sentry webhook signature")
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
	}

	var payload sentry.WebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		h.logger.Error("failed to parse sentry webhook", "error", err)
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}

	// Handle the Sentry installation verification
	resource := r.Header.Get("Sentry-Hook-Resource")
	if resource == "installation" {
		w.WriteHeader(http.StatusOK)
		return
	}

	if payload.Data.Issue == nil {
		h.logger.Debug("sentry webhook without issue data, skipping")
		w.WriteHeader(http.StatusOK)
		return
	}

	issue := payload.Data.Issue

	// Determine the repo from project slug
	repo, ok := h.repoMapping[issue.Project.Slug]
	if !ok {
		h.logger.Warn("no repo mapping for sentry project", "project", issue.Project.Slug)
		http.Error(w, "no repo mapping for project", http.StatusUnprocessableEntity)
		return
	}

	h.logger.Info("received sentry webhook",
		"action", payload.Action,
		"issue_id", issue.ID,
		"title", issue.Title,
		"project", issue.Project.Slug,
	)

	switch payload.Action {
	case "created", "triggered":
		h.handleNewIssue(r.Context(), issue, repo)
	case "resolved":
		// Issue was resolved externally, nothing to do
		h.logger.Info("issue resolved externally", "issue_id", issue.ID)
	case "regression":
		h.handleRegression(r.Context(), issue)
	}

	w.WriteHeader(http.StatusAccepted)
}

func (h *Handler) handleNewIssue(ctx context.Context, issue *sentry.WebhookIssue, repo string) {
	// Check if we're already tracking this issue
	existing, err := h.store.GetByIssueID(ctx, issue.ID)
	if err == nil && existing != nil {
		h.logger.Info("issue already tracked", "issue_id", issue.ID, "status", existing.Status)
		return
	}

	// Create tracking entry
	tracked := &db.TrackedIssue{
		SentryIssueID:     issue.ID,
		SentryProjectSlug: issue.Project.Slug,
		Title:             issue.Title,
		Status:            db.StatusNew,
		ErrorMessage:      issue.Metadata.Value,
	}
	if err := h.store.CreateIssue(ctx, tracked); err != nil {
		h.logger.Error("failed to create tracked issue", "error", err)
		return
	}

	// Process asynchronously with a timeout to prevent unbounded goroutines.
	go func() {
		processCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		if err := h.pipeline.ProcessIssue(processCtx, issue.ID, issue.Project.Slug, repo); err != nil {
			h.logger.Error("pipeline failed", "issue_id", issue.ID, "error", err)
			h.store.UpdateStatus(processCtx, issue.ID, db.StatusFailed)

			// Notify Slack of failure
			tracked, _ := h.store.GetByIssueID(processCtx, issue.ID)
			if tracked != nil && tracked.SlackThreadTS != "" {
				h.slackClient.PostStatus(processCtx, tracked.SlackThreadTS,
					fmt.Sprintf(":x: Failed to auto-fix: %v", err))
			}
		}
	}()
}

func (h *Handler) handleRegression(ctx context.Context, issue *sentry.WebhookIssue) {
	tracked, err := h.store.GetByIssueID(ctx, issue.ID)
	if err != nil {
		h.logger.Warn("regression for untracked issue", "issue_id", issue.ID)
		return
	}

	h.store.UpdateStatus(ctx, issue.ID, db.StatusRegressed)
	h.store.IncrementAttempt(ctx, issue.ID)

	if tracked.SlackThreadTS != "" {
		issueURL := fmt.Sprintf("https://sentry.io/organizations/default/issues/%s/", issue.ID)
		h.slackClient.PostRegression(ctx, tracked.SlackThreadTS, issueURL)
	}

	// Determine the repo and re-run the pipeline with prior context.
	repo, ok := h.repoMapping[tracked.SentryProjectSlug]
	if !ok {
		h.logger.Warn("no repo mapping for regressed issue", "project", tracked.SentryProjectSlug)
		return
	}

	h.logger.Info("re-processing regressed issue with prior context",
		"issue_id", issue.ID,
		"attempt", tracked.AttemptCount+1,
	)

	go func() {
		processCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		if err := h.pipeline.ProcessIssue(processCtx, issue.ID, tracked.SentryProjectSlug, repo); err != nil {
			h.logger.Error("regression pipeline failed", "issue_id", issue.ID, "error", err)
			if tracked.SlackThreadTS != "" {
				h.slackClient.PostStatus(processCtx, tracked.SlackThreadTS,
					fmt.Sprintf(":x: Regression fix attempt failed: %v", err))
			}
		}
	}()
}

func (h *Handler) handleGitHub(w http.ResponseWriter, r *http.Request) {
	eventType := r.Header.Get("X-GitHub-Event")

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}

	switch eventType {
	case "pull_request":
		h.handlePREvent(r.Context(), body)
	}

	w.WriteHeader(http.StatusOK)
}

type ghPREvent struct {
	Action      string `json:"action"`
	PullRequest struct {
		Number  int    `json:"number"`
		Merged  bool   `json:"merged"`
		HTMLURL string `json:"html_url"`
		Title   string `json:"title"`
		Head    struct {
			Ref string `json:"ref"`
		} `json:"head"`
	} `json:"pull_request"`
	Repository struct {
		Name     string `json:"name"`
		FullName string `json:"full_name"`
	} `json:"repository"`
}

func (h *Handler) handlePREvent(ctx context.Context, body []byte) {
	var event ghPREvent
	if err := json.Unmarshal(body, &event); err != nil {
		h.logger.Error("failed to parse github PR event", "error", err)
		return
	}

	// Only care about merged PRs from our fix branches
	if event.Action != "closed" || !event.PullRequest.Merged {
		return
	}

	if !strings.HasPrefix(event.PullRequest.Head.Ref, "sentry-fix/") {
		return
	}

	// Extract issue ID from branch name
	issueID := strings.TrimPrefix(event.PullRequest.Head.Ref, "sentry-fix/")

	tracked, err := h.store.GetByIssueID(ctx, issueID)
	if err != nil {
		h.logger.Warn("merged PR for untracked issue", "issue_id", issueID)
		return
	}

	h.logger.Info("fix PR merged", "issue_id", issueID, "pr", event.PullRequest.Number)

	// Update status
	h.store.UpdateStatus(ctx, issueID, db.StatusPRMerged)

	// Resolve the Sentry issue
	if err := h.sentryClient.ResolveIssue(ctx, issueID); err != nil {
		h.logger.Warn("failed to resolve sentry issue", "issue_id", issueID, "error", err)
	}

	// Notify Slack
	if tracked.SlackThreadTS != "" {
		h.slackClient.PostPRMerged(ctx, tracked.SlackThreadTS, event.PullRequest.HTMLURL)
	}

	// Mark as resolved after a monitoring period
	go func() {
		// The regression detection happens via Sentry webhook (action=regression)
		// so we just mark it resolved here
		h.store.UpdateStatus(context.Background(), issueID, db.StatusResolved)
	}()
}

func (h *Handler) handleListIssues(w http.ResponseWriter, r *http.Request) {
	limitStr := r.URL.Query().Get("limit")
	limit := 50
	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil {
			limit = l
		}
	}

	statusFilter := r.URL.Query().Get("status")

	var issues []*db.TrackedIssue
	var err error

	if statusFilter != "" {
		issues, err = h.store.ListByStatus(r.Context(), db.IssueStatus(statusFilter))
	} else {
		issues, err = h.store.ListAll(r.Context(), limit)
	}

	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(issues)
}

func verifySentrySignature(body []byte, signature, secret string) bool {
	if signature == "" || secret == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(signature))
}
