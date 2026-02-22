package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

type IssueStatus string

const (
	StatusNew        IssueStatus = "new"
	StatusTriaging   IssueStatus = "triaging"
	StatusFixing     IssueStatus = "fixing"
	StatusPROpen     IssueStatus = "pr_open"
	StatusPRMerged   IssueStatus = "pr_merged"
	StatusResolved   IssueStatus = "resolved"
	StatusRegressed  IssueStatus = "regressed"
	StatusFailed     IssueStatus = "failed"
)

type TrackedIssue struct {
	ID                int64
	SentryIssueID     string
	SentryProjectSlug string
	Title             string
	Status            IssueStatus
	PRNumber          int
	PRRepo            string
	PRURL             string
	SessionID         string
	SlackThreadTS     string
	ErrorMessage      string
	StackTrace        string
	TriageOutput      string
	FixPlan           string
	FixResult         string
	AttemptCount      int
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type Store struct {
	db *sql.DB
}

func New(dbPath string) (*Store, error) {
	db, err := sql.Open("sqlite", dbPath+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}

	if err := migrate(db); err != nil {
		return nil, fmt.Errorf("migrating database: %w", err)
	}

	return &Store{db: db}, nil
}

func migrate(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS tracked_issues (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sentry_issue_id TEXT UNIQUE NOT NULL,
			sentry_project_slug TEXT NOT NULL,
			title TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'new',
			pr_number INTEGER DEFAULT 0,
			pr_repo TEXT DEFAULT '',
			pr_url TEXT DEFAULT '',
			session_id TEXT DEFAULT '',
			slack_thread_ts TEXT DEFAULT '',
			error_message TEXT DEFAULT '',
			stack_trace TEXT DEFAULT '',
			triage_output TEXT DEFAULT '',
			fix_plan TEXT DEFAULT '',
			fix_result TEXT DEFAULT '',
			attempt_count INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);
		CREATE INDEX IF NOT EXISTS idx_tracked_issues_status ON tracked_issues(status);
		CREATE INDEX IF NOT EXISTS idx_tracked_issues_sentry_id ON tracked_issues(sentry_issue_id);
	`)
	if err != nil {
		return err
	}

	// Add columns for existing databases.
	for _, col := range []string{
		"ALTER TABLE tracked_issues ADD COLUMN triage_output TEXT DEFAULT ''",
		"ALTER TABLE tracked_issues ADD COLUMN fix_plan TEXT DEFAULT ''",
		"ALTER TABLE tracked_issues ADD COLUMN fix_result TEXT DEFAULT ''",
		"ALTER TABLE tracked_issues ADD COLUMN attempt_count INTEGER DEFAULT 0",
	} {
		db.Exec(col) // ignore "duplicate column" errors
	}
	return nil
}

func (s *Store) CreateIssue(ctx context.Context, issue *TrackedIssue) error {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO tracked_issues (sentry_issue_id, sentry_project_slug, title, status, error_message, stack_trace)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(sentry_issue_id) DO UPDATE SET
			status = CASE WHEN excluded.status = 'new' THEN tracked_issues.status ELSE excluded.status END,
			updated_at = CURRENT_TIMESTAMP
	`, issue.SentryIssueID, issue.SentryProjectSlug, issue.Title, issue.Status, issue.ErrorMessage, issue.StackTrace)
	if err != nil {
		return err
	}
	id, _ := result.LastInsertId()
	issue.ID = id
	return nil
}

func (s *Store) UpdateStatus(ctx context.Context, sentryIssueID string, status IssueStatus) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE tracked_issues SET status = ?, updated_at = CURRENT_TIMESTAMP WHERE sentry_issue_id = ?
	`, status, sentryIssueID)
	return err
}

func (s *Store) UpdatePR(ctx context.Context, sentryIssueID string, prNumber int, prRepo, prURL string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE tracked_issues SET pr_number = ?, pr_repo = ?, pr_url = ?, status = 'pr_open', updated_at = CURRENT_TIMESTAMP
		WHERE sentry_issue_id = ?
	`, prNumber, prRepo, prURL, sentryIssueID)
	return err
}

func (s *Store) UpdateSessionID(ctx context.Context, sentryIssueID, sessionID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE tracked_issues SET session_id = ?, updated_at = CURRENT_TIMESTAMP WHERE sentry_issue_id = ?
	`, sessionID, sentryIssueID)
	return err
}

func (s *Store) UpdateSlackThread(ctx context.Context, sentryIssueID, threadTS string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE tracked_issues SET slack_thread_ts = ?, updated_at = CURRENT_TIMESTAMP WHERE sentry_issue_id = ?
	`, threadTS, sentryIssueID)
	return err
}

// UpdatePipelineOutputs persists the agent outputs so they survive across
// regressions and retries.
func (s *Store) UpdatePipelineOutputs(ctx context.Context, sentryIssueID, triageOutput, fixPlan, fixResult string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE tracked_issues
		SET triage_output = ?, fix_plan = ?, fix_result = ?, updated_at = CURRENT_TIMESTAMP
		WHERE sentry_issue_id = ?
	`, triageOutput, fixPlan, fixResult, sentryIssueID)
	return err
}

// IncrementAttempt bumps the attempt counter for a regressed issue.
func (s *Store) IncrementAttempt(ctx context.Context, sentryIssueID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE tracked_issues SET attempt_count = attempt_count + 1, updated_at = CURRENT_TIMESTAMP
		WHERE sentry_issue_id = ?
	`, sentryIssueID)
	return err
}

const issueColumns = `id, sentry_issue_id, sentry_project_slug, title, status, pr_number, pr_repo, pr_url,
	session_id, slack_thread_ts, error_message, stack_trace,
	triage_output, fix_plan, fix_result, attempt_count, created_at, updated_at`

func (s *Store) GetByIssueID(ctx context.Context, sentryIssueID string) (*TrackedIssue, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+issueColumns+` FROM tracked_issues WHERE sentry_issue_id = ?
	`, sentryIssueID)
	return scanIssue(row)
}

func (s *Store) GetByPR(ctx context.Context, prRepo string, prNumber int) (*TrackedIssue, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+issueColumns+` FROM tracked_issues WHERE pr_repo = ? AND pr_number = ?
	`, prRepo, prNumber)
	return scanIssue(row)
}

func (s *Store) ListByStatus(ctx context.Context, status IssueStatus) ([]*TrackedIssue, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+issueColumns+` FROM tracked_issues WHERE status = ? ORDER BY created_at DESC
	`, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var issues []*TrackedIssue
	for rows.Next() {
		issue, err := scanIssueRows(rows)
		if err != nil {
			return nil, err
		}
		issues = append(issues, issue)
	}
	return issues, rows.Err()
}

func (s *Store) ListAll(ctx context.Context, limit int) ([]*TrackedIssue, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+issueColumns+` FROM tracked_issues ORDER BY created_at DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var issues []*TrackedIssue
	for rows.Next() {
		issue, err := scanIssueRows(rows)
		if err != nil {
			return nil, err
		}
		issues = append(issues, issue)
	}
	return issues, rows.Err()
}

func (s *Store) Close() error {
	return s.db.Close()
}

type scanner interface {
	Scan(dest ...any) error
}

func scanIssue(row *sql.Row) (*TrackedIssue, error) {
	i := &TrackedIssue{}
	err := row.Scan(&i.ID, &i.SentryIssueID, &i.SentryProjectSlug, &i.Title, &i.Status,
		&i.PRNumber, &i.PRRepo, &i.PRURL, &i.SessionID, &i.SlackThreadTS,
		&i.ErrorMessage, &i.StackTrace,
		&i.TriageOutput, &i.FixPlan, &i.FixResult, &i.AttemptCount,
		&i.CreatedAt, &i.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return i, nil
}

func scanIssueRows(rows *sql.Rows) (*TrackedIssue, error) {
	i := &TrackedIssue{}
	err := rows.Scan(&i.ID, &i.SentryIssueID, &i.SentryProjectSlug, &i.Title, &i.Status,
		&i.PRNumber, &i.PRRepo, &i.PRURL, &i.SessionID, &i.SlackThreadTS,
		&i.ErrorMessage, &i.StackTrace,
		&i.TriageOutput, &i.FixPlan, &i.FixResult, &i.AttemptCount,
		&i.CreatedAt, &i.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return i, nil
}
