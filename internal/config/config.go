package config

import (
	"fmt"
	"os"
)

type Config struct {
	// Server
	Port string

	// Sentry
	SentryDSN          string
	SentryAuthToken    string
	SentryOrg          string
	SentryWebhookSecret string

	// GitHub
	GitHubToken   string
	GitHubOwner   string
	GitHubBaseURL string // optional, for GHE

	// Slack
	SlackBotToken    string
	SlackSigningSecret string
	SlackChannel     string

	// Gemini
	GeminiAPIKey string
	GeminiModel  string

	// Storage
	DBPath string

	// Sandbox
	SandboxDir string

	// Behavior
	SkipPR bool
}

// Load loads config for serve mode (all services required).
func Load() (*Config, error) {
	return load(false)
}

// LoadForCLI loads config for CLI mode (Slack is optional).
func LoadForCLI() (*Config, error) {
	return load(true)
}

func load(cliMode bool) (*Config, error) {
	c := &Config{
		Port:        envOr("PORT", "8080"),
		GeminiModel: envOr("GEMINI_MODEL", "gemini-2.5-flash"),
		DBPath:      envOr("DB_PATH", "sentry-agent.db"),
		SandboxDir:  envOr("SANDBOX_DIR", "/tmp/sentry-agent-sandbox"),
	}

	required := map[string]*string{
		"SENTRY_AUTH_TOKEN": &c.SentryAuthToken,
		"SENTRY_ORG":       &c.SentryOrg,
		"GEMINI_API_KEY":   &c.GeminiAPIKey,
	}

	if !cliMode {
		required["GITHUB_TOKEN"] = &c.GitHubToken
		required["GITHUB_OWNER"] = &c.GitHubOwner
		required["SLACK_BOT_TOKEN"] = &c.SlackBotToken
		required["SLACK_CHANNEL"] = &c.SlackChannel
	}

	var missing []string
	for env, ptr := range required {
		v := os.Getenv(env)
		if v == "" {
			missing = append(missing, env)
			continue
		}
		*ptr = v
	}

	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required environment variables: %v", missing)
	}

	// Optional
	c.SentryDSN = os.Getenv("SENTRY_DSN")
	c.SentryWebhookSecret = os.Getenv("SENTRY_WEBHOOK_SECRET")
	c.GitHubBaseURL = os.Getenv("GITHUB_BASE_URL")
	c.SlackSigningSecret = os.Getenv("SLACK_SIGNING_SECRET")
	if cliMode {
		c.GitHubToken = os.Getenv("GITHUB_TOKEN")
		c.GitHubOwner = os.Getenv("GITHUB_OWNER")
		c.SlackBotToken = os.Getenv("SLACK_BOT_TOKEN")
		c.SlackChannel = os.Getenv("SLACK_CHANNEL")
	}

	return c, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
