package tools

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"google.golang.org/adk/tool"

	"github.com/ivanvanderbyl/sentry-agent/internal/db"
	gh "github.com/ivanvanderbyl/sentry-agent/internal/github"
	"github.com/ivanvanderbyl/sentry-agent/internal/sandbox"
	"github.com/ivanvanderbyl/sentry-agent/internal/sentry"
	"github.com/ivanvanderbyl/sentry-agent/internal/slack"
)

const maxToolOutputLen = 12000

func truncateOutput(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n\n... (output truncated to save context)"
}

// Dependencies holds all external service clients needed by tools.
type Dependencies struct {
	Sentry  *sentry.Client
	GitHub  *gh.Client
	Slack   *slack.Client
	Store   *db.Store
	Sandbox *sandbox.Sandbox // set per-pipeline run
}

// --- Sentry Tools ---

type GetSentryEventInput struct {
	IssueID string `json:"issue_id" description:"The Sentry issue ID to fetch the latest event for"`
}

type SentryEventOutput struct {
	Summary    string `json:"summary"`
	IssueID    string `json:"issue_id"`
	Project    string `json:"project"`
	Title      string `json:"title"`
	StackTrace string `json:"stack_trace"`
}

func GetSentryEvent(deps *Dependencies) func(tool.Context, GetSentryEventInput) (SentryEventOutput, error) {
	return func(ctx tool.Context, in GetSentryEventInput) (SentryEventOutput, error) {
		issue, err := deps.Sentry.GetIssue(ctx, in.IssueID)
		if err != nil {
			return SentryEventOutput{}, fmt.Errorf("fetching issue: %w", err)
		}

		event, err := deps.Sentry.GetLatestEvent(ctx, in.IssueID)
		if err != nil {
			return SentryEventOutput{}, fmt.Errorf("fetching latest event: %w", err)
		}

		summary := sentry.FormatEventForLLM(issue, event)

		var stackTrace string
		exc, _ := sentry.ParseExceptions(event)
		if exc != nil {
			var b strings.Builder
			for _, v := range exc.Values {
				if v.Stacktrace != nil {
					for i := len(v.Stacktrace.Frames) - 1; i >= 0; i-- {
						f := v.Stacktrace.Frames[i]
						fmt.Fprintf(&b, "%s:%d in %s\n", f.Filename, f.LineNo, f.Function)
					}
				}
			}
			stackTrace = b.String()
		}

		return SentryEventOutput{
			Summary:    summary,
			IssueID:    issue.ID,
			Project:    issue.Project.Slug,
			Title:      issue.Title,
			StackTrace: stackTrace,
		}, nil
	}
}

// --- Code Search Tools ---

type SearchCodeInput struct {
	Query      string `json:"query" description:"Search pattern (regex supported)"`
	MaxResults int    `json:"max_results,omitempty" description:"Maximum number of results (default 20)"`
}

type SearchCodeOutput struct {
	Results string `json:"results"`
}

func SearchCode(deps *Dependencies) func(tool.Context, SearchCodeInput) (SearchCodeOutput, error) {
	return func(ctx tool.Context, in SearchCodeInput) (SearchCodeOutput, error) {
		if deps.Sandbox == nil {
			return SearchCodeOutput{}, fmt.Errorf("sandbox not initialized")
		}
		maxResults := in.MaxResults
		if maxResults == 0 {
			maxResults = 10
		}
		results, err := deps.Sandbox.SearchCode(ctx, in.Query, maxResults)
		if err != nil {
			return SearchCodeOutput{}, err
		}
		return SearchCodeOutput{Results: truncateOutput(results, maxToolOutputLen)}, nil
	}
}

type SearchCodeGitHubInput struct {
	Repo  string `json:"repo" description:"Repository name (without owner)"`
	Query string `json:"query" description:"Search query"`
}

type SearchCodeGitHubOutput struct {
	Results string `json:"results"`
}

func SearchCodeGitHub(deps *Dependencies) func(tool.Context, SearchCodeGitHubInput) (SearchCodeGitHubOutput, error) {
	return func(ctx tool.Context, in SearchCodeGitHubInput) (SearchCodeGitHubOutput, error) {
		if deps.GitHub == nil {
			return SearchCodeGitHubOutput{}, fmt.Errorf("GitHub token not configured — use search_code on the local sandbox instead")
		}
		result, err := deps.GitHub.SearchCode(ctx, in.Repo, in.Query)
		if err != nil {
			return SearchCodeGitHubOutput{}, err
		}

		var b strings.Builder
		fmt.Fprintf(&b, "Found %d results:\n\n", result.TotalCount)
		for _, item := range result.Items {
			fmt.Fprintf(&b, "### %s\n", item.Path)
			for _, tm := range item.TextMatches {
				fmt.Fprintf(&b, "```\n%s\n```\n", tm.Fragment)
			}
			fmt.Fprintf(&b, "\n")
		}
		return SearchCodeGitHubOutput{Results: truncateOutput(b.String(), maxToolOutputLen)}, nil
	}
}

// --- File Tools ---

type ReadFileInput struct {
	Path string `json:"path" description:"Path to the file relative to repo root"`
}

type ReadFileOutput struct {
	Content string `json:"content"`
	Path    string `json:"path"`
}

func ReadFile(deps *Dependencies) func(tool.Context, ReadFileInput) (ReadFileOutput, error) {
	return func(ctx tool.Context, in ReadFileInput) (ReadFileOutput, error) {
		if deps.Sandbox == nil {
			// Fall back to GitHub API
			return readFileFromGitHub(ctx, deps, in.Path)
		}
		content, err := deps.Sandbox.ReadFile(ctx, in.Path)
		if err != nil {
			return ReadFileOutput{}, err
		}
		return ReadFileOutput{Content: truncateOutput(content, maxToolOutputLen), Path: in.Path}, nil
	}
}

func readFileFromGitHub(_ tool.Context, _ *Dependencies, _ string) (ReadFileOutput, error) {
	// This would need repo context — for now, return an error
	return ReadFileOutput{}, fmt.Errorf("sandbox not initialized and no repo context for GitHub fallback")
}

type WriteFileInput struct {
	Path    string `json:"path" description:"Path to the file relative to repo root"`
	Content string `json:"content" description:"Full file content to write"`
}

type WriteFileOutput struct {
	Path    string `json:"path"`
	Success bool   `json:"success"`
}

func WriteFile(deps *Dependencies) func(tool.Context, WriteFileInput) (WriteFileOutput, error) {
	return func(ctx tool.Context, in WriteFileInput) (WriteFileOutput, error) {
		if deps.Sandbox == nil {
			return WriteFileOutput{}, fmt.Errorf("sandbox not initialized")
		}
		if err := deps.Sandbox.WriteFile(ctx, in.Path, in.Content); err != nil {
			return WriteFileOutput{}, err
		}
		return WriteFileOutput{Path: in.Path, Success: true}, nil
	}
}

type ListFilesInput struct {
	Pattern string `json:"pattern" description:"Glob pattern for file names (e.g. '*.go')"`
}

type ListFilesOutput struct {
	Files []string `json:"files"`
}

func ListFiles(deps *Dependencies) func(tool.Context, ListFilesInput) (ListFilesOutput, error) {
	return func(ctx tool.Context, in ListFilesInput) (ListFilesOutput, error) {
		if deps.Sandbox == nil {
			return ListFilesOutput{}, fmt.Errorf("sandbox not initialized")
		}
		files, err := deps.Sandbox.ListFiles(ctx, in.Pattern)
		if err != nil {
			return ListFilesOutput{}, err
		}
		return ListFilesOutput{Files: files}, nil
	}
}

// --- Git/PR Tools ---

type ReadFileFromRepoInput struct {
	Repo string `json:"repo" description:"Repository name"`
	Path string `json:"path" description:"File path"`
	Ref  string `json:"ref,omitempty" description:"Git ref (branch/tag/sha)"`
}

func ReadFileFromRepo(deps *Dependencies) func(tool.Context, ReadFileFromRepoInput) (ReadFileOutput, error) {
	return func(ctx tool.Context, in ReadFileFromRepoInput) (ReadFileOutput, error) {
		if deps.GitHub == nil {
			return ReadFileOutput{}, fmt.Errorf("GitHub token not configured — use read_file on the local sandbox instead")
		}
		fc, err := deps.GitHub.GetFileContent(ctx, in.Repo, in.Path, in.Ref)
		if err != nil {
			return ReadFileOutput{}, err
		}
		content, err := base64.StdEncoding.DecodeString(fc.Content)
		if err != nil {
			return ReadFileOutput{}, fmt.Errorf("decoding file content: %w", err)
		}
		return ReadFileOutput{Content: truncateOutput(string(content), maxToolOutputLen), Path: in.Path}, nil
	}
}

type CommitAndPushInput struct {
	Message string `json:"message" description:"Commit message"`
}

type CommitAndPushOutput struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

func CommitAndPush(deps *Dependencies) func(tool.Context, CommitAndPushInput) (CommitAndPushOutput, error) {
	return func(ctx tool.Context, in CommitAndPushInput) (CommitAndPushOutput, error) {
		if deps.Sandbox == nil {
			return CommitAndPushOutput{}, fmt.Errorf("sandbox not initialized")
		}
		if err := deps.Sandbox.Commit(ctx, in.Message); err != nil {
			return CommitAndPushOutput{}, err
		}
		if !deps.Sandbox.HasToken() {
			return CommitAndPushOutput{
				Success: true,
				Message: fmt.Sprintf("Changes committed locally at %s (no GitHub token — push skipped)", deps.Sandbox.Dir()),
			}, nil
		}
		if err := deps.Sandbox.Push(ctx); err != nil {
			return CommitAndPushOutput{}, err
		}
		return CommitAndPushOutput{Success: true, Message: "Changes committed and pushed"}, nil
	}
}

type GetDiffInput struct{}

type GetDiffOutput struct {
	Diff string `json:"diff"`
}

func GetDiff(deps *Dependencies) func(tool.Context, GetDiffInput) (GetDiffOutput, error) {
	return func(ctx tool.Context, _ GetDiffInput) (GetDiffOutput, error) {
		if deps.Sandbox == nil {
			return GetDiffOutput{}, fmt.Errorf("sandbox not initialized")
		}
		diff, err := deps.Sandbox.Diff(ctx)
		if err != nil {
			return GetDiffOutput{}, err
		}
		return GetDiffOutput{Diff: truncateOutput(diff, maxToolOutputLen)}, nil
	}
}

type CreatePRInput struct {
	Repo   string `json:"repo" description:"Repository name"`
	Title  string `json:"title" description:"PR title"`
	Body   string `json:"body" description:"PR body/description in markdown"`
	Branch string `json:"branch" description:"The branch name with the fix"`
	Base   string `json:"base" description:"The base branch to merge into"`
}

type CreatePROutput struct {
	PRURL    string `json:"pr_url"`
	PRNumber int    `json:"pr_number"`
}

func CreatePR(deps *Dependencies) func(tool.Context, CreatePRInput) (CreatePROutput, error) {
	return func(ctx tool.Context, in CreatePRInput) (CreatePROutput, error) {
		if deps.GitHub == nil {
			return CreatePROutput{}, fmt.Errorf("GitHub token not configured — push the branch and open a PR manually")
		}
		pr, err := deps.GitHub.CreatePR(ctx, in.Repo, &gh.CreatePRRequest{
			Title: in.Title,
			Head:  in.Branch,
			Base:  in.Base,
			Body:  in.Body,
		})
		if err != nil {
			return CreatePROutput{}, err
		}

		// Persist PR URL in session state for pipeline tracking.
		_ = ctx.State().Set("pr_url", pr.HTMLURL)

		// Update the database with PR details.
		if sentryID, err := ctx.State().Get("sentry_issue_id"); err == nil {
			if id, ok := sentryID.(string); ok && id != "" {
				_ = deps.Store.UpdatePR(ctx, id, pr.Number, in.Repo, pr.HTMLURL)
			}
		}

		return CreatePROutput{PRURL: pr.HTMLURL, PRNumber: pr.Number}, nil
	}
}

// --- Slack Tools ---

type SlackPostInput struct {
	Message  string `json:"message" description:"Message text to post"`
	ThreadTS string `json:"thread_ts,omitempty" description:"Thread timestamp to reply in"`
}

type SlackPostOutput struct {
	ThreadTS string `json:"thread_ts"`
	Success  bool   `json:"success"`
}

func SlackPost(deps *Dependencies) func(tool.Context, SlackPostInput) (SlackPostOutput, error) {
	return func(ctx tool.Context, in SlackPostInput) (SlackPostOutput, error) {
		if deps.Slack == nil {
			return SlackPostOutput{Success: true, ThreadTS: "cli-mode"}, nil
		}
		var resp *slack.MessageResponse
		var err error
		if in.ThreadTS != "" {
			resp, err = deps.Slack.PostThreadMessage(ctx, in.ThreadTS, in.Message)
		} else {
			resp, err = deps.Slack.PostMessage(ctx, in.Message)
		}
		if err != nil {
			return SlackPostOutput{}, err
		}
		return SlackPostOutput{ThreadTS: resp.TS, Success: true}, nil
	}
}

// --- DB Tools ---

type UpdateIssueStatusInput struct {
	SentryIssueID string `json:"sentry_issue_id" description:"The Sentry issue ID"`
	Status        string `json:"status" description:"New status (triaging, fixing, pr_open, pr_merged, resolved, regressed, failed)"`
}

type UpdateIssueStatusOutput struct {
	Success bool `json:"success"`
}

func UpdateIssueStatus(deps *Dependencies) func(tool.Context, UpdateIssueStatusInput) (UpdateIssueStatusOutput, error) {
	return func(ctx tool.Context, in UpdateIssueStatusInput) (UpdateIssueStatusOutput, error) {
		if err := deps.Store.UpdateStatus(ctx, in.SentryIssueID, db.IssueStatus(in.Status)); err != nil {
			return UpdateIssueStatusOutput{}, err
		}
		return UpdateIssueStatusOutput{Success: true}, nil
	}
}

// MarshalToolResult converts any tool output to a JSON string for logging.
func MarshalToolResult(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("error marshaling: %v", err)
	}
	return string(b)
}
