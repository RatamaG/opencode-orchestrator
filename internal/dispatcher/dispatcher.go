// Package dispatcher runs "code" tasks against OpenCode, non-interactively.
package dispatcher

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"orq/internal/store"
)

// LogDir is where full OpenCode run logs are written, one file per task.
const LogDir = "logs"

// Run dispatches a single "code" task: it shells out to `opencode run` with the
// task's prompt, in the task's repo directory, captures full stdout/stderr to a
// log file, and updates the task's status in st based on the exit code.
//
// NOTE (verified 2026-12-09): the earlier permissions bug (root-owned files
// under ~/.local/share/opencode/) has been fixed with a chown back to the
// normal user. `opencode run --auto` without --standalone still fails here
// with "Timed out waiting for the background service to start" — there is no
// long-running `opencode serve --service` for this user to connect to. Adding
// `--standalone` (run with a private server instead of the background
// service) fixes it; verified end-to-end against a throwaway scratch repo:
// queued -> running -> done, and the requested file was actually created.
func Run(ctx context.Context, st *store.Store, t store.Task, logDir string) error {
	if t.Type != store.TypeCode {
		return fmt.Errorf("dispatcher.Run: task %s is not a code task", t.ID)
	}
	if t.RepoPath == "" {
		return fmt.Errorf("dispatcher.Run: task %s has no repo path", t.ID)
	}

	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	logPath := filepath.Join(logDir, t.ID+".log")

	if err := st.UpdateStatus(t.ID, store.StatusRunning, "", logPath); err != nil {
		return fmt.Errorf("mark running: %w", err)
	}

	logFile, err := os.Create(logPath)
	if err != nil {
		_ = st.UpdateStatus(t.ID, store.StatusFailed, "could not create log file: "+err.Error(), logPath)
		return fmt.Errorf("create log file: %w", err)
	}
	defer logFile.Close()

	writer := bufio.NewWriter(logFile)
	defer writer.Flush()

	fmt.Fprintf(writer, "=== orq dispatch: task %s, project %q, repo %q ===\n", t.ID, t.Project, t.RepoPath)
	fmt.Fprintf(writer, "=== started at %s ===\n\n", time.Now().UTC().Format(time.RFC3339))

	// `opencode run --auto <message...>` run in the repo directory (via cmd.Dir)
	// is the one-shot non-interactive invocation this CLI actually supports;
	// --auto auto-approves permissions so it doesn't block waiting on a TTY.
	// If the task carries a model, pass it through with --model
	// (provider/model#variant). --title tags the resulting session with a
	// unique, task-derived title ("orq-<taskID>") so the session — and with
	// it the exact per-session cost/tokens — can be found again afterwards
	// via `opencode session list` + `opencode session export` (see
	// sessionRunInfo). Without a stable tag there is no reliable way to
	// isolate one run's cost: `opencode stats` is aggregated per project.
	args := []string{"run", "--auto", "--standalone"}
	if t.Model != "" {
		args = append(args, "--model", t.Model)
	}
	args = append(args, "--title", "orq-"+t.ID, t.Prompt)

	cmd := exec.CommandContext(ctx, "opencode", args...)
	cmd.Dir = t.RepoPath
	// OpenCode resolves the working directory from $PWD, not just getcwd():
	// verified 2026-12-09 — with cmd.Dir set but $PWD inherited from the
	// orchestrator process, `opencode run` happily created files in the
	// orchestrator's own directory instead of the task's repo. Pin $PWD to
	// the repo so the run really happens there.
	cmd.Env = envWithPWD(t.RepoPath)
	cmd.Stdout = writer
	cmd.Stderr = writer

	runErr := cmd.Run()
	writer.Flush()

	fmt.Fprintf(writer, "\n=== finished at %s ===\n", time.Now().UTC().Format(time.RFC3339))
	writer.Flush()

	// Best-effort extraction of what the run actually used. Model resolution
	// order: exact per-session export > model requested for the task >
	// model parsed from the log's "> build · <model>" lines. Cost/tokens
	// only come from the per-session export; if that lookup fails the task
	// simply keeps an empty cost note instead of a guessed number.
	sessionInfo := sessionRunInfo(ctx, t.RepoPath, t.ID)
	model := sessionInfo.Model
	if model == "" {
		model = t.Model
	}
	if model == "" {
		if data, err := os.ReadFile(logPath); err == nil {
			model = modelFromLog(data)
		}
	}
	// Any model we did record was either requested or actually used; if the
	// run itself failed before OpenCode printed a model line and none was
	// requested, modelFromLog returns "" and the field stays empty.
	fmt.Fprintf(writer, "=== orq run info: model=%q cost=%q session=%q ===\n", model, sessionInfo.CostNote, sessionInfo.SessionID)
	writer.Flush()

	status := store.StatusDone
	result := "completed"
	if runErr != nil {
		status = store.StatusFailed
		result = runErr.Error()
	}
	_ = st.UpdateRunInfo(t.ID, status, result, logPath, model, sessionInfo.CostNote, sessionInfo.SessionID, sessionInfo.CostUSD, sessionInfo.TokensIn, sessionInfo.TokensOut)

	if runErr != nil {
		return fmt.Errorf("opencode run failed: %w", runErr)
	}
	return nil
}

// envWithPWD returns os.Environ() with PWD replaced by dir (appending it if
// absent), so child processes that trust $PWD see the right directory.
func envWithPWD(dir string) []string {
	env := os.Environ()
	for i, kv := range env {
		if strings.HasPrefix(kv, "PWD=") {
			env[i] = "PWD=" + dir
			return env
		}
	}
	return append(env, "PWD="+dir)
}

var (
	ansiRe     = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")
	logModelRe = regexp.MustCompile(`>\s+\S+\s+·\s+(\S+)`)
)

// modelFromLog extracts the most frequently mentioned model id from the
// run log's "> <agent> · <model>" header lines (e.g.
// "> build · deepseek-v4.1-flash"). Ties go to the first seen. Returns ""
// when no such line is present. Note the log only carries the bare model
// id, without the provider prefix.
func modelFromLog(data []byte) string {
	text := ansiRe.ReplaceAllString(string(data), "")
	counts := map[string]int{}
	var order []string
	for _, m := range logModelRe.FindAllStringSubmatch(text, -1) {
		id := m[1]
		if counts[id] == 0 {
			order = append(order, id)
		}
		counts[id]++
	}
	best, bestN := "", 0
	for _, id := range order {
		if counts[id] > bestN {
			best, bestN = id, counts[id]
		}
	}
	return best
}

// sessionInfo is the best-effort per-run information extracted after an
// `opencode run` exits. Numeric fields stay zero when the session export
// could not be read, so callers always get a safe, summable value.
type sessionInfo struct {
	SessionID string
	Model     string
	CostNote  string
	CostUSD   float64
	TokensIn  int64
	TokensOut int64
}

// sessionRunInfo finds the OpenCode session created by a run tagged with
// title "orq-<taskID>" and returns its session id, the full
// "provider/model" id from the session export, and the exact numeric and
// human-readable cost/tokens figures. Every step is best-effort: on any
// failure it returns a zero sessionInfo, and the caller falls back to the
// requested/logged model with no cost note.
func sessionRunInfo(ctx context.Context, repoPath string, taskID string) sessionInfo {
	title := "orq-" + taskID

	listCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	listCmd := exec.CommandContext(listCtx, "opencode", "session", "list", "--standalone", "--format", "json", "-n", "50")
	listCmd.Dir = repoPath
	listCmd.Env = envWithPWD(repoPath)
	out, err := listCmd.Output()
	if err != nil {
		return sessionInfo{}
	}
	var sessions []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(out, &sessions); err != nil {
		return sessionInfo{}
	}
	// Sessions come back newest first; if a task was somehow run twice the
	// first (newest) match is the latest run, which is what we want.
	sessionID := ""
	for _, s := range sessions {
		if s.Title == title && s.ID != "" {
			sessionID = s.ID
			break
		}
	}
	if sessionID == "" {
		return sessionInfo{}
	}

	expCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	expCmd := exec.CommandContext(expCtx, "opencode", "session", "export", "--standalone", sessionID)
	expCmd.Dir = repoPath
	expCmd.Env = envWithPWD(repoPath)
	expOut, err := expCmd.Output()
	if err != nil {
		return sessionInfo{SessionID: sessionID}
	}
	type modelRef struct {
		ID         string `json:"id"`
		ProviderID string `json:"providerID"`
	}
	var exp struct {
		Messages []struct {
			Model *modelRef `json:"model"`
		} `json:"messages"`
		Info struct {
			Cost   float64   `json:"cost"`
			Model  *modelRef `json:"model"`
			Tokens struct {
				Input     int64 `json:"input"`
				Output    int64 `json:"output"`
				Reasoning int64 `json:"reasoning"`
				Cache     struct {
					Read  int64 `json:"read"`
					Write int64 `json:"write"`
				} `json:"cache"`
			} `json:"tokens"`
		} `json:"info"`
	}
	if err := json.Unmarshal(expOut, &exp); err != nil {
		return sessionInfo{SessionID: sessionID}
	}

	model := ""
	if exp.Info.Model != nil && exp.Info.Model.ID != "" {
		if exp.Info.Model.ProviderID != "" {
			model = exp.Info.Model.ProviderID + "/" + exp.Info.Model.ID
		} else {
			model = exp.Info.Model.ID
		}
	}
	if model == "" {
		// Sessions started without an explicit --model carry no info.model;
		// the assistant messages still record provider+id per step. Take the
		// most frequent one.
		counts := map[string]int{}
		var order []string
		for _, m := range exp.Messages {
			if m.Model == nil || m.Model.ID == "" {
				continue
			}
			full := m.Model.ID
			if m.Model.ProviderID != "" {
				full = m.Model.ProviderID + "/" + full
			}
			if counts[full] == 0 {
				order = append(order, full)
			}
			counts[full]++
		}
		bestN := 0
		for _, full := range order {
			if counts[full] > bestN {
				model, bestN = full, counts[full]
			}
		}
	}
	return sessionInfo{
		SessionID: sessionID,
		Model:     model,
		CostNote:  formatCostNote(exp.Info.Cost, exp.Info.Tokens.Input, exp.Info.Tokens.Output),
		CostUSD:   exp.Info.Cost,
		TokensIn:  exp.Info.Tokens.Input,
		TokensOut: exp.Info.Tokens.Output,
	}
}

// formatCostNote renders exact per-session figures compactly, e.g.
// "$0.001681 · 9,713 in / 182 out tokens". A zero cost (free models) prints
// as "$0".
func formatCostNote(cost float64, inputTokens int64, outputTokens int64) string {
	costStr := strings.TrimRight(strings.TrimRight(strconv.FormatFloat(cost, 'f', 6, 64), "0"), ".")
	if costStr == "" || costStr == "-0" {
		costStr = "0"
	}
	return fmt.Sprintf("$%s · %s in / %s out tokens", costStr, thousands(inputTokens), thousands(outputTokens))
}

// thousands formats an int64 with comma separators.
func thousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			b = append(b, ',')
		}
		b = append(b, c)
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}
