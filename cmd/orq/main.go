// Command orq is the thin CLI for the local task orchestrator. It is meant
// to be invoked by a human or by a Claude Code session during a conversation,
// to queue and inspect tasks tracked across several unrelated projects.
package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"orq/internal/dispatcher"
	"orq/internal/store"
)

// fallbackModel is used for tasks created without an explicit --model when
// ORQ_DEFAULT_MODEL is not set. The dispatcher then always passes it to
// `opencode run` instead of falling back to OpenCode's own default. Set
// ORQ_DEFAULT_MODEL to another model id to change it, or to an empty string
// to leave the choice to OpenCode.
const fallbackModel = "opencode-go/deepseek-v4.1-flash"

// defaultModel returns the model stored on tasks created without an explicit
// --model. ORQ_DEFAULT_MODEL overrides the built-in fallback; an explicitly
// empty value means "no default", letting OpenCode pick its own model.
func defaultModel() string {
	if m, ok := os.LookupEnv("ORQ_DEFAULT_MODEL"); ok {
		return m
	}
	return fallbackModel
}

func dbPath() string {
	if p := os.Getenv("ORQ_DB"); p != "" {
		return p
	}
	return "orq.db"
}

func logDir() string {
	if p := os.Getenv("ORQ_LOG_DIR"); p != "" {
		return p
	}
	return dispatcher.LogDir
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}

	st, err := store.Open(dbPath())
	if err != nil {
		fatal(err)
	}
	defer st.Close()

	cmd := os.Args[1]
	args := os.Args[2:]

	var runErr error
	switch cmd {
	case "add":
		runErr = cmdAdd(st, args)
	case "list", "ls":
		runErr = cmdList(st, args)
	case "status", "show":
		runErr = cmdStatus(st, args)
	case "log":
		runErr = cmdLog(st, args)
	case "done":
		runErr = cmdSetStatus(st, args, store.StatusDone)
	case "fail":
		runErr = cmdSetStatus(st, args, store.StatusFailed)
	case "run":
		runErr = cmdRun(st, args)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "orq: unknown command %q\n\n", cmd)
		usage()
		os.Exit(1)
	}

	if runErr != nil {
		fatal(runErr)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `orq - local task orchestrator CLI

Usage:
  orq add --project NAME --type code|note --prompt "..." [--repo /path/to/repo] [--model provider/model#variant]
  orq list [--project NAME]
  orq status <id>
  orq log <id>
  orq run <id>            # dispatch a queued "code" task to OpenCode now
  orq done <id>
  orq fail <id>

Env:
  ORQ_DB             path to the SQLite database file (default: ./orq.db)
  ORQ_LOG_DIR        directory for OpenCode run logs (default: ./logs)
  ORQ_DEFAULT_MODEL  model for tasks created without --model; set it empty
                     to let OpenCode choose (default: opencode-go/deepseek-v4.1-flash)
`)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "orq: error:", err)
	os.Exit(1)
}

// flagSet is a tiny manual parser for `--flag value` pairs; avoids pulling in
// the stdlib flag package's package-level global state across subcommands.
func flagSet(args []string) map[string]string {
	out := map[string]string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			continue
		}
		name := strings.TrimPrefix(a, "--")
		if i+1 < len(args) {
			out[name] = args[i+1]
			i++
		}
	}
	return out
}

func cmdAdd(st *store.Store, args []string) error {
	f := flagSet(args)
	project := f["project"]
	typ := f["type"]
	prompt := f["prompt"]
	repo := f["repo"]
	model := f["model"]

	if project == "" || typ == "" || prompt == "" {
		return fmt.Errorf("add requires --project, --type (code|note), and --prompt")
	}
	t := store.TaskType(typ)
	if t != store.TypeCode && t != store.TypeNote {
		return fmt.Errorf("--type must be %q or %q, got %q", store.TypeCode, store.TypeNote, typ)
	}
	if t == store.TypeCode && repo == "" {
		return fmt.Errorf("--repo is required for a code task")
	}
	if model == "" {
		model = defaultModel()
	}

	task, err := st.Add(store.Task{
		Project:  project,
		Type:     t,
		RepoPath: repo,
		Prompt:   prompt,
		Model:    model,
	})
	if err != nil {
		return err
	}
	fmt.Println(task.ID)
	return nil
}

func cmdList(st *store.Store, args []string) error {
	f := flagSet(args)
	tasks, err := st.List(f["project"])
	if err != nil {
		return err
	}
	if len(tasks) == 0 {
		fmt.Println("no tasks")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tPROJECT\tTYPE\tSTATUS\tMODEL\tCREATED\tPROMPT")
	for _, t := range tasks {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			shortID(t.ID), t.Project, t.Type, t.Status, t.Model,
			t.CreatedAt.Format(time.RFC3339), truncate(t.Prompt, 60))
	}
	return w.Flush()
}

func cmdStatus(st *store.Store, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: orq status <id>")
	}
	t, err := st.Get(args[0])
	if err != nil {
		return err
	}
	fmt.Printf("ID:        %s\n", t.ID)
	fmt.Printf("Project:   %s\n", t.Project)
	fmt.Printf("Type:      %s\n", t.Type)
	if t.RepoPath != "" {
		fmt.Printf("Repo:      %s\n", t.RepoPath)
	}
	fmt.Printf("Status:    %s\n", t.Status)
	if t.Model != "" {
		fmt.Printf("Model:     %s\n", t.Model)
	}
	if t.CostNote != "" {
		fmt.Printf("Cost:      %s\n", t.CostNote)
	}
	if t.SessionID != "" {
		fmt.Printf("Session:   %s\n", t.SessionID)
	}
	fmt.Printf("Created:   %s\n", t.CreatedAt.Format(time.RFC3339))
	fmt.Printf("Updated:   %s\n", t.UpdatedAt.Format(time.RFC3339))
	if t.LogPath != "" {
		fmt.Printf("Log:       %s\n", t.LogPath)
	}
	if t.Result != "" {
		fmt.Printf("Result:    %s\n", t.Result)
	}
	fmt.Printf("Prompt:\n  %s\n", t.Prompt)
	return nil
}

func cmdLog(st *store.Store, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: orq log <id>")
	}
	t, err := st.Get(args[0])
	if err != nil {
		return err
	}
	if t.LogPath == "" {
		return fmt.Errorf("task %s has no log yet", t.ID)
	}
	data, err := os.ReadFile(t.LogPath)
	if err != nil {
		return fmt.Errorf("read log: %w", err)
	}
	fmt.Print(string(data))
	return nil
}

func cmdSetStatus(st *store.Store, args []string, status store.TaskStatus) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: orq %s <id>", status)
	}
	t, err := st.Get(args[0])
	if err != nil {
		return err
	}
	return st.UpdateStatus(t.ID, status, "set manually via CLI", t.LogPath)
}

func cmdRun(st *store.Store, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: orq run <id>")
	}
	t, err := st.Get(args[0])
	if err != nil {
		return err
	}
	if t.Type != store.TypeCode {
		return fmt.Errorf("task %s is a %q task, not a code task; nothing to dispatch", t.ID, t.Type)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	return dispatcher.Run(ctx, st, t, logDir())
}

func shortID(id string) string {
	// UUIDv7 ids are time-ordered, so tasks created close together share an
	// 8-char prefix; show more of the id to keep entries visually distinct.
	if len(id) > 13 {
		return id[:13]
	}
	return id
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}
