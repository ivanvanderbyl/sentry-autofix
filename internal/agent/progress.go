package agent

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

// ProgressWriter provides coloured, human-readable pipeline feedback.
type ProgressWriter struct {
	w          io.Writer
	stageStart time.Time
}

// NewProgressWriter creates a writer that outputs to stderr.
func NewProgressWriter() *ProgressWriter {
	return &ProgressWriter{w: os.Stderr}
}

var (
	// Styles
	stageStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))  // blue
	toolStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("14"))             // cyan
	argsStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))            // grey
	doneStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("10"))             // green
	errorStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))              // red
	thinkStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("243")).Italic(true) // dim grey
	dimStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))            // very dim
)

// StageStarted prints a stage header.
func (pw *ProgressWriter) StageStarted(agent string, info struct{ emoji, label string }) {
	pw.stageStart = time.Now()
	header := fmt.Sprintf("\n%s %s", info.emoji, stageStyle.Render(info.label))
	rule := dimStyle.Render(strings.Repeat("─", max(40-lipgloss.Width(info.label), 4)))
	fmt.Fprintf(pw.w, "%s %s\n", header, rule)
}

// ToolCall prints a formatted tool invocation like: ↳ ReadFile("src/main.go")
func (pw *ProgressWriter) ToolCall(toolName string, args map[string]any) {
	formatted := formatToolCall(toolName, args)
	fmt.Fprintf(pw.w, "   ↳ %s\n", formatted)
}

// StageCompleted prints a completion line with elapsed time.
func (pw *ProgressWriter) StageCompleted(agent string, info struct{ emoji, label string }) {
	elapsed := time.Since(pw.stageStart).Round(100 * time.Millisecond)
	fmt.Fprintf(pw.w, "   %s %s\n",
		doneStyle.Render("✓ "+info.label+" — done"),
		dimStyle.Render(fmt.Sprintf("(%s)", elapsed)),
	)
}

// Thinking prints a truncated agent thought.
func (pw *ProgressWriter) Thinking(agent, thought string) {
	if len(thought) > 120 {
		thought = thought[:120] + "…"
	}
	// Replace newlines for single-line display.
	thought = strings.ReplaceAll(thought, "\n", " ")
	fmt.Fprintf(pw.w, "   %s %s\n", dimStyle.Render("•"), thinkStyle.Render(thought))
}

// Error prints an error line.
func (pw *ProgressWriter) Error(msg string) {
	fmt.Fprintf(pw.w, "   %s\n", errorStyle.Render("✗ "+msg))
}

// toolKeyArg maps tool names to the argument key most useful for display.
var toolKeyArg = map[string]string{
	"get_sentry_event":    "issue_id",
	"search_code":         "pattern",
	"search_code_github":  "query",
	"read_file":           "path",
	"read_file_from_repo": "path",
	"write_file":          "path",
	"list_files":          "pattern",
	"commit_and_push":     "message",
	"get_diff":            "",
	"create_pull_request": "title",
	"slack_post":          "text",
	"update_issue_status": "status",
}

// formatToolCall formats a tool call as ToolName("key_value") with colours.
func formatToolCall(name string, args map[string]any) string {
	display := toolFriendlyName(name)

	keyArg, known := toolKeyArg[name]
	if !known || keyArg == "" || len(args) == 0 {
		return toolStyle.Render(display) + argsStyle.Render("()")
	}

	val, ok := args[keyArg]
	if !ok {
		// Fall back to first arg value.
		for _, v := range args {
			val = v
			break
		}
	}

	s := fmt.Sprintf("%v", val)
	if len(s) > 80 {
		s = s[:80] + "…"
	}

	return toolStyle.Render(display) + argsStyle.Render(fmt.Sprintf("(%q)", s))
}

// toolFriendlyName converts snake_case tool names to PascalCase display names.
func toolFriendlyName(name string) string {
	switch name {
	case "get_sentry_event":
		return "GetSentryEvent"
	case "search_code":
		return "SearchCode"
	case "search_code_github":
		return "SearchCodeGitHub"
	case "read_file":
		return "ReadFile"
	case "read_file_from_repo":
		return "ReadFileFromRepo"
	case "write_file":
		return "WriteFile"
	case "list_files":
		return "ListFiles"
	case "commit_and_push":
		return "CommitAndPush"
	case "get_diff":
		return "GetDiff"
	case "create_pull_request":
		return "CreatePullRequest"
	case "slack_post":
		return "SlackPost"
	case "update_issue_status":
		return "UpdateIssueStatus"
	default:
		return name
	}
}
