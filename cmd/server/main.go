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
	"net/url"
	"os"
	"sort"
	"strconv"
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
	"charVariantName": charVariantName,
	"usd":             formatUSD,
	"tokens":          formatTokens,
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
	FragmentURL  string // /fragment plus the current filter, for HTMX polling
	RunningCount int
	OfficeDesks  []officeDesk
	BenchSlots   []benchSlot // fixed 6-slot "available" bench beside the desks
	Usage        usageSummary
}

// modelUsage is the aggregated consumption for one model across all finished
// runs that recorded numeric usage.
type modelUsage struct {
	Model     string
	Tasks     int
	TokensIn  int64
	TokensOut int64
	CostUSD   float64
}

// usageSummary is the global consumption card: totals over all tasks plus a
// per-model breakdown sorted by cost (then total tokens).
type usageSummary struct {
	Tasks     int
	TokensIn  int64
	TokensOut int64
	CostUSD   float64
	Models    []modelUsage
	HasData   bool
}

// buildUsageSummary sums the structured numeric fields stored on finished
// tasks. Tasks without a CostNote never ran (queued/running) and are skipped.
// Legacy rows that only have the human-readable CostNote but no numeric
// fields (all zero) are also skipped: their cost is not counted.
func buildUsageSummary(tasks []store.Task) usageSummary {
	byModel := map[string]*modelUsage{}
	var s usageSummary
	for _, t := range tasks {
		if t.CostNote == "" {
			continue
		}
		if t.CostUSD == 0 && t.TokensIn == 0 && t.TokensOut == 0 {
			continue
		}
		model := t.Model
		if model == "" {
			model = "unknown"
		}
		u := byModel[model]
		if u == nil {
			u = &modelUsage{Model: model}
			byModel[model] = u
		}
		u.Tasks++
		u.TokensIn += t.TokensIn
		u.TokensOut += t.TokensOut
		u.CostUSD += t.CostUSD
		s.Tasks++
		s.TokensIn += t.TokensIn
		s.TokensOut += t.TokensOut
		s.CostUSD += t.CostUSD
	}
	for _, u := range byModel {
		s.Models = append(s.Models, *u)
	}
	sort.Slice(s.Models, func(i, j int) bool {
		a, b := s.Models[i], s.Models[j]
		if a.CostUSD != b.CostUSD {
			return a.CostUSD > b.CostUSD
		}
		at, bt := a.TokensIn+a.TokensOut, b.TokensIn+b.TokensOut
		if at != bt {
			return at > bt
		}
		return a.Model < b.Model
	})
	s.HasData = s.Tasks > 0
	return s
}

// formatUSD renders a USD amount compactly (up to 6 decimals, trailing zeros
// trimmed), matching the per-task cost note's format.
func formatUSD(cost float64) string {
	s := strings.TrimRight(strings.TrimRight(strconv.FormatFloat(cost, 'f', 6, 64), "0"), ".")
	if s == "" || s == "-0" {
		s = "0"
	}
	return "$" + s
}

// formatTokens renders an integer token count with comma separators.
func formatTokens(n int64) string {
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

// officeDesk is one desk of the simplified "OFFICE NOW" scene: a monitor and,
// when occupied, the mini coworker seen from behind (variant shared with the
// task's own card via charVariant). Active means a running task. A failed
// task does not keep a desk — only active work sits at a desk; everyone else
// (idle or failed) shows up as available on the bench instead. An idle desk
// draws no character; see officeBench for where that character's variant
// shows up instead.
type officeDesk struct {
	Active  bool
	Variant int
	TaskID  string
	Project string
}

// benchSlot is one of the six fixed "available" slots beside the desks.
// Taken means the variant is currently occupying a desk (running), so the
// bench renders that slot empty instead of drawing the character.
type benchSlot struct {
	Variant int
	Taken   bool
}

// charVariant returns the deterministic character variant (0-5) for a task:
// FNV-1a (32-bit) over the task ID bytes, modulo 6, matching the six FireRed
// favorites used as the team roster: 0 Charizard, 1 Zapdos, 2 Jolteon,
// 3 Mewtwo, 4 Suicune, 5 Deoxys. The same index drives the large character
// on the task's own card, the mini character at the desk the task occupies
// while running, and the fixed bench slot, so a task always renders as the
// same Pokémon in every place. No state is stored.
func charVariant(id string) int {
	h := uint32(2166136261)
	for i := 0; i < len(id); i++ {
		h ^= uint32(id[i])
		h *= 16777619
	}
	return int(h % 6)
}

// charVariantName returns the roster name for a character variant, used for
// hover tooltips so each hand-drawn character is identifiable. Out-of-range
// values fall back to an empty string.
func charVariantName(v int) string {
	switch v {
	case 0:
		return "Charizard"
	case 1:
		return "Zapdos"
	case 2:
		return "Jolteon"
	case 3:
		return "Mewtwo"
	case 4:
		return "Suicune"
	case 5:
		return "Deoxys"
	}
	return ""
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

// officeDesks builds the 5 desks of the office scene from all tasks. Only
// running tasks occupy a desk — a failed task does not keep its seat, it
// goes back to being available on the bench like any other idle agent. Each
// running task takes its preferredDesk; on collision it probes the following
// desks circularly for the first free one. Running tasks are processed in ID
// order so the assignment is stable across reloads. At most five tasks (one
// per desk) are placed.
func officeDesks(tasks []store.Task) []officeDesk {
	desks := make([]officeDesk, 5)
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
			if desks[idx].TaskID == "" {
				desks[idx] = officeDesk{
					Active:  true,
					Variant: charVariant(t.ID),
					TaskID:  t.ID,
					Project: t.Project,
				}
				break
			}
		}
	}
	return desks
}

// officeBench computes the six fixed "available" slots beside the desks, one
// per roster Pokémon. A variant is busy when some desk is occupied (running)
// by a task that hashes to it via charVariant; a busy variant's bench slot
// renders empty instead of drawing the character, so the bench visibly
// empties as work gets picked up. The six slots map 1:1 to variants 0-5.
func officeBench(desks []officeDesk) []benchSlot {
	var busy [6]bool
	for _, d := range desks {
		if d.Active {
			busy[d.Variant] = true
		}
	}
	slots := make([]benchSlot, 6)
	for i := range slots {
		slots[i] = benchSlot{Variant: i, Taken: busy[i]}
	}
	return slots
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
	mux.HandleFunc("GET /fragment", handleFragment(st))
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

// loadPageData gathers everything the dashboard (and its polled fragment)
// needs. Office occupancy and usage are global even when the task grid is
// filtered by project.
func loadPageData(st *store.Store, project string) (pageData, error) {
	tasks, err := st.List(project)
	if err != nil {
		return pageData{}, err
	}
	projects := distinctProjects(tasks)
	all, err := st.List("")
	if err != nil {
		return pageData{}, err
	}
	if project == "" {
		projects = distinctProjects(all)
	}
	running := 0
	for _, t := range all {
		if t.Status == store.StatusRunning {
			running++
		}
	}
	fragmentURL := "/fragment"
	if project != "" {
		fragmentURL += "?project=" + url.QueryEscape(project)
	}
	desks := officeDesks(all)
	return pageData{
		Tasks:        tasks,
		Projects:     projects,
		FragmentURL:  fragmentURL,
		RunningCount: running,
		OfficeDesks:  desks,
		BenchSlots:   officeBench(desks),
		Usage:        buildUsageSummary(all),
	}, nil
}

func handleIndex(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := loadPageData(st, r.URL.Query().Get("project"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := tmpl.Execute(w, data); err != nil {
			log.Printf("template error: %v", err)
		}
	}
}

// handleFragment serves only the dynamic dashboard block (usage summary,
// OFFICE NOW scene, and task grid). HTMX polls it and swaps it in place, so
// the header, filters, page scroll, and the rest of the page stay untouched.
func handleFragment(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := loadPageData(st, r.URL.Query().Get("project"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := tmpl.ExecuteTemplate(w, "live", data); err != nil {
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
<title>orq - ERRETE Office</title>
<link rel="preconnect" href="https://fonts.googleapis.com">
<link rel="preconnect" href="https://fonts.gstatic.com" crossorigin>
<link href="https://fonts.googleapis.com/css2?family=Press+Start+2P&family=VT323&display=swap" rel="stylesheet">
<script src="https://unpkg.com/htmx.org@2.0.4/dist/htmx.min.js" defer></script>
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

  .usage {
    margin-top: 22px; background: var(--paper); border: 4px solid var(--ink); box-shadow: 8px 8px 0 var(--shadow);
    padding: 14px 16px 16px;
  }
  .usage-head {
    display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 10px;
    margin-bottom: 12px; font-family: "Press Start 2P", monospace; font-size: 9px; text-transform: uppercase;
  }
  .usage-title { background: var(--ink); color: var(--gb-light); padding: 6px 8px; }
  .usage-count { background: #b9c4a8; border: 3px solid var(--ink); padding: 5px 7px; white-space: nowrap; }
  .usage-totals { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 12px; }
  .usage-stat {
    background: #fffdf2; border: 3px solid var(--ink); box-shadow: 3px 3px 0 var(--shadow);
    padding: 9px 11px; min-width: 0;
  }
  .usage-stat-label {
    display: block; font-family: "Press Start 2P", monospace; font-size: 8px; text-transform: uppercase; color: #5d5744;
  }
  .usage-stat-value {
    display: block; margin-top: 8px; font-family: "Press Start 2P", monospace;
    font-size: clamp(12px, 1.8vw, 18px); color: var(--gb-deep); word-break: break-word;
  }
  .usage-table-wrap { margin-top: 14px; overflow-x: auto; }
  .usage-table { width: 100%; border-collapse: collapse; font-size: 18px; }
  .usage-table th {
    font-family: "Press Start 2P", monospace; font-size: 8px; text-transform: uppercase; text-align: right;
    padding: 7px 8px; border-bottom: 3px solid var(--ink); color: var(--gb-deep); white-space: nowrap;
  }
  .usage-table td { padding: 7px 8px; border-bottom: 2px dashed #cfc294; text-align: right; white-space: nowrap; }
  .usage-table th:first-child, .usage-table td:first-child { text-align: left; }
  .usage-table tr:last-child td { border-bottom: none; }
  .usage-model {
    font-family: "Press Start 2P", monospace; font-size: 8px;
    max-width: 360px; overflow: hidden; text-overflow: ellipsis;
  }
  .usage-empty {
    margin: 0; padding: 14px 12px; border: 3px dashed var(--ink); background: #fffdf2;
    text-align: center; font-size: 21px; color: var(--gb-deep);
  }
  @media (max-width: 640px) {
    .usage-totals { grid-template-columns: 1fr; }
  }

  .mini-office {
    margin-top: 22px; background: var(--paper); border: 4px solid var(--ink); box-shadow: 8px 8px 0 var(--shadow);
    padding: 12px 16px 16px;
  }
  .mini-office-head {
    display: flex; justify-content: space-between; align-items: center; gap: 10px;
    font-family: "Press Start 2P", monospace; font-size: 9px; text-transform: uppercase; color: var(--ink);
    margin-bottom: 12px;
  }
  .mini-office-count { background: #b9c4a8; color: var(--ink); border: 3px solid var(--ink); padding: 5px 7px; white-space: nowrap; }
  .mini-office-count--on { background: var(--amber); }

  /* OFFICE NOW: a compact scene using the same pixel style as the task
     cards below (Game Boy palette, hard pixel borders, "Press Start 2P").
     Five desk slots show a monitor and, when occupied, the mini roster
     Pokémon seen from behind (same mini-char-N palette as the task's own
     card via charVariant). A fixed six-slot "available" bench sits beside
     the desks, one slot per Pokémon: a slot renders its character when that
     variant is idle, and an empty dashed outline when it is occupying a
     desk. No walls, furniture or decor — just the desks and the bench. */
  .office-scene {
    display: grid; grid-template-columns: 1fr 170px; gap: 18px;
    max-width: 880px; margin: 0 auto;
  }
  .office-floor { display: grid; grid-template-columns: repeat(5, 1fr); gap: 14px 10px; }
  .office-desk { display: flex; flex-direction: column; align-items: center; gap: 6px; }
  .office-slot {
    position: relative; width: 100%; aspect-ratio: 1 / 1.05; min-height: 78px;
    background: #2b3350; border: 3px solid var(--ink);
    display: flex; align-items: flex-end; justify-content: center;
  }
  .office-slot.is-active { background: #23404d; box-shadow: inset 0 0 0 3px rgba(255, 183, 3, 0.35); }
  .office-slot.is-idle { opacity: 0.55; }
  .office-monitor { position: absolute; top: 8px; left: 50%; transform: translateX(-50%); width: 32px; z-index: 1; }
  .office-screen { display: block; height: 17px; background: var(--ink); border: 2px solid var(--shadow); }
  .office-slot.is-active .office-screen { background: var(--gb-light); animation: screen-flicker 0.7s steps(2, end) infinite; }
  .office-stand { display: block; width: 8px; height: 4px; background: var(--shadow); margin: 0 auto; }
  .office-slot .mini-char { bottom: 4px; z-index: 2; }
  .office-slot.is-active .mini-char { animation: mini-bob 0.45s steps(2, end) infinite; }
  .office-desk-label {
    font-family: "Press Start 2P", monospace; font-size: 7px; line-height: 1.6;
    text-align: center; color: var(--ink); text-transform: uppercase;
  }
  .office-desk-label b { display: block; color: var(--gb-deep); }

  .office-bench { border-left: 3px dashed var(--ink); padding-left: 14px; }
  .office-bench h3 {
    font-family: "Press Start 2P", monospace; font-size: 8px; margin: 0 0 10px;
    color: var(--ink); text-transform: uppercase;
  }
  .office-bench-grid { display: grid; grid-template-columns: repeat(2, 1fr); gap: 10px; }
  .office-bench-slot {
    position: relative; width: 100%; aspect-ratio: 1 / 1.05; min-height: 46px;
    background: #39415e; border: 2px solid var(--ink);
    display: flex; align-items: flex-end; justify-content: center;
  }
  .office-bench-slot.is-taken { background: transparent; border: 2px dashed var(--ink); opacity: 0.4; }
  .office-bench-slot .mini-char { bottom: 2px; transform: scale(0.82); z-index: 2; }

  /* Tiny seated roster Pokémon seen from behind: head/hair and torso.
     Skin/hair/shirt vary per Pokémon via the numbered modifier classes
     (charVariant of the occupying task, or the bench slot index). No facial
     features are drawn here because the character faces the monitor. The
     same palettes (mini-char-0..5) are shared with the large card character,
     and the six bench slots map to these same six indices 1:1. */
  .mini-char {
    --skin: #f2913d; --hair: #c0561f; --shirt: #e97a2c;
    display: block; position: absolute; left: 50%; bottom: 8px; margin-left: -12px;
    width: 24px; height: 34px; z-index: 2;
  }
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
  /* Roster palettes, in the fixed order used by charVariant:
     0 Charizard, 1 Zapdos, 2 Jolteon, 3 Mewtwo, 4 Suicune, 5 Deoxys.
     Each variant also adds one small silhouette cue on the hair. */
  .mini-char-0 { --skin: #f2913d; --hair: #c0561f; --shirt: #e97a2c; }
  .mini-char-1 { --skin: #f7d63a; --hair: #232323; --shirt: #f2c81a; }
  .mini-char-2 { --skin: #f5cf45; --hair: #d9a520; --shirt: #e8bc2d; }
  .mini-char-3 { --skin: #c9b8df; --hair: #6a5a8b; --shirt: #b3a2cd; }
  .mini-char-4 { --skin: #cfe9f5; --hair: #7fc4e6; --shirt: #e7f4fb; }
  .mini-char-5 { --skin: #8b74c9; --hair: #392a5c; --shirt: #6f57a8; }
  .mini-char-0 .mini-hair::before,
  .mini-char-0 .mini-hair::after {
    content: ""; position: absolute; bottom: 100%; width: 5px; height: 5px;
    background: #f6d7a8; border: 2px solid var(--ink); border-bottom: none;
  }
  .mini-char-0 .mini-hair::before { left: 2px; }
  .mini-char-0 .mini-hair::after { right: 2px; }
  .mini-char-1 .mini-hair::before {
    content: ""; position: absolute; left: 50%; bottom: 100%; transform: translateX(-50%);
    width: 7px; height: 10px; background: var(--skin); border: 2px solid var(--ink); border-bottom: none;
    box-shadow: -7px 3px 0 -1px var(--skin), -7px 3px 0 1px var(--ink), 7px 3px 0 -1px var(--skin), 7px 3px 0 1px var(--ink);
  }
  .mini-char-2 .mini-hair::before,
  .mini-char-2 .mini-hair::after {
    content: ""; position: absolute; bottom: 100%; width: 6px; height: 10px;
    background: var(--hair); border: 2px solid var(--ink); border-bottom: none;
  }
  .mini-char-2 .mini-hair::before { left: 1px; transform: skewX(-16deg); box-shadow: 7px -2px 0 -1px var(--hair), 7px -2px 0 1px var(--ink); }
  .mini-char-2 .mini-hair::after { right: 1px; transform: skewX(16deg); }
  .mini-char-3 .mini-hair { width: 18px; }
  .mini-char-3 .mini-hair::before,
  .mini-char-3 .mini-hair::after {
    content: ""; position: absolute; top: -5px; width: 5px; height: 6px;
    background: var(--hair); border: 2px solid var(--ink); border-bottom: none;
  }
  .mini-char-3 .mini-hair::before { left: 1px; transform: skewX(10deg); }
  .mini-char-3 .mini-hair::after { right: 1px; transform: skewX(-10deg); }
  .mini-char-4 .mini-hair { width: 24px; }
  .mini-char-4 .mini-hair::before,
  .mini-char-4 .mini-hair::after {
    content: ""; position: absolute; bottom: 100%; width: 9px; height: 7px;
    background: var(--hair); border: 2px solid var(--ink); border-bottom: none;
    border-radius: 5px 5px 0 0;
  }
  .mini-char-4 .mini-hair::before { left: -2px; }
  .mini-char-4 .mini-hair::after { right: -2px; }
  .mini-char-5 .mini-hair { width: 18px; }
  .mini-char-5 .mini-hair::before,
  .mini-char-5 .mini-hair::after {
    content: ""; position: absolute; bottom: 100%; width: 6px; height: 6px;
    background: var(--hair); border: 2px solid var(--ink);
    transform: rotate(45deg);
  }
  .mini-char-5 .mini-hair::before { left: 1px; }
  .mini-char-5 .mini-hair::after { right: 1px; }

  @media (max-width: 680px) {
    .office-scene { grid-template-columns: 1fr; }
    .office-floor { grid-template-columns: repeat(3, 1fr); }
    .office-bench { border-left: none; border-top: 3px dashed var(--ink); padding-left: 0; padding-top: 14px; margin-top: 14px; }
    .office-bench-grid { grid-template-columns: repeat(3, 1fr); }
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
  /* Per-task roster variants (same six palettes and fixed order as
     .mini-char-0..5, set from charVariant(task ID) in the template):
     0 Charizard, 1 Zapdos, 2 Jolteon, 3 Mewtwo, 4 Suicune, 5 Deoxys.
     Each variant sets skin/hair/body colors and repurposes the beard,
     mustache and glasses spans as small Pokémon-appropriate accents. */
  .char-variant-0 { --skin: #f2913d; --hair: #c0561f; --shirt: #e97a2c; }
  .char-variant-1 { --skin: #f7d63a; --hair: #232323; --shirt: #f2c81a; }
  .char-variant-2 { --skin: #f5cf45; --hair: #d9a520; --shirt: #e8bc2d; }
  .char-variant-3 { --skin: #c9b8df; --hair: #6a5a8b; --shirt: #b3a2cd; }
  .char-variant-4 { --skin: #cfe9f5; --hair: #7fc4e6; --shirt: #e7f4fb; }
  .char-variant-5 { --skin: #8b74c9; --hair: #392a5c; --shirt: #6f57a8; }
  .beard, .mustache, .glasses { display: none; position: absolute; z-index: 4; }

  /* Charizard: orange body and cream muzzle, small horns and a flame tail. */
  .char-variant-0 .hair::before,
  .char-variant-0 .hair::after {
    content: ""; position: absolute; bottom: 100%; width: 7px; height: 9px;
    background: var(--hair); border: 3px solid var(--ink); border-bottom: none;
  }
  .char-variant-0 .hair::before { left: 5px; transform: skewX(-12deg); }
  .char-variant-0 .hair::after { right: 5px; transform: skewX(12deg); }
  .char-variant-0 .beard {
    display: block; left: 2px; right: 2px; bottom: -2px; height: 16px;
    background: #f6d7a8; border: 3px solid var(--ink); border-top: none; z-index: 4;
  }
  .char-variant-0 .mouth { z-index: 5; bottom: 4px; width: 10px; height: 3px; }
  .char-variant-0 .cheek { display: none; }
  .char-variant-0 .torso::after {
    left: 10px; right: 10px; bottom: 0; height: 22px;
    background: #f6d7a8; border-top: 3px solid var(--ink);
  }
  .char-variant-0 .leg-r::after {
    content: ""; position: absolute; right: -16px; bottom: 0; width: 10px; height: 12px;
    background: var(--amber); border: 3px solid var(--ink);
    box-shadow: 7px -7px 0 1px var(--ink), 7px -7px 0 0 var(--red);
  }

  /* Zapdos: yellow body, black head cap and a jagged lightning crest,
     with a small beak instead of the old mustache. */
  .char-variant-1 .hair::before,
  .char-variant-1 .hair::after {
    content: ""; position: absolute; bottom: 100%; width: 9px; height: 14px;
    background: var(--skin); border: 3px solid var(--ink); border-bottom: none;
  }
  .char-variant-1 .hair::before { left: 0; transform: skewX(-18deg); }
  .char-variant-1 .hair::after { right: 0; transform: skewX(18deg); }
  .char-variant-1 .mustache {
    display: block; top: 23px; left: 50%; transform: translateX(-50%);
    width: 14px; height: 8px; background: #f0a72a; border: 2px solid var(--ink); z-index: 5;
  }
  .char-variant-1 .mustache::after {
    content: ""; position: absolute; left: 3px; right: 3px; bottom: 1px; height: 2px;
    background: var(--ink);
  }
  .char-variant-1 .mouth { display: none; }
  .char-variant-1 .cheek { display: none; }
  .char-variant-1 .torso::after {
    left: 4px; right: 4px; bottom: 4px; height: 7px; background: var(--hair);
  }

  /* Jolteon: golden spiky hair silhouette and red cheek pouches. */
  .char-variant-2 .hair { height: 8px; }
  .char-variant-2 .hair::before,
  .char-variant-2 .hair::after {
    content: ""; position: absolute; bottom: 100%; width: 10px; height: 18px;
    background: var(--hair); border: 3px solid var(--ink); border-bottom: none;
  }
  .char-variant-2 .hair::before {
    left: 2px; transform: skewX(-20deg);
    box-shadow: 13px -3px 0 -1px var(--hair), 13px -3px 0 2px var(--ink);
  }
  .char-variant-2 .hair::after { right: 2px; transform: skewX(20deg); }
  .char-variant-2 .mustache {
    display: block; top: 24px; left: 50%; transform: translateX(-50%);
    width: 6px; height: 5px; background: var(--ink);
  }
  .char-variant-2 .cheek { width: 9px; height: 7px; background: var(--red); }

  /* Mewtwo: lavender body, small ear nubs and a stepped purple tail. */
  .char-variant-3 .hair { width: 44px; height: 12px; }
  .char-variant-3 .hair::before,
  .char-variant-3 .hair::after {
    content: ""; position: absolute; top: -6px; width: 8px; height: 9px;
    background: var(--hair); border: 3px solid var(--ink); border-bottom: none;
  }
  .char-variant-3 .hair::before { left: 3px; transform: skewX(12deg); }
  .char-variant-3 .hair::after { right: 3px; transform: skewX(-12deg); }
  .char-variant-3 .cheek { display: none; }
  .char-variant-3 .mouth { width: 8px; height: 2px; bottom: 8px; }
  .char-variant-3 .eye { width: 5px; height: 6px; top: 17px; }
  .char-variant-3 .leg-r::after {
    content: ""; position: absolute; right: -18px; bottom: 14px; width: 18px; height: 6px;
    background: var(--hair); border: 3px solid var(--ink);
    box-shadow: 12px -8px 0 -2px var(--hair), 12px -8px 0 1px var(--ink);
  }

  /* Suicune: pale blue body, mane-like crest and a purple forehead crystal. */
  .char-variant-4 .hair { width: 50px; height: 12px; }
  .char-variant-4 .hair::before,
  .char-variant-4 .hair::after {
    content: ""; position: absolute; bottom: 100%; width: 14px; height: 10px;
    background: var(--hair); border: 3px solid var(--ink); border-bottom: none;
    border-radius: 8px 8px 0 0;
  }
  .char-variant-4 .hair::before { left: -2px; }
  .char-variant-4 .hair::after { right: -2px; }
  .char-variant-4 .mustache {
    display: block; top: 4px; left: 50%; width: 9px; height: 9px;
    background: #b9a7e0; border: 3px solid var(--ink);
    transform: translateX(-50%) rotate(45deg); z-index: 5;
  }
  .char-variant-4 .cheek { display: none; }
  .char-variant-4 .mouth { width: 8px; height: 3px; bottom: 7px; }
  .char-variant-4 .torso::after {
    left: 14px; right: 14px; bottom: 0; height: 10px;
    background: #b9a7e0; border-top: 3px solid var(--ink);
  }

  /* Deoxys: purple body, dark angular head spikes and a red chest core. */
  .char-variant-5 .hair::before,
  .char-variant-5 .hair::after {
    content: ""; position: absolute; bottom: 100%; width: 9px; height: 9px;
    background: var(--hair); border: 3px solid var(--ink);
    transform: rotate(45deg);
  }
  .char-variant-5 .hair::before { left: 4px; }
  .char-variant-5 .hair::after { right: 4px; }
  .char-variant-5 .cheek, .char-variant-5 .mouth { display: none; }
  .char-variant-5 .torso::after {
    left: 50%; right: auto; top: 8px; bottom: auto; width: 12px; height: 12px;
    background: var(--red); border: 3px solid var(--ink);
    transform: translateX(-50%) rotate(45deg);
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
    <h1><span class="logo-orq">orq</span> ERRETE Office</h1>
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

{{define "live"}}
<div id="live" class="live-region" hx-get="{{.FragmentURL}}" hx-trigger="every 2s [document.visibilityState === 'visible']" hx-swap="outerHTML show:none" hx-sync="this:replace">
<section class="usage" aria-label="Usage summary">
  <div class="usage-head">
    <span class="usage-title">usage summary</span>
    <span class="usage-count">{{.Usage.Tasks}} run{{if ne .Usage.Tasks 1}}s{{end}}</span>
  </div>
  {{if .Usage.HasData}}
  <div class="usage-totals">
    <div class="usage-stat"><span class="usage-stat-label">total cost</span><span class="usage-stat-value">{{usd .Usage.CostUSD}}</span></div>
    <div class="usage-stat"><span class="usage-stat-label">input tokens</span><span class="usage-stat-value">{{tokens .Usage.TokensIn}}</span></div>
    <div class="usage-stat"><span class="usage-stat-label">output tokens</span><span class="usage-stat-value">{{tokens .Usage.TokensOut}}</span></div>
  </div>
  <div class="usage-table-wrap">
    <table class="usage-table">
      <thead>
        <tr><th>model</th><th>runs</th><th>in</th><th>out</th><th>cost</th></tr>
      </thead>
      <tbody>
        {{range .Usage.Models}}<tr><td class="usage-model" title="{{.Model}}">{{.Model}}</td><td>{{.Tasks}}</td><td>{{tokens .TokensIn}}</td><td>{{tokens .TokensOut}}</td><td>{{usd .CostUSD}}</td></tr>{{end}}
      </tbody>
    </table>
  </div>
  {{else}}
  <p class="usage-empty">No usage yet — run a task to see cost and tokens here.</p>
  {{end}}
</section>

<section class="mini-office" aria-label="Office occupancy: {{.RunningCount}} running">
  <div class="mini-office-head">
    <span>office now</span>
    <span class="mini-office-count{{if .RunningCount}} mini-office-count--on{{end}}">{{.RunningCount}} running</span>
  </div>
  <div class="office-scene" aria-hidden="true">
    <div class="office-floor">
    {{range $i, $desk := .OfficeDesks}}
      <div class="office-desk">
        <div class="office-slot{{if $desk.Active}} is-active{{else}} is-idle{{end}}" data-desk="{{$i}}"{{if $desk.TaskID}} data-task-id="{{$desk.TaskID}}"{{end}}>
          <span class="office-monitor"><span class="office-screen"></span><span class="office-stand"></span></span>
          {{if $desk.Active}}<span class="mini-char mini-char-{{$desk.Variant}}" data-variant="{{$desk.Variant}}" title="{{charVariantName $desk.Variant}}"><span class="mini-hair"></span><span class="mini-head"></span><span class="mini-torso"></span></span>{{end}}
        </div>
        <div class="office-desk-label">{{if $desk.TaskID}}<b>{{$desk.Project}}</b>running{{else}}available{{end}}</div>
      </div>
    {{end}}
    </div>
    <div class="office-bench">
      <h3>available</h3>
      <div class="office-bench-grid">
      {{range .BenchSlots}}
        <div class="office-bench-slot{{if .Taken}} is-taken{{end}}">
          {{if not .Taken}}<span class="mini-char mini-char-{{.Variant}}" data-variant="{{.Variant}}" title="{{charVariantName .Variant}}"><span class="mini-hair"></span><span class="mini-head"></span><span class="mini-torso"></span></span>{{end}}
        </div>
      {{end}}
      </div>
    </div>
  </div>
</section>

<main class="office">
{{range .Tasks}}
<article class="desk-card desk--{{.Status}}" data-task-id="{{.ID}}">
  <div class="scene" aria-hidden="true">
    <span class="poster poster-a"></span>
    <span class="poster poster-b"></span>
    {{if eq .Status "done"}}<span class="confetti"><i></i><i></i><i></i><i></i><i></i><i></i></span>{{end}}
    {{$v := charVariant .ID}}
    <div class="char char-variant-{{$v}}" data-variant="{{$v}}" data-task-id="{{.ID}}" title="{{charVariantName $v}}">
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
</div>
{{end}}

{{template "live" .}}

<footer>orq ERRETE office · auto-refreshes every 2s</footer>
</div>
<script>
  // Keep open "View full prompt" panels open across the HTMX poll, and avoid
  // scroll jumps: HTMX only swaps #live (show:none), so the page, header,
  // filters and scroll position stay untouched.
  (function () {
    var openTasks = new Set();
    document.body.addEventListener("htmx:beforeSwap", function () {
      openTasks = new Set();
      document.querySelectorAll("article.desk-card details[open]").forEach(function (d) {
        var card = d.closest("article[data-task-id]");
        if (card) openTasks.add(card.getAttribute("data-task-id"));
      });
    });
    document.body.addEventListener("htmx:afterSwap", function () {
      var live = document.getElementById("live");
      if (!live) return;
      live.querySelectorAll("article.desk-card[data-task-id]").forEach(function (card) {
        if (!openTasks.has(card.getAttribute("data-task-id"))) return;
        var d = card.querySelector("details.prompt-full");
        if (d) d.open = true;
      });
    });
  })();
</script>
</body>
</html>
`
