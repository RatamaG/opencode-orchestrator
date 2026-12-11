// Package store provides the persistent task store for the orchestrator.
package store

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

type TaskType string

const (
	TypeCode TaskType = "code"
	TypeNote TaskType = "note"
)

type TaskStatus string

const (
	StatusQueued  TaskStatus = "queued"
	StatusRunning TaskStatus = "running"
	StatusDone    TaskStatus = "done"
	StatusFailed  TaskStatus = "failed"
)

type Task struct {
	ID        string
	Project   string
	Type      TaskType
	RepoPath  string // only used for "code" tasks
	Prompt    string
	Status    TaskStatus
	Result    string  // short result note or error summary
	LogPath   string  // path to the full log file, for "code" tasks
	Model     string  // model requested at creation (`--model`); after a run, the model actually used
	CostNote  string  // human-readable cost/tokens for the run, e.g. "$0.001681 · 9,713 in / 182 out tokens"
	CostUSD   float64 // exact run cost in USD, for numeric aggregation
	TokensIn  int64   // input tokens reported for the run
	TokensOut int64   // output tokens reported for the run
	SessionID string  // OpenCode session id for the run, when it could be identified
	CreatedAt time.Time
	UpdatedAt time.Time
}

type Store struct {
	db *sql.DB
}

// Open opens (and, if needed, creates and migrates) the SQLite database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if _, err := db.Exec(`PRAGMA journal_mode=WAL;`); err != nil {
		return nil, fmt.Errorf("set wal mode: %w", err)
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	if _, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS tasks (
	id          TEXT PRIMARY KEY,
	project     TEXT NOT NULL,
	type        TEXT NOT NULL,
	repo_path   TEXT NOT NULL DEFAULT '',
	prompt      TEXT NOT NULL,
	status      TEXT NOT NULL,
	result      TEXT NOT NULL DEFAULT '',
	log_path    TEXT NOT NULL DEFAULT '',
	model       TEXT NOT NULL DEFAULT '',
	cost_note   TEXT NOT NULL DEFAULT '',
	cost_usd    REAL NOT NULL DEFAULT 0,
	tokens_in   INTEGER NOT NULL DEFAULT 0,
	tokens_out  INTEGER NOT NULL DEFAULT 0,
	session_id  TEXT NOT NULL DEFAULT '',
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tasks_project ON tasks(project);
CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status);
`); err != nil {
		return err
	}
	// Databases created before the model/cost columns existed won't get them
	// from the CREATE TABLE above (IF NOT EXISTS is a no-op for them), so add
	// any missing columns explicitly. Tolerate "column already exists" so
	// migrate stays idempotent on fresh and already-migrated databases.
	for _, col := range []string{
		`model TEXT NOT NULL DEFAULT ''`,
		`cost_note TEXT NOT NULL DEFAULT ''`,
		`cost_usd REAL NOT NULL DEFAULT 0`,
		`tokens_in INTEGER NOT NULL DEFAULT 0`,
		`tokens_out INTEGER NOT NULL DEFAULT 0`,
		`session_id TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := s.db.Exec(`ALTER TABLE tasks ADD COLUMN ` + col); err != nil {
			if strings.Contains(err.Error(), "duplicate column name") || strings.Contains(err.Error(), "already exists") {
				continue
			}
			return err
		}
	}
	return nil
}

// Add inserts a new task and returns it with its generated ID and timestamps set.
func (s *Store) Add(t Task) (Task, error) {
	if t.ID == "" {
		t.ID = uuid.Must(uuid.NewV7()).String()
	}
	if t.Status == "" {
		t.Status = StatusQueued
	}
	now := time.Now().UTC()
	t.CreatedAt = now
	t.UpdatedAt = now

	_, err := s.db.Exec(
		`INSERT INTO tasks (id, project, type, repo_path, prompt, status, result, log_path, model, cost_note, cost_usd, tokens_in, tokens_out, session_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Project, string(t.Type), t.RepoPath, t.Prompt, string(t.Status), t.Result, t.LogPath, t.Model, t.CostNote, t.CostUSD, t.TokensIn, t.TokensOut, t.SessionID,
		t.CreatedAt.Format(time.RFC3339), t.UpdatedAt.Format(time.RFC3339),
	)
	if err != nil {
		return Task{}, fmt.Errorf("insert task: %w", err)
	}
	return t, nil
}

// List returns all tasks, newest first. If project is non-empty, filters to that project.
func (s *Store) List(project string) ([]Task, error) {
	query := `SELECT id, project, type, repo_path, prompt, status, result, log_path, model, cost_note, cost_usd, tokens_in, tokens_out, session_id, created_at, updated_at FROM tasks`
	args := []any{}
	if project != "" {
		query += ` WHERE project = ?`
		args = append(args, project)
	}
	query += ` ORDER BY created_at DESC`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	defer rows.Close()

	var tasks []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

// Get returns a single task by ID (or an ID prefix, if it uniquely matches).
func (s *Store) Get(id string) (Task, error) {
	row := s.db.QueryRow(
		`SELECT id, project, type, repo_path, prompt, status, result, log_path, model, cost_note, cost_usd, tokens_in, tokens_out, session_id, created_at, updated_at
		 FROM tasks WHERE id = ? OR id LIKE ? LIMIT 1`,
		id, id+"%",
	)
	return scanTask(row)
}

// UpdateStatus sets a task's status, result note, and log path, bumping updated_at.
// It intentionally does not touch the model/cost/session columns.
func (s *Store) UpdateStatus(id string, status TaskStatus, result string, logPath string) error {
	_, err := s.db.Exec(
		`UPDATE tasks SET status = ?, result = ?, log_path = ?, updated_at = ? WHERE id = ?`,
		string(status), result, logPath, time.Now().UTC().Format(time.RFC3339), id,
	)
	if err != nil {
		return fmt.Errorf("update task status: %w", err)
	}
	return nil
}

// UpdateRunInfo is like UpdateStatus, but also records what the run actually
// used: the resolved model, a human-readable cost/tokens note, the raw numeric
// cost/token figures (for summing in the dashboard), and the OpenCode session
// id. The dispatcher calls it when a run finishes, before the task is shown as
// done/failed.
func (s *Store) UpdateRunInfo(id string, status TaskStatus, result string, logPath string, model string, costNote string, sessionID string, costUSD float64, tokensIn int64, tokensOut int64) error {
	_, err := s.db.Exec(
		`UPDATE tasks SET status = ?, result = ?, log_path = ?, model = ?, cost_note = ?, cost_usd = ?, tokens_in = ?, tokens_out = ?, session_id = ?, updated_at = ? WHERE id = ?`,
		string(status), result, logPath, model, costNote, costUSD, tokensIn, tokensOut, sessionID, time.Now().UTC().Format(time.RFC3339), id,
	)
	if err != nil {
		return fmt.Errorf("update task run info: %w", err)
	}
	return nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanTask(row scanner) (Task, error) {
	var t Task
	var typ, status, created, updated string
	err := row.Scan(&t.ID, &t.Project, &typ, &t.RepoPath, &t.Prompt, &status, &t.Result, &t.LogPath, &t.Model, &t.CostNote, &t.CostUSD, &t.TokensIn, &t.TokensOut, &t.SessionID, &created, &updated)
	if err != nil {
		return Task{}, fmt.Errorf("scan task: %w", err)
	}
	t.Type = TaskType(typ)
	t.Status = TaskStatus(status)
	t.CreatedAt, _ = time.Parse(time.RFC3339, created)
	t.UpdatedAt, _ = time.Parse(time.RFC3339, updated)
	return t, nil
}
