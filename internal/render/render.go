// Package render is the readable end of `run --format text` (what the agent CLI uses on a
// terminal): a short header, then the agent's report and the files that really changed,
// instead of the status JSON.
package render

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/textutil"
)

// Style adds ANSI emphasis when Color is set.
type Style struct{ Color bool }

func (s Style) sgr(code, t string) string {
	if !s.Color {
		return t
	}
	return "\033[" + code + "m" + t + "\033[0m"
}

// Bold text.
func (s Style) Bold(t string) string { return s.sgr("1", t) }

// Dim text.
func (s Style) Dim(t string) string { return s.sgr("2", t) }

// Green text.
func (s Style) Green(t string) string { return s.sgr("1;32", t) }

// Red text.
func (s Style) Red(t string) string { return s.sgr("1;31", t) }

// Header is the line printed before a run starts.
func Header(id string, o config.Options, st Style) string {
	return st.Dim(fmt.Sprintf("task %s · %s profile · policy %s · %s %s", id, o.Profile, o.Policy, o.Provider, o.Model))
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	}
	return 0, false
}

func normalize(st map[string]any) map[string]any {
	data, err := json.Marshal(st)
	if err != nil {
		return st
	}
	var out map[string]any
	if json.Unmarshal(data, &out) != nil {
		return st
	}
	return out
}

var headingRE = regexp.MustCompile(`^#{1,6}\s+(.*)$`)

// Result is the human-readable end of a run: status line, agent report, changed files,
// where to look.
func Result(st map[string]any, taskDir string, style Style, maxFiles int) string {
	st = normalize(st) // in-memory statuses hold Go types (map[string]int), not decoded JSON
	id, _ := st["id"].(string)
	if id == "" {
		id = filepath.Base(taskDir)
	}
	stat, _ := st["status"].(string)
	if stat == "" {
		stat = "?"
	}
	var head []string
	if stat == "done" {
		head = append(head, style.Green("✓ done"))
	} else {
		head = append(head, style.Red("✗ "+stat))
	}
	prog, _ := st["progress"].(map[string]any)
	elapsed, hasElapsed := num(prog["elapsed_s"])
	if !hasElapsed {
		fin, ok1 := num(st["finished"])
		start, ok2 := num(st["started"])
		if ok1 && ok2 && fin != 0 && start != 0 {
			elapsed, hasElapsed = fin-start, true
		}
	}
	if hasElapsed {
		head = append(head, textutil.Duration(elapsed))
	}
	if turns, _ := num(prog["turns"]); turns != 0 {
		head = append(head, textutil.Num(turns)+" turns")
	}
	usage, _ := st["usage"].(map[string]any)
	in, _ := num(usage["input"])
	out, _ := num(usage["output"])
	if in != 0 || out != 0 {
		head = append(head, fmt.Sprintf("%s tokens in / %s out", textutil.Tokens(in), textutil.Tokens(out)))
	}
	if n, _ := num(st["subagents"]); n != 0 {
		head = append(head, textutil.Num(n)+" subagent runs")
	}
	lines := []string{"", strings.Join(head, " · ")}
	if e := st["error"]; e != nil && e != "" {
		lines = append(lines, style.Red("error: ")+textutil.Plain(textutil.Str(e), 400))
	}
	summary, _ := st["summary"].(string)
	if summary = strings.TrimSpace(summary); summary != "" {
		lines = append(lines, "")
		for _, ln := range strings.Split(summary, "\n") {
			ln = strings.TrimSuffix(ln, "\r")
			if m := headingRE.FindStringSubmatch(ln); m != nil {
				lines = append(lines, style.Bold(m[1]))
			} else {
				lines = append(lines, ln)
			}
		}
	}
	data, err := os.ReadFile(filepath.Join(taskDir, "changes.txt"))
	lines = append(lines, "")
	if err == nil {
		var rows [][2]string
		for _, ln := range strings.Split(string(data), "\n") {
			if op, p, ok := strings.Cut(ln, "\t"); ok {
				rows = append(rows, [2]string{op, p})
			}
		}
		counts, _ := st["changes"].(map[string]any)
		title := style.Bold(fmt.Sprintf("Files changed in the workspace (%d)", len(rows)))
		if len(rows) > 0 {
			a, _ := num(counts["A"])
			m, _ := num(counts["M"])
			d, _ := num(counts["D"])
			title += style.Dim(fmt.Sprintf("  %s added, %s modified, %s deleted", textutil.Num(a), textutil.Num(m), textutil.Num(d)))
		}
		lines = append(lines, title)
		for i, r := range rows {
			if i >= maxFiles {
				lines = append(lines, style.Dim(fmt.Sprintf("  ... %d more in results/tasks/%s/changes.txt", len(rows)-maxFiles, id)))
				break
			}
			lines = append(lines, "  "+r[0]+"  "+r[1])
		}
	}
	rel := "results/tasks/" + id
	lines = append(lines, "", style.Dim("Workspace  "+rel+"/work/"), style.Dim("Notes      ./agent artifacts "+id),
		style.Dim("Log        "+rel+"/orchestrator.log"))
	return strings.Join(lines, "\n")
}
