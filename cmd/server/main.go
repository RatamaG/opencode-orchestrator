// Command server runs the local web dashboard for the task orchestrator.
// It reads and writes the same SQLite database the orq CLI uses.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"orq/internal/dispatcher"
	"orq/internal/store"
)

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

func addr() string {
	if a := os.Getenv("ORQ_ADDR"); a != "" {
		return a
	}
	return "127.0.0.1:8090"
}

var tmpl = template.Must(template.New("index").Funcs(template.FuncMap{
	"promptPreview":   promptPreview,
	"promptTruncated": promptTruncated,
	"durationLabel":   durationLabel,
	"charVariant":     charVariant,
}).Parse(indexHTML))

// promptPreviewMax is the most characters of a prompt shown inline on a
// task card before it gets truncated with "..." (the full text stays
// available in a collapsed <details> and in the title tooltip).
const promptPreviewMax = 140

func promptTruncated(s string) bool {
	return len([]rune(s)) > promptPreviewMax
}

// promptPreview returns s unchanged when short enough, otherwise the first
// ~promptPreviewMax characters cut at a word boundary (when there is one in
// the second half) with "..." appended.
func promptPreview(s string) string {
	r := []rune(s)
	if len(r) <= promptPreviewMax {
		return s
	}
	cut := string(r[:promptPreviewMax])
	if i := strings.LastIndex(cut, " "); i >= promptPreviewMax/2 {
		cut = cut[:i]
	}
	return strings.TrimSpace(cut) + "..."
}

type pageData struct {
	Tasks        []store.Task
	Projects     []string
	RunningCount int
	OfficeDesks  []officeDesk
}

// officeDesk is one desk of the "OFFICE NOW" mini scene. Variant is the
// character variant shown at the desk: for an occupied desk it is the
// occupying task's variant (see charVariant); for an empty desk it falls
// back to the desk index so the empty office keeps its usual look.
type officeDesk struct {
	Active  bool
	Variant int
	TaskID  string
}

// charVariant returns the deterministic character variant (0-4) for a task:
// FNV-1a (32-bit) over the task ID bytes, modulo 5, matching the five
// mini-char palettes (variant 0 has a beard, variant 1 wears glasses, and
// variant 2 has a mustache). The same index drives the large character on
// the task's own card and the mini character at the desk the task occupies
// while running, so a task always renders as the same person in both places.
// No state is stored.
func charVariant(id string) int {
	h := uint32(2166136261)
	for i := 0; i < len(id); i++ {
		h ^= uint32(id[i])
		h *= 16777619
	}
	return int(h % 5)
}

// preferredDesk returns the desk (0-4) a running task asks for, derived
// from its ID with a different hash than charVariant (djb2, modulo 5) so
// the preferred desk does not always coincide with the character variant.
func preferredDesk(id string) int {
	h := uint32(5381)
	for i := 0; i < len(id); i++ {
		h = h*33 + uint32(id[i])
	}
	h ^= h >> 16
	return int(h % 5)
}

// officeDesks builds the 5 desks of the mini office scene from all tasks.
// Each running task takes its preferredDesk; on collision it probes the
// following desks circularly for the first free one. Running tasks are
// processed in ID order so the assignment is stable across reloads, and
// at most five tasks (one per desk) are placed. Empty desks show the
// character variant matching their index, as before.
func officeDesks(tasks []store.Task) []officeDesk {
	desks := make([]officeDesk, 5)
	for i := range desks {
		desks[i] = officeDesk{Variant: i}
	}
	var running []store.Task
	for _, t := range tasks {
		if t.Status == store.StatusRunning {
			running = append(running, t)
		}
	}
	sort.Slice(running, func(i, j int) bool { return running[i].ID < running[j].ID })
	for _, t := range running {
		start := preferredDesk(t.ID)
		for k := 0; k < 5; k++ {
			idx := (start + k) % 5
			if !desks[idx].Active {
				desks[idx] = officeDesk{Active: true, Variant: charVariant(t.ID), TaskID: t.ID}
				break
			}
		}
	}
	return desks
}

// durationLabel renders how long a task has run (or ran), e.g.
// "▸ running for 2m 14s" or "▸ ran for 2m 14s". Queued tasks have not run
// yet, so they return "" and the template omits the line entirely. Running
// tasks measure from CreatedAt to now; finished ones use UpdatedAt-CreatedAt.
func durationLabel(t store.Task) string {
	if t.Status == store.StatusQueued {
		return ""
	}
	d := t.UpdatedAt.Sub(t.CreatedAt)
	if t.Status == store.StatusRunning {
		d = time.Since(t.CreatedAt)
	}
	if d < 0 {
		d = 0
	}
	if t.Status == store.StatusRunning {
		return "▸ running for " + formatDuration(d)
	}
	return "▸ ran for " + formatDuration(d)
}

func formatDuration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %ds", int(d/time.Minute), int(d%time.Minute/time.Second))
	default:
		return fmt.Sprintf("%dh %dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
	}
}

func main() {
	st, err := store.Open(dbPath())
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", handleIndex(st))
	mux.HandleFunc("POST /tasks/{id}/run", handleRun(st))
	mux.HandleFunc("POST /tasks/{id}/done", handleSetStatus(st, store.StatusDone))
	mux.HandleFunc("POST /tasks/{id}/fail", handleSetStatus(st, store.StatusFailed))
	mux.HandleFunc("GET /tasks/{id}/log", handleLog(st))

	a := addr()
	log.Printf("orq dashboard listening on http://%s\n", a)
	if err := http.ListenAndServe(a, mux); err != nil {
		log.Fatal(err)
	}
}

func handleIndex(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		project := r.URL.Query().Get("project")
		tasks, err := st.List(project)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		projects := distinctProjects(tasks)
		// Office occupancy is global, even when the grid is filtered.
		all, _ := st.List("")
		if project == "" {
			projects = distinctProjects(all)
		}
		running := 0
		for _, t := range all {
			if t.Status == store.StatusRunning {
				running++
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := tmpl.Execute(w, pageData{Tasks: tasks, Projects: projects, RunningCount: running, OfficeDesks: officeDesks(all)}); err != nil {
			log.Printf("template error: %v", err)
		}
	}
}

func distinctProjects(tasks []store.Task) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range tasks {
		if !seen[t.Project] {
			seen[t.Project] = true
			out = append(out, t.Project)
		}
	}
	return out
}

func handleRun(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		t, err := st.Get(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		if t.Type != store.TypeCode {
			http.Error(w, "not a code task", http.StatusBadRequest)
			return
		}
		// Dispatch asynchronously; the dashboard just kicks it off and the
		// task list will show "running" then "done"/"failed" on refresh.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			defer cancel()
			if err := dispatcher.Run(ctx, st, t, logDir()); err != nil {
				log.Printf("dispatch task %s failed: %v", t.ID, err)
			}
		}()
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

func handleSetStatus(st *store.Store, status store.TaskStatus) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		t, err := st.Get(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		if err := st.UpdateStatus(t.ID, status, "set manually via dashboard", t.LogPath); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

func handleLog(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		t, err := st.Get(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		if t.LogPath == "" {
			http.Error(w, "no log yet", http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("format") == "json" {
			data, err := os.ReadFile(t.LogPath)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"log": string(data)})
			return
		}
		http.ServeFile(w, r, t.LogPath)
	}
}

const indexHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>orq - Task Office</title>
<link rel="preconnect" href="https://fonts.googleapis.com">
<link rel="preconnect" href="https://fonts.gstatic.com" crossorigin>
<link href="https://fonts.googleapis.com/css2?family=Press+Start+2P&family=VT323&display=swap" rel="stylesheet">
<style>
  :root {
    --ink: #141726;
    --paper: #fff6d8;
    --shadow: #0b0e1c;
    --gb-light: #9bbc0f;
    --gb-mid: #8bac0f;
    --gb-dark: #306230;
    --gb-deep: #0f380f;
    --amber: #ffb703;
    --red: #e63946;
    --gray: #8d99ae;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    background: #20263f;
    color: var(--ink);
    font-family: "VT323", "Courier New", monospace;
    font-size: 20px;
    line-height: 1.3;
  }
  .wrap { max-width: 1180px; margin: 0 auto; padding: 22px 16px 44px; }

  .top {
    display: flex; flex-wrap: wrap; gap: 14px 22px; align-items: flex-end; justify-content: space-between;
    background: var(--gb-light); border: 4px solid var(--ink); box-shadow: 8px 8px 0 var(--shadow);
    padding: 18px 20px;
  }
  .top h1 {
    margin: 0; font-family: "Press Start 2P", monospace; font-size: clamp(15px, 2.6vw, 24px); line-height: 1.5;
    letter-spacing: 1px; text-transform: uppercase; white-space: nowrap;
  }
  .logo-orq { background: var(--ink); color: var(--gb-light); padding: 4px 8px; }
  .tagline { margin: 8px 0 0; font-size: 21px; color: var(--gb-deep); }
  .legend { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; font-family: "Press Start 2P", monospace; font-size: 8px; text-transform: uppercase; }
  .legend-item { display: inline-flex; align-items: center; gap: 6px; background: var(--paper); border: 3px solid var(--ink); padding: 6px 8px; }
  .dot { width: 10px; height: 10px; border: 2px solid var(--ink); display: inline-block; }
  .dot-queued { background: var(--gray); }
  .dot-running { background: var(--amber); }
  .dot-done { background: var(--gb-mid); }
  .dot-failed { background: var(--red); }

  .filters { display: flex; flex-wrap: wrap; gap: 8px; margin-top: 20px; align-items: center; }
  .chip {
    font-family: "Press Start 2P", monospace; font-size: 9px; text-transform: uppercase; text-decoration: none; color: var(--ink);
    background: var(--paper); border: 3px solid var(--ink); box-shadow: 3px 3px 0 var(--shadow); padding: 8px 10px;
  }
  .chip:hover { background: #ffe9a8; }
  .chip-all { background: var(--amber); }

  .btn {
    font-family: "Press Start 2P", monospace; font-size: 9px; line-height: 1.4; cursor: pointer;
    border: 3px solid var(--ink); box-shadow: 3px 3px 0 var(--shadow); padding: 8px 10px;
    background: var(--paper); color: var(--ink); text-decoration: none; display: inline-block;
  }
  .btn:hover { filter: brightness(1.06); }
  .btn:active { transform: translate(2px, 2px); box-shadow: 1px 1px 0 var(--shadow); }
  .btn:focus-visible, a:focus-visible, summary:focus-visible {
    outline: 3px dashed var(--amber); outline-offset: 2px;
  }
  .btn-run { background: var(--gb-mid); color: #fffbe8; }
  .btn-done { background: #cfe3a1; }
  .btn-fail { background: var(--red); color: #fff3f3; }
  .btn-log { background: #d6e4ff; }

  .mini-office {
    margin-top: 22px; background: #39415e; border: 4px solid var(--ink); box-shadow: 8px 8px 0 var(--shadow);
    padding: 12px 16px 14px;
  }
  .mini-office-head {
    display: flex; justify-content: space-between; align-items: center; gap: 10px;
    font-family: "Press Start 2P", monospace; font-size: 9px; text-transform: uppercase; color: var(--paper);
    margin-bottom: 12px;
  }
  .mini-office-count { background: #b9c4a8; color: var(--ink); border: 3px solid var(--ink); padding: 5px 7px; white-space: nowrap; }
  .mini-office-count--on { background: var(--amber); }
  .mini-desks {
    display: grid; grid-template-columns: repeat(5, 1fr); gap: 12px; align-items: end;
    padding-top: 10px; border-top: 3px solid rgba(255, 246, 216, 0.18);
  }
  .mini-desk { display: flex; flex-direction: column; align-items: center; min-width: 0; position: relative; }
  .mini-lamp { width: 9px; height: 9px; border: 2px solid var(--ink); background: #5b657f; margin-bottom: 5px; }
  .mini-desk.is-active .mini-lamp { background: var(--amber); }
  .mini-screen {
    display: block; width: min(88px, 100%); height: 40px; position: relative;
    background: #141726; border: 3px solid var(--ink);
  }
  .mini-desk.is-active .mini-screen {
    background: var(--gb-light); animation: screen-flicker 0.7s steps(2, end) infinite;
  }
  .mini-desk.is-active .mini-screen::after {
    content: "_"; position: absolute; right: 5px; bottom: 1px;
    font-family: "Press Start 2P", monospace; font-size: 8px; color: var(--gb-deep);
    animation: blink 0.5s steps(1, end) infinite;
  }
  .mini-stand { display: block; width: 14px; height: 6px; background: var(--ink); }
  .mini-deskbar { display: block; width: min(116px, 100%); height: 10px; background: #d99a55; border: 3px solid var(--ink); position: relative; z-index: 3; }
  /* Tiny seated coworker in front of each mini monitor: hair cap, head with
     eyes, and torso, sitting just behind the deskbar. Skin/hair/shirt vary
     per character via the numbered modifier classes (charVariant of the
     occupying task, or the desk index for empty desks). */
  .mini-char {
    --skin: #f2c38b; --hair: #3b2b23; --shirt: #2a9d8f;
    display: block; position: absolute; left: 50%; bottom: 8px; margin-left: -12px;
    width: 24px; height: 34px; z-index: 2;
  }
  .mini-desk.is-active .mini-char { animation: mini-bob 0.45s steps(2, end) infinite; }
  .mini-hair {
    position: absolute; top: 0; left: 50%; transform: translateX(-50%);
    width: 20px; height: 7px; background: var(--hair); border: 2px solid var(--ink); border-bottom: none; z-index: 3;
  }
  .mini-head {
    position: absolute; top: 5px; left: 50%; transform: translateX(-50%);
    width: 20px; height: 16px; background: var(--skin); border: 2px solid var(--ink); z-index: 2;
  }
  .mini-eye { position: absolute; top: 5px; width: 3px; height: 4px; background: var(--ink); }
  .mini-eye-l { left: 4px; } .mini-eye-r { right: 4px; }
  .mini-torso {
    position: absolute; top: 20px; left: 50%; transform: translateX(-50%);
    width: 24px; height: 14px; background: var(--shirt); border: 2px solid var(--ink); z-index: 1;
  }
  .mini-torso::before, .mini-torso::after {
    content: ""; position: absolute; top: 1px; width: 5px; height: 9px;
    background: var(--shirt); border: 2px solid var(--ink);
  }
  .mini-torso::before { left: -8px; transform: rotate(14deg); }
  .mini-torso::after { right: -8px; transform: rotate(-14deg); }
  .mini-char-0 { --skin: #f2c38b; --hair: #3b2b23; --shirt: #2a9d8f; }
  .mini-char-1 { --skin: #6f3f1d; --hair: #14100d; --shirt: #e9c46a; }
  .mini-char-2 { --skin: #ffd9b3; --hair: #b85c28; --shirt: #8e6cc8; }
  .mini-char-3 { --skin: #b07d4f; --hair: #1d1712; --shirt: #e76f51; }
  .mini-char-4 { --skin: #dcae7a; --hair: #2b2119; --shirt: #4361ee; }
  /* Facial accessories for specific variants: variant 0 (light skin) has a
     beard, variant 2 (light skin) has a mustache, and variant 1 (darkest
     skin) wears glasses. Skin, hair and shirt colors stay as defined above. */
  .mini-beard, .mini-mustache, .mini-glasses { display: none; position: absolute; z-index: 4; }
  .mini-char-0 .mini-beard {
    display: block; left: 50%; bottom: 1px; transform: translateX(-50%);
    width: 14px; height: 5px; background: var(--hair); border: 1px solid var(--ink);
    border-radius: 0 0 4px 4px;
  }
  .mini-char-2 .mini-mustache {
    display: block; top: 10px; left: 50%; transform: translateX(-50%);
    width: 9px; height: 2px; background: var(--ink); border-radius: 2px;
  }
  .mini-char-1 .mini-glasses {
    display: block; top: 4px; left: 2px; right: 2px; height: 7px;
    border: 2px solid var(--ink); border-radius: 2px; background: rgba(255, 246, 216, 0.16);
  }
  .mini-char-1 .mini-glasses::after {
    content: ""; position: absolute; top: 0; bottom: 0; left: 50%; width: 2px;
    transform: translateX(-50%); background: var(--ink);
  }

  .office { display: grid; grid-template-columns: repeat(auto-fill, minmax(272px, 1fr)); gap: 24px; margin-top: 26px; align-items: stretch; }
  .desk-card {
    --shirt: #8d99ae; --accent: var(--gray);
    /* Fixed height for every card, so cards never change size between
       statuses. Optional lines (model/cost/duration, result, repo) render
       only when present and group compactly; the single .card-filler
       before the actions absorbs any remaining height difference. */
    height: 740px;
    background: var(--paper); border: 4px solid var(--ink); box-shadow: 8px 8px 0 var(--shadow);
    display: flex; flex-direction: column; overflow: hidden;
  }
  .desk--running { --shirt: #2a9d8f; --accent: var(--amber); }
  .desk--done { --shirt: #f4b942; --accent: var(--gb-mid); }
  .desk--failed { --shirt: #b55242; --accent: var(--red); }

  .scene {
    position: relative; height: 182px; overflow: hidden; flex: none;
    background-color: #39415e; border-bottom: 4px solid var(--ink); border-top: 8px solid var(--accent);
  }
  .desk--running .scene { background-color: #23404d; }
  .desk--done .scene { background-color: #2e4a3a; }
  .desk--failed .scene { background-color: #4d2c35; }
  .scene::after {
    content: ""; position: absolute; left: 0; right: 0; bottom: 0; height: 34px; z-index: 1;
    background-color: #8a5a33; border-top: 4px solid #5d3a1e;
    background-image: repeating-linear-gradient(90deg, rgba(20, 16, 8, 0.28) 0 3px, transparent 3px 46px);
  }
  .poster { position: absolute; top: 14px; width: 24px; height: 30px; border: 3px solid var(--shadow); z-index: 1; }
  .poster::after { content: ""; position: absolute; inset: 6px; background: rgba(20, 23, 38, 0.35); }
  .poster-a { left: 14px; background: #ffd23f; }
  .poster-b { right: 14px; background: #ef476f; }

  .char { --skin: #f2c38b; --hair: #3b2b23; position: absolute; left: 35%; bottom: 24px; width: 64px; height: 120px; transform: translateX(-50%); z-index: 2; }
  .char-bob { position: relative; width: 64px; height: 120px; }
  /* Per-task character variants (same skin/hair palettes as .mini-char-0..4,
     set from charVariant(task ID) in the template). Facial accessories are
     added below without changing any skin, hair or shirt color. */
  .char-variant-0 { --skin: #f2c38b; --hair: #3b2b23; }
  .char-variant-1 { --skin: #6f3f1d; --hair: #14100d; }
  .char-variant-2 { --skin: #ffd9b3; --hair: #b85c28; }
  .char-variant-3 { --skin: #b07d4f; --hair: #1d1712; }
  .char-variant-4 { --skin: #dcae7a; --hair: #2b2119; }
  .beard, .mustache, .glasses { display: none; position: absolute; z-index: 4; }
  .char-variant-0 .beard {
    display: block; left: 3px; right: 3px; bottom: 1px; height: 15px;
  }
  .char-variant-0 .beard::before {
    content: ""; position: absolute; left: 50%; bottom: 0; transform: translateX(-50%);
    width: 26px; height: 5px; background: var(--hair); border: 2px solid var(--ink);
    border-radius: 0 0 9px 9px;
  }
  .char-variant-0 .beard::after {
    content: ""; position: absolute; left: 0; right: 0; top: 0; bottom: 4px;
    border-left: 5px solid var(--hair); border-right: 5px solid var(--hair);
    border-radius: 0 0 9px 9px;
  }
  .char-variant-2 .mustache {
    display: block; top: 24px; left: 50%; transform: translateX(-50%);
    width: 18px; height: 3px; background: var(--ink); border-radius: 3px;
  }
  .char-variant-1 .glasses {
    display: block; top: 13px; left: 5px; right: 5px; height: 12px;
    border: 2px solid var(--ink); border-radius: 2px; background: rgba(255, 246, 216, 0.16);
  }
  .char-variant-1 .glasses::after {
    content: ""; position: absolute; top: 0; bottom: 0; left: 50%; width: 2px;
    transform: translateX(-50%); background: var(--ink);
  }
  .hair { position: absolute; top: 0; left: 50%; transform: translateX(-50%); width: 42px; height: 14px; background: var(--hair, #3b2b23); border: 3px solid var(--ink); border-bottom: none; z-index: 3; }
  .head { position: absolute; top: 9px; left: 50%; transform: translateX(-50%); width: 42px; height: 38px; background: var(--skin, #f2c38b); border: 4px solid var(--ink); z-index: 2; }
  .eye { position: absolute; top: 15px; width: 6px; height: 8px; background: var(--ink); }
  .eye-l { left: 10px; } .eye-r { right: 10px; }
  .xeyes { display: none; position: absolute; top: 10px; left: 0; right: 0; text-align: center; font-family: "Press Start 2P", monospace; font-size: 11px; letter-spacing: 7px; color: var(--ink); }
  .cheek { position: absolute; top: 23px; width: 8px; height: 4px; background: #e88ca0; }
  .cheek-l { left: 4px; } .cheek-r { right: 4px; }
  .mouth { position: absolute; bottom: 6px; left: 50%; transform: translateX(-50%); width: 12px; height: 4px; background: var(--ink); }
  .torso { position: absolute; top: 48px; left: 50%; transform: translateX(-50%); width: 48px; height: 42px; background: var(--shirt); border: 4px solid var(--ink); z-index: 1; }
  .torso::after { content: ""; position: absolute; left: 6px; right: 6px; bottom: 7px; height: 5px; background: rgba(20, 23, 38, 0.22); }
  .collar { position: absolute; top: 0; left: 50%; transform: translateX(-50%); width: 18px; height: 8px; background: var(--paper); border-bottom: 3px solid var(--ink); }
  .arm { position: absolute; top: 3px; width: 13px; height: 31px; background: var(--shirt); border: 3px solid var(--ink); transform-origin: 50% 4px; z-index: 2; }
  .arm::after { content: ""; position: absolute; bottom: -9px; left: -2px; width: 11px; height: 9px; background: var(--skin, #f2c38b); border: 3px solid var(--ink); }
  .arm-l { left: -14px; transform: rotate(12deg); }
  .arm-r { right: -14px; transform: rotate(-12deg); }
  .leg { position: absolute; top: 88px; width: 15px; height: 28px; background: #2b3350; border: 3px solid var(--ink); }
  .leg-l { left: 12px; } .leg-r { right: 12px; }

  .speech {
    position: absolute; top: -13px; right: -36px; z-index: 5;
    font-family: "Press Start 2P", monospace; font-size: 9px; line-height: 1;
    background: #cfd6e4; border: 3px solid var(--ink); padding: 6px 7px;
  }
  .speech::after {
    content: ""; position: absolute; left: 5px; bottom: -8px; width: 8px; height: 8px;
    background: inherit; border-right: 3px solid var(--ink); border-bottom: 3px solid var(--ink); transform: rotate(45deg);
  }
  .desk--running .speech { background: #ffd23f; }
  .desk--done .speech { background: var(--gb-light); }
  .desk--failed .speech { background: #ffb3c1; }

  .desk--queued .char-bob { transform: translateY(3px) rotate(-2deg); }
  .desk--queued .eye { width: 9px; height: 3px; top: 19px; }
  .desk--queued .mouth { width: 10px; height: 3px; }

  .desk--running .char-bob { animation: bob 0.45s steps(2, end) infinite; }
  .desk--running .arm-l { animation: type-l 0.18s steps(1, end) infinite alternate; }
  .desk--running .arm-r { animation: type-r 0.18s steps(1, end) infinite alternate; }
  .desk--running .mouth { width: 8px; height: 6px; }
  .desk--running .eye { height: 9px; }

  .desk--done .char-bob { animation: celebrate 0.9s steps(2, end) infinite; }
  .desk--done .arm-l { transform: rotate(138deg); }
  .desk--done .arm-r { transform: rotate(-138deg); }
  .desk--done .eye { width: 10px; height: 6px; top: 14px; background: transparent; border-top: 4px solid var(--ink); border-radius: 10px 10px 0 0; }
  .desk--done .mouth { width: 16px; height: 9px; bottom: 4px; background: transparent; border-bottom: 4px solid var(--ink); border-radius: 0 0 12px 12px; }

  .desk--failed .char-bob { transform: translateY(8px) rotate(-5deg); }
  .desk--failed .eye, .desk--failed .cheek { display: none; }
  .desk--failed .xeyes { display: block; }
  .desk--failed .mouth { width: 14px; height: 8px; bottom: 3px; background: transparent; border-top: 4px solid var(--ink); border-radius: 12px 12px 0 0; }
  .desk--failed .arm-l { transform: rotate(4deg); }
  .desk--failed .arm-r { transform: rotate(-4deg); }

  .zzz { position: absolute; top: -8px; left: -26px; z-index: 5; font-family: "Press Start 2P", monospace; color: var(--paper); text-shadow: 2px 2px 0 var(--shadow); }
  .zzz b { position: absolute; font-weight: normal; animation: zzz-rise 2.4s ease-in-out infinite; opacity: 1; }
  .zzz b:nth-child(1) { font-size: 8px; animation-delay: -0.2s; transform: translateY(-3px); }
  .zzz b:nth-child(2) { font-size: 11px; animation-delay: -1s; left: 10px; top: -4px; transform: translate(-3px, -9px); }
  .zzz b:nth-child(3) { font-size: 14px; animation-delay: -1.8s; left: 22px; top: -8px; transform: translate(-5px, -14px); }

  .tear {
    position: absolute; top: 32px; left: 18px; width: 7px; height: 10px; z-index: 5;
    background: #7fd4ff; border: 2px solid var(--ink); animation: tear-drop 1.6s steps(3, end) -0.8s infinite;
  }

  .confetti { position: absolute; inset: 0; z-index: 6; pointer-events: none; }
  .confetti i { position: absolute; top: -14px; width: 7px; height: 11px; background: #ffd23f; animation: confetti-fall 2.6s linear infinite; }
  .confetti i:nth-child(1) { left: 12%; background: #ef476f; animation-delay: -0.3s; transform: translate(1px, 36px) rotate(50deg); }
  .confetti i:nth-child(2) { left: 28%; background: #ffd23f; animation-delay: -1.4s; transform: translate(4px, 104px) rotate(190deg); }
  .confetti i:nth-child(3) { left: 46%; background: #06d6a0; animation-delay: -2s; transform: translate(-2px, 150px) rotate(290deg); }
  .confetti i:nth-child(4) { left: 63%; background: #118ab2; animation-delay: -0.9s; transform: translate(3px, 68px) rotate(120deg); }
  .confetti i:nth-child(5) { left: 79%; background: #ef476f; animation-delay: -1.8s; transform: translate(-3px, 132px) rotate(230deg); }
  .confetti i:nth-child(6) { left: 91%; background: #ffd23f; animation-delay: -2.3s; transform: translate(0, 168px) rotate(330deg); }

  .desk-furniture { position: absolute; left: 0; right: 0; bottom: 0; height: 100px; z-index: 3; pointer-events: none; }
  .desk-top { position: absolute; bottom: 33px; left: 5%; right: 5%; height: 13px; background: #d99a55; border: 3px solid var(--ink); }
  .desk-front { position: absolute; bottom: 0; left: 9%; right: 9%; height: 34px; background: #a9713a; border: 3px solid var(--ink); border-top: none; }
  .drawer { position: absolute; top: 6px; width: 34%; height: 16px; border: 3px solid #6e4420; background: #bd8547; }
  .drawer::after { content: ""; position: absolute; top: 4px; left: 50%; transform: translateX(-50%); width: 12px; height: 4px; background: var(--ink); }
  .drawer-l { left: 8px; } .drawer-r { right: 8px; }
  .monitor { position: absolute; right: 6%; bottom: 42px; width: 80px; text-align: center; }
  .screen {
    display: block; background: var(--gb-light); border: 3px solid var(--ink); color: var(--gb-deep);
    font-family: "Press Start 2P", monospace; font-size: 9px; line-height: 1.5; padding: 8px 2px 7px; min-height: 34px;
  }
  .stand { display: block; width: 20px; height: 8px; background: var(--ink); margin: 0 auto; }
  .desk--running .screen { animation: screen-flicker 0.7s steps(2, end) infinite; }
  .desk--running .screen::after { content: "_"; animation: blink 0.5s steps(1, end) infinite; }
  .desk--done .screen { background: #ffe066; color: #5d4a00; }
  .desk--failed .screen { background: #ffb3b3; color: #8f1d2c; }
  .desk--queued .screen { background: #b9c4a8; }
  .keyboard {
    position: absolute; left: 27%; bottom: 40px; width: 66px; height: 12px;
    background-color: #ece5cf; border: 3px solid var(--ink);
    background-image: repeating-linear-gradient(90deg, rgba(20, 23, 38, 0.35) 0 5px, transparent 5px 11px);
  }
  .mug { position: absolute; left: 15%; bottom: 43px; width: 15px; height: 13px; background: #ffd23f; border: 3px solid var(--ink); }
  .mug::after { content: ""; position: absolute; right: -8px; top: 1px; width: 6px; height: 7px; border: 3px solid var(--ink); border-left: none; }
  .plant { position: absolute; left: 4%; bottom: 43px; width: 17px; height: 13px; background: #c1666b; border: 3px solid var(--ink); }
  .plant::before, .plant::after { content: ""; position: absolute; width: 11px; height: 11px; background: var(--gb-dark); border: 2px solid var(--ink); transform: rotate(45deg); }
  .plant::before { left: -5px; top: -13px; }
  .plant::after { right: -5px; top: -13px; }

  .desk-info { padding: 12px 16px 14px; display: flex; flex-direction: column; gap: 6px; flex: 1; overflow-y: auto; }
  .desk-info > * { flex: none; }
  .info-top { display: flex; gap: 8px; align-items: flex-start; justify-content: space-between; height: 32px; }
  .project { margin: 2px 0 0; flex: 1; min-width: 0; overflow: hidden; white-space: nowrap; text-overflow: ellipsis; font-family: "Press Start 2P", monospace; font-size: 11px; line-height: 1.6; text-transform: uppercase; }
  .status { flex: none; font-family: "Press Start 2P", monospace; font-size: 8px; text-transform: uppercase; border: 3px solid var(--ink); padding: 5px 7px; white-space: nowrap; }
  .status-queued { background: #dfe3ee; }
  .status-running { background: #ffe1a8; }
  .status-done { background: #cfe3a1; }
  .status-failed { background: #ffc9d1; }
  .meta { margin: 0; display: flex; flex-wrap: nowrap; gap: 6px; align-items: center; font-size: 18px; height: 24px; overflow: hidden; }
  .type { font-family: "Press Start 2P", monospace; font-size: 8px; text-transform: uppercase; border: 2px solid var(--ink); padding: 4px 6px; }
  .type-code { background: #b7e4c7; }
  .type-note { background: #f1e3ac; }
  .id { color: #6b6450; }
  .prompt {
    margin: 0; font-size: 20px; line-height: 1.3; height: 78px; overflow: hidden;
    display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 3; line-clamp: 3;
    white-space: pre-wrap; word-break: break-word;
  }
  .prompt-slot { height: 22px; }
  .prompt-slot:has(.prompt-full[open]) { height: auto; }
  .prompt-full { margin: 0; }
  .prompt-full summary {
    font-family: "Press Start 2P", monospace; font-size: 8px; text-transform: uppercase;
    cursor: pointer; color: var(--gb-dark); padding: 2px 0;
  }
  .prompt-full-text {
    margin: 6px 0 0; max-height: 120px; overflow: auto; white-space: pre-wrap; word-break: break-word; font-size: 18px;
    background: #fffdf2; border: 2px dashed var(--ink); padding: 5px 8px;
  }
  .repo { margin: 0; font-size: 18px; line-height: 1.3; height: 24px; color: #7a5514; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
  .result {
    margin: 0; font-size: 18px; line-height: 1.25; height: 58px; overflow: hidden;
    display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 2; line-clamp: 2;
    background: #fffdf2; border: 2px dashed var(--ink); padding: 5px 8px; word-break: break-word;
  }
  /* Optional meta lines (times is always present; model/cost/duration only
     when they have a value) group compactly with no reserved blank heights,
     so statuses with fewer lines leave no gaps in the middle of the card. */
  .task-meta-bottom { margin-top: 0; display: flex; flex-direction: column; gap: 2px; }
  .times { margin: 0; font-size: 17px; color: #5d5744; line-height: 1.3; }
  .model {
    margin: 0; font-size: 18px; line-height: 1.2; color: var(--ink); overflow: hidden;
    display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 2; line-clamp: 2; word-break: break-all;
  }
  .cost {
    margin: 0; font-size: 17px; line-height: 1.2; color: #5d5744; overflow: hidden;
    display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 2; line-clamp: 2; word-break: break-word;
  }
  .duration { margin: 0; font-size: 17px; line-height: 1.25; color: #5d5744; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
  /* Single flexible filler: absorbs any height difference between cards
     (e.g. a running card without model/cost lines) and pushes the actions
     to the bottom, keeping every card exactly the same height. */
  .desk-info > .card-filler { flex: 1 1 auto; min-height: 0; }
  .actions { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; border-top: 3px dashed #cfc294; padding-top: 12px; }
  .actions form { display: inline; margin: 0; }
  .actions .btn { font-size: 8px; padding: 7px 8px; }

  .empty-office {
    grid-column: 1 / -1; background: var(--paper); border: 4px dashed var(--ink);
    box-shadow: 8px 8px 0 var(--shadow); padding: 28px 20px; text-align: center;
  }
  .empty-office h2 { margin: 0 0 10px; font-family: "Press Start 2P", monospace; font-size: 13px; text-transform: uppercase; }
  .empty-office p { margin: 0; font-size: 21px; }
  footer { margin-top: 30px; text-align: center; color: #aab3d6; font-size: 18px; }

  @keyframes bob {
    0%, 100% { transform: translateY(0); }
    50% { transform: translateY(-5px); }
  }
  @keyframes mini-bob {
    0%, 100% { transform: translateY(0); }
    50% { transform: translateY(-2px); }
  }
  @keyframes celebrate {
    0%, 100% { transform: translateY(0); }
    35% { transform: translateY(-16px); }
    55% { transform: translateY(0); }
    75% { transform: translateY(-9px); }
  }
  @keyframes type-l {
    from { transform: rotate(-32deg) translateY(0); }
    to { transform: rotate(-32deg) translateY(-5px); }
  }
  @keyframes type-r {
    from { transform: rotate(32deg) translateY(-5px); }
    to { transform: rotate(32deg) translateY(0); }
  }
  @keyframes zzz-rise {
    0% { transform: translateY(4px); opacity: 0; }
    25% { opacity: 1; }
    100% { transform: translate(-6px, -16px); opacity: 0; }
  }
  @keyframes tear-drop {
    0% { transform: translateY(0); opacity: 0; }
    30% { opacity: 1; }
    100% { transform: translateY(22px); opacity: 0; }
  }
  @keyframes confetti-fall {
    0% { transform: translate(0, 0) rotate(0deg); opacity: 1; }
    50% { transform: translate(5px, 96px) rotate(180deg); opacity: 1; }
    100% { transform: translate(-4px, 192px) rotate(360deg); opacity: 0.2; }
  }
  @keyframes screen-flicker {
    0%, 100% { filter: brightness(1); }
    50% { filter: brightness(1.18); }
  }
  @keyframes blink {
    0%, 49% { opacity: 1; }
    50%, 100% { opacity: 0; }
  }
  @media (prefers-reduced-motion: reduce) {
    *, *::before, *::after { animation: none !important; transition: none !important; }
  }
</style>
</head>
<body>
<div class="wrap">
<header class="top">
  <div>
    <h1><span class="logo-orq">orq</span> Task Office</h1>
    <p class="tagline">task orchestrator — one desk, one agent, one tiny coworker per task</p>
  </div>
  <div class="legend" aria-label="Status legend">
    <span class="legend-item"><i class="dot dot-queued"></i>queued</span>
    <span class="legend-item"><i class="dot dot-running"></i>running</span>
    <span class="legend-item"><i class="dot dot-done"></i>done</span>
    <span class="legend-item"><i class="dot dot-failed"></i>failed</span>
  </div>
</header>

<nav class="filters" aria-label="Filter tasks by project">
  <a class="chip chip-all" href="/">All desks</a>
  {{range .Projects}}<a class="chip" href="/?project={{.}}">{{.}}</a>{{end}}
</nav>

<section class="mini-office" aria-label="Office occupancy: {{.RunningCount}} running">
  <div class="mini-office-head">
    <span>office now</span>
    <span class="mini-office-count{{if .RunningCount}} mini-office-count--on{{end}}">{{.RunningCount}} running</span>
  </div>
  <div class="mini-desks" aria-hidden="true">
    {{range $i, $desk := .OfficeDesks}}<span class="mini-desk{{if $desk.Active}} is-active{{end}}" data-desk="{{$i}}"{{if $desk.TaskID}} data-task-id="{{$desk.TaskID}}"{{end}}><span class="mini-lamp"></span><span class="mini-screen"></span><span class="mini-char mini-char-{{$desk.Variant}}" data-variant="{{$desk.Variant}}"><span class="mini-hair"></span><span class="mini-head"><span class="mini-eye mini-eye-l"></span><span class="mini-eye mini-eye-r"></span><span class="mini-beard"></span><span class="mini-mustache"></span><span class="mini-glasses"></span></span><span class="mini-torso"></span></span><span class="mini-stand"></span><span class="mini-deskbar"></span></span>{{end}}
  </div>
</section>

<main class="office">
{{range .Tasks}}
<article class="desk-card desk--{{.Status}}">
  <div class="scene" aria-hidden="true">
    <span class="poster poster-a"></span>
    <span class="poster poster-b"></span>
    {{if eq .Status "done"}}<span class="confetti"><i></i><i></i><i></i><i></i><i></i><i></i></span>{{end}}
    <div class="char char-variant-{{charVariant .ID}}" data-variant="{{charVariant .ID}}" data-task-id="{{.ID}}">
      {{if eq .Status "queued"}}<span class="zzz"><b>Z</b><b>z</b><b>z</b></span>{{end}}
      <div class="char-bob">
        <span class="hair"></span>
        <span class="head">
          <span class="eye eye-l"></span><span class="eye eye-r"></span>
          <span class="xeyes">× ×</span>
          <span class="cheek cheek-l"></span><span class="cheek cheek-r"></span>
          <span class="beard"></span><span class="mustache"></span><span class="glasses"></span>
          <span class="mouth"></span>
        </span>
        <span class="torso"><span class="collar"></span><span class="arm arm-l"></span><span class="arm arm-r"></span></span>
        <span class="leg leg-l"></span><span class="leg leg-r"></span>
      </div>
      {{if eq .Status "failed"}}<span class="tear"></span>{{end}}
      <span class="speech">{{if eq .Status "queued"}}Zz{{else if eq .Status "running"}}&lt;/&gt;{{else if eq .Status "done"}}✓{{else if eq .Status "failed"}}✕{{else}}{{.Status}}{{end}}</span>
    </div>
    <div class="desk-furniture">
      <span class="plant"></span>
      <span class="mug"></span>
      <span class="keyboard"></span>
      <div class="monitor"><span class="screen">{{if eq .Status "queued"}}WAIT{{else if eq .Status "running"}}&lt;/&gt;{{else if eq .Status "done"}}OK!{{else if eq .Status "failed"}}ERR{{else}}{{.Status}}{{end}}</span><span class="stand"></span></div>
      <div class="desk-top"></div>
      <div class="desk-front"><span class="drawer drawer-l"></span><span class="drawer drawer-r"></span></div>
    </div>
  </div>
  <div class="desk-info">
    <div class="info-top">
      <h2 class="project" title="{{.Project}}">{{.Project}}</h2>
      <span class="status status-{{.Status}}">{{.Status}}</span>
    </div>
    <p class="meta"><span class="type type-{{.Type}}">{{.Type}}</span><span class="id">#{{printf "%.12s" .ID}}</span></p>
    {{if promptTruncated .Prompt}}
    <p class="prompt" title="{{.Prompt}}">{{promptPreview .Prompt}}</p>
    <div class="prompt-slot"><details class="prompt-full">
      <summary>View full prompt</summary>
      <p class="prompt-full-text">{{.Prompt}}</p>
    </details></div>
    {{else}}
    <p class="prompt" title="{{.Prompt}}">{{.Prompt}}</p>
    {{end}}
    {{if .RepoPath}}<p class="repo" title="{{.RepoPath}}">▸ {{.RepoPath}}</p>{{end}}
    {{if .Result}}<p class="result" title="{{.Result}}">{{.Result}}</p>{{end}}
    <div class="task-meta-bottom">
      <p class="times">created {{.CreatedAt.Format "2006-01-02 15:04"}}<br>updated {{.UpdatedAt.Format "2006-01-02 15:04"}}</p>
      {{if .Model}}<p class="model" title="{{.Model}}">▸ Model: {{.Model}}</p>{{end}}
      {{if .CostNote}}<p class="cost" title="{{.CostNote}}">▸ {{.CostNote}}</p>{{end}}
      {{$dur := durationLabel .}}{{if $dur}}<p class="duration">{{$dur}}</p>{{end}}
    </div>
    <div class="card-filler" aria-hidden="true"></div>
    <div class="actions">
      {{if eq .Type "code"}}
        {{if eq .Status "queued"}}
        <form class="inline" method="post" action="/tasks/{{.ID}}/run"><button class="btn btn-run" type="submit">Run</button></form>
        {{end}}
        {{if .LogPath}}<a class="btn btn-log" href="/tasks/{{.ID}}/log" target="_blank" rel="noopener">log</a>{{end}}
      {{end}}
      {{if or (eq .Status "queued") (eq .Status "running")}}
      <form class="inline" method="post" action="/tasks/{{.ID}}/done"><button class="btn btn-done" type="submit">Mark done</button></form>
      <form class="inline" method="post" action="/tasks/{{.ID}}/fail"><button class="btn btn-fail" type="submit">Mark failed</button></form>
      {{end}}
    </div>
  </div>
</article>
{{else}}
<div class="empty-office">
  <h2>No tasks yet</h2>
  <p>The office is empty. Add your first task with <code>orq add</code> and a tiny coworker will move in.</p>
</div>
{{end}}
</main>

<footer>orq task office · refresh to check on your agents</footer>
</div>
</body>
</html>
`
