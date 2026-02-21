package slack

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
	botToken   string
	channel    string
	httpClient *http.Client
}

func NewClient(botToken, channel string) *Client {
	return &Client{
		botToken:   botToken,
		channel:    channel,
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}
}

type Message struct {
	Channel  string `json:"channel"`
	Text     string `json:"text,omitempty"`
	Blocks   any    `json:"blocks,omitempty"`
	ThreadTS string `json:"thread_ts,omitempty"`
}

type MessageResponse struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	TS      string `json:"ts"`
	Channel string `json:"channel"`
}

func (c *Client) PostMessage(ctx context.Context, text string) (*MessageResponse, error) {
	return c.post(ctx, &Message{
		Channel: c.channel,
		Text:    text,
	})
}

func (c *Client) PostThreadMessage(ctx context.Context, threadTS, text string) (*MessageResponse, error) {
	return c.post(ctx, &Message{
		Channel:  c.channel,
		Text:     text,
		ThreadTS: threadTS,
	})
}

// PostNewIssue posts a formatted new issue notification and returns the thread timestamp.
func (c *Client) PostNewIssue(ctx context.Context, title, issueURL, projectSlug, level string) (string, error) {
	emoji := ":warning:"
	if level == "error" || level == "fatal" {
		emoji = ":rotating_light:"
	}

	text := fmt.Sprintf("%s *New Sentry Issue*\n*%s*\nProject: `%s` | Level: `%s`\n<%s|View in Sentry>",
		emoji, title, projectSlug, level, issueURL)

	resp, err := c.PostMessage(ctx, text)
	if err != nil {
		return "", err
	}
	return resp.TS, nil
}

func (c *Client) PostPROpened(ctx context.Context, threadTS, prURL, title string) error {
	text := fmt.Sprintf(":hammer_and_wrench: *PR opened:* <%s|%s>\nI've analyzed the error and opened a fix. Please review.", prURL, title)
	_, err := c.PostThreadMessage(ctx, threadTS, text)
	return err
}

func (c *Client) PostPRMerged(ctx context.Context, threadTS, prURL string) error {
	text := fmt.Sprintf(":white_check_mark: *PR merged:* <%s|View PR>\nFix deployed. Monitoring for regressions...", prURL)
	_, err := c.PostThreadMessage(ctx, threadTS, text)
	return err
}

func (c *Client) PostRegression(ctx context.Context, threadTS, issueURL string) error {
	text := fmt.Sprintf(":x: *Regression detected!*\nThe fix did not resolve the issue. <%s|View in Sentry>\nI'll investigate further.", issueURL)
	_, err := c.PostThreadMessage(ctx, threadTS, text)
	return err
}

func (c *Client) PostStatus(ctx context.Context, threadTS, status string) error {
	_, err := c.PostThreadMessage(ctx, threadTS, status)
	return err
}

func (c *Client) post(ctx context.Context, msg *Message) (*MessageResponse, error) {
	body, _ := json.Marshal(msg)
	req, err := http.NewRequestWithContext(ctx, "POST", "https://slack.com/api/chat.postMessage", strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.botToken)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var msgResp MessageResponse
	if err := json.Unmarshal(respBody, &msgResp); err != nil {
		return nil, fmt.Errorf("parsing slack response: %w", err)
	}

	if !msgResp.OK {
		return nil, fmt.Errorf("slack API error: %s", msgResp.Error)
	}

	return &msgResp, nil
}
