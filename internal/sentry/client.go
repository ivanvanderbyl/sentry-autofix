package sentry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type Client struct {
	authToken  string
	org        string
	httpClient *http.Client
	baseURL    string
}

func NewClient(authToken, org string) *Client {
	return &Client{
		authToken:  authToken,
		org:        org,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		baseURL:    "https://sentry.io/api/0",
	}
}

// Issue represents a Sentry issue (group of events).
type Issue struct {
	ID           string       `json:"id"`
	ShortID      string       `json:"shortId"`
	Title        string       `json:"title"`
	Culprit      string       `json:"culprit"`
	Level        string       `json:"level"`
	Status       string       `json:"status"`
	Platform     string       `json:"platform"`
	Project      ProjectRef   `json:"project"`
	Type         string       `json:"type"`
	Metadata     IssueMetadata `json:"metadata"`
	Count        string       `json:"count"`
	FirstSeen    time.Time    `json:"firstSeen"`
	LastSeen     time.Time    `json:"lastSeen"`
	PermalinkURL string       `json:"permalink"`
}

type ProjectRef struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

type IssueMetadata struct {
	Type     string `json:"type"`
	Value    string `json:"value"`
	Filename string `json:"filename"`
	Function string `json:"function"`
}

// Event represents a single Sentry event with full details.
type Event struct {
	ID        string     `json:"eventID"`
	Title     string     `json:"title"`
	Message   string     `json:"message"`
	Platform  string     `json:"platform"`
	Tags      []Tag      `json:"tags"`
	Entries   []Entry    `json:"entries"`
	Contexts  map[string]any `json:"contexts"`
	DateCreated time.Time `json:"dateCreated"`
}

type Tag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type Entry struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// Stacktrace extracted from an event entry.
type Stacktrace struct {
	Frames []Frame `json:"frames"`
}

type Frame struct {
	Filename    string   `json:"filename"`
	AbsPath     string   `json:"absPath"`
	Function    string   `json:"function"`
	Module      string   `json:"module"`
	LineNo      int      `json:"lineNo"`
	ColNo       int      `json:"colNo"`
	InApp       bool     `json:"inApp"`
	Context     []any    `json:"context"`
	PreContext  []string `json:"preContext"`
	PostContext []string `json:"postContext"`
}

// ExceptionEntry parsed from the "exception" entry type.
type ExceptionEntry struct {
	Values []ExceptionValue `json:"values"`
}

type ExceptionValue struct {
	Type       string      `json:"type"`
	Value      string      `json:"value"`
	Module     string      `json:"module"`
	Stacktrace *Stacktrace `json:"stacktrace"`
	Mechanism  *Mechanism  `json:"mechanism"`
}

type Mechanism struct {
	Type    string `json:"type"`
	Handled *bool  `json:"handled"`
}

// Breadcrumb from the "breadcrumbs" entry type.
type BreadcrumbEntry struct {
	Values []Breadcrumb `json:"values"`
}

type Breadcrumb struct {
	Type      string `json:"type"`
	Category  string `json:"category"`
	Message   string `json:"message"`
	Level     string `json:"level"`
	Timestamp string `json:"timestamp"`
	Data      map[string]any `json:"data"`
}

func (c *Client) GetIssue(ctx context.Context, issueID string) (*Issue, error) {
	var issue Issue
	err := c.get(ctx, fmt.Sprintf("/issues/%s/", issueID), &issue)
	return &issue, err
}

func (c *Client) GetLatestEvent(ctx context.Context, issueID string) (*Event, error) {
	var event Event
	err := c.get(ctx, fmt.Sprintf("/issues/%s/events/latest/", issueID), &event)
	return &event, err
}

func (c *Client) GetEvent(ctx context.Context, projectSlug, eventID string) (*Event, error) {
	var event Event
	err := c.get(ctx, fmt.Sprintf("/projects/%s/%s/events/%s/", c.org, projectSlug, eventID), &event)
	return &event, err
}

func (c *Client) ListEvents(ctx context.Context, issueID string, limit int) ([]*Event, error) {
	var events []*Event
	err := c.get(ctx, fmt.Sprintf("/issues/%s/events/?limit=%d", issueID, limit), &events)
	return events, err
}

func (c *Client) ResolveIssue(ctx context.Context, issueID string) error {
	return c.put(ctx, fmt.Sprintf("/issues/%s/", issueID), `{"status":"resolved"}`)
}

// ParseExceptions extracts exception values from an event's entries.
func ParseExceptions(event *Event) (*ExceptionEntry, error) {
	for _, entry := range event.Entries {
		if entry.Type == "exception" {
			var exc ExceptionEntry
			if err := json.Unmarshal(entry.Data, &exc); err != nil {
				return nil, fmt.Errorf("parsing exception entry: %w", err)
			}
			return &exc, nil
		}
	}
	return nil, nil
}

// ParseBreadcrumbs extracts breadcrumbs from an event's entries.
func ParseBreadcrumbs(event *Event) (*BreadcrumbEntry, error) {
	for _, entry := range event.Entries {
		if entry.Type == "breadcrumbs" {
			var bc BreadcrumbEntry
			if err := json.Unmarshal(entry.Data, &bc); err != nil {
				return nil, fmt.Errorf("parsing breadcrumbs entry: %w", err)
			}
			return &bc, nil
		}
	}
	return nil, nil
}

// FormatEventForLLM formats a Sentry event into a text summary suitable for LLM consumption.
func FormatEventForLLM(issue *Issue, event *Event) string {
	var b strings.Builder

	fmt.Fprintf(&b, "## Sentry Issue: %s\n", issue.Title)
	fmt.Fprintf(&b, "- Issue ID: %s\n", issue.ID)
	fmt.Fprintf(&b, "- Project: %s\n", issue.Project.Slug)
	fmt.Fprintf(&b, "- Level: %s\n", issue.Level)
	fmt.Fprintf(&b, "- Culprit: %s\n", issue.Culprit)
	fmt.Fprintf(&b, "- First Seen: %s\n", issue.FirstSeen.Format(time.RFC3339))
	fmt.Fprintf(&b, "- Last Seen: %s\n", issue.LastSeen.Format(time.RFC3339))
	fmt.Fprintf(&b, "- Occurrences: %s\n", issue.Count)
	fmt.Fprintf(&b, "- URL: %s\n\n", issue.PermalinkURL)

	if event != nil {
		fmt.Fprintf(&b, "### Event: %s\n", event.ID)

		exc, _ := ParseExceptions(event)
		if exc != nil {
			for _, v := range exc.Values {
				fmt.Fprintf(&b, "\n#### Exception: %s: %s\n", v.Type, v.Value)
				if v.Stacktrace != nil {
					fmt.Fprintf(&b, "\nStacktrace (most recent call last):\n")
					for i := len(v.Stacktrace.Frames) - 1; i >= 0; i-- {
						f := v.Stacktrace.Frames[i]
						inApp := ""
						if f.InApp {
							inApp = " [in-app]"
						}
						fmt.Fprintf(&b, "  %s:%d in %s%s\n", f.Filename, f.LineNo, f.Function, inApp)
					}
				}
			}
		}

		bc, _ := ParseBreadcrumbs(event)
		if bc != nil && len(bc.Values) > 0 {
			fmt.Fprintf(&b, "\n#### Breadcrumbs (last %d):\n", min(len(bc.Values), 20))
			start := max(0, len(bc.Values)-20)
			for _, crumb := range bc.Values[start:] {
				fmt.Fprintf(&b, "  [%s] %s: %s\n", crumb.Level, crumb.Category, crumb.Message)
			}
		}

		if len(event.Tags) > 0 {
			fmt.Fprintf(&b, "\n#### Tags:\n")
			for _, tag := range event.Tags {
				fmt.Fprintf(&b, "  %s: %s\n", tag.Key, tag.Value)
			}
		}
	}

	return b.String()
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.authToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("sentry API %s returned %d: %s", path, resp.StatusCode, string(body))
	}

	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) put(ctx context.Context, path, body string) error {
	req, err := http.NewRequestWithContext(ctx, "PUT", c.baseURL+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.authToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("sentry API PUT %s returned %d: %s", path, resp.StatusCode, string(respBody))
	}
	return nil
}
