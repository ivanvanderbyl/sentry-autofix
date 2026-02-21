package sentry

import (
	"encoding/json"
	"time"
)

// WebhookPayload represents the payload sent by Sentry webhooks.
// Supports both issue alerts and metric alerts.
type WebhookPayload struct {
	Action   string          `json:"action"`
	Data     WebhookData     `json:"data"`
	Actor    WebhookActor    `json:"actor"`
	Resource string          `json:"resource"`
}

type WebhookData struct {
	Issue *WebhookIssue `json:"issue,omitempty"`
	Event *WebhookEvent `json:"event,omitempty"`
}

type WebhookIssue struct {
	ID        string     `json:"id"`
	ShortID   string     `json:"shortId"`
	Title     string     `json:"title"`
	Culprit   string     `json:"culprit"`
	Level     string     `json:"level"`
	Status    string     `json:"status"`
	Platform  string     `json:"platform"`
	Project   ProjectRef `json:"project"`
	FirstSeen time.Time  `json:"firstSeen"`
	LastSeen  time.Time  `json:"lastSeen"`
	Metadata  IssueMetadata `json:"metadata"`
}

type WebhookEvent struct {
	EventID  string          `json:"event_id"`
	Title    string          `json:"title"`
	Message  string          `json:"message"`
	Tags     json.RawMessage `json:"tags"`
}

type WebhookActor struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}
