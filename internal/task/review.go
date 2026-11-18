package task

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/fsx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/jsonx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/taskerr"
)

// ResumeOptions are the options a resumed chat/run inherits.
var ResumeOptions = []string{"profile", "policy", "provider", "model", "thinking"}

// ResumeSource returns the dir and status of a finished chat/run whose pi session can be
// continued.
func (s *Service) ResumeSource(id string) (string, status.Status, error) {
	if !config.IDRE.MatchString(id) {
		return "", nil, taskerr.New("task id must be 12 lowercase hex chars")
	}
	src := s.TaskDir(id)
	if !status.Exists(src) {
		return "", nil, taskerr.New("unknown task %s", id)
	}
	st, err := status.Read(src)
	if err != nil {
		return "", nil, err
	}
	if mode := st.Str("mode"); mode != "chat" && mode != "run" {
		return "", nil, taskerr.New("task %s is a %s task; only chat/run can be resumed", id, pyNone(st["mode"]))
	}
	if s := st.Str("status"); s == "queued" || s == "running" {
		return "", nil, taskerr.New("task %s is still %s", id, s)
	}
	if !fsx.IsDir(filepath.Join(src, "session")) {
		return "", nil, taskerr.New("task %s has no saved session to continue", id)
	}
	return src, st, nil
}

func pyNone(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return "None"
}

// InheritOptions: options not given ("") default to the resumed task's. The model is
// inherited only while the provider stays the same (another backend has other ids).
func InheritOptions(given map[string]string, prev status.Status) map[string]string {
	out := map[string]string{}
	for _, k := range ResumeOptions {
		out[k] = given[k]
		if out[k] == "" {
			out[k] = prev.Str(k)
		}
	}
	if given["model"] == "" && out["provider"] != prev.Str("provider") {
		out["model"] = ""
	}
	return out
}

const reviewPrompt = `Validate finished task %[1]s.
Its material is in %[2]s (read-only): prompt.txt (what was asked),
summary.md (what the agent reported), changes.txt + changes.patch (what actually
changed), artifacts/ (its working notes and subagent runs), transcript.jsonl.
The workspace (current directory) is the task's result. Follow the review
profile instructions and write %[3]s/REVIEW.md.`

// NewReview creates a review task for a finished task: workspace = the parent's work/,
// review material staged separately. Returns the review id, material dir and prompt.
func (s *Service) NewReview(parentID string, opts config.Options, reviewID string) (string, string, string, error) {
	if !config.IDRE.MatchString(parentID) {
		return "", "", "", taskerr.New("task id must be 12 lowercase hex chars")
	}
	parent := s.TaskDir(parentID)
	if !status.Exists(parent) {
		return "", "", "", taskerr.New("unknown task %s", parentID)
	}
	pst, err := status.Read(parent)
	if err != nil {
		return "", "", "", err
	}
	if st := pst.Str("status"); st == "queued" || st == "running" {
		return "", "", "", taskerr.New("task %s is still %s", parentID, st)
	}
	if !fsx.IsDir(filepath.Join(parent, "work")) || !fsx.Lexists(filepath.Join(parent, "changes.txt")) {
		return "", "", "", taskerr.New("task %s has no result to review (status %s)", parentID, pyNone(pst["status"]))
	}
	prompt := fmt.Sprintf(reviewPrompt, parentID, config.SandboxReview, config.SandboxArtifacts)
	reviewID, err = s.NewTask(prompt, opts, "", "", "review", reviewID)
	if err != nil {
		return "", "", "", err
	}
	rdir := s.TaskDir(reviewID)
	if err := fsx.LinkTree(filepath.Join(parent, "work"), filepath.Join(rdir, "input")); err != nil {
		return "", "", "", err
	}
	material := filepath.Join(rdir, "review-input")
	if err := os.Mkdir(material, 0o755); err != nil {
		return "", "", "", err
	}
	parentPrompt, err := os.ReadFile(filepath.Join(parent, "prompt.txt"))
	if err != nil {
		parentPrompt = []byte(pst.Str("prompt"))
	}
	summary := pst.Str("summary")
	if summary == "" {
		summary = "(no summary)"
	}
	taskJSON, _ := jsonx.Indent(pst)
	for name, data := range map[string][]byte{"prompt.txt": parentPrompt, "summary.md": []byte(summary), "task.json": taskJSON} {
		if err := os.WriteFile(filepath.Join(material, name), data, 0o644); err != nil {
			return "", "", "", err
		}
	}
	for _, c := range [][2]string{{"changes.txt", "changes.txt"}, {"changes.patch", "changes.patch"}, {"events.jsonl", "transcript.jsonl"}} {
		if src := filepath.Join(parent, c[0]); fsx.Lexists(src) {
			if err := fsx.CopyFile(src, filepath.Join(material, c[1]), nil); err != nil {
				return "", "", "", err
			}
		}
	}
	if fsx.IsDir(filepath.Join(parent, "artifacts")) {
		if err := fsx.LinkTree(filepath.Join(parent, "artifacts"), filepath.Join(material, "artifacts")); err != nil {
			return "", "", "", err
		}
	}
	if _, err := status.Update(rdir, map[string]any{"review_of": parentID}); err != nil {
		return "", "", "", err
	}
	// Re-read the parent under its lock: another review may have been added meanwhile.
	unlock, err := status.Lock(parent)
	if err != nil {
		return "", "", "", err
	}
	defer unlock()
	pst, err = status.Read(parent)
	if err != nil {
		return "", "", "", err
	}
	reviews, _ := pst["reviews"].([]any)
	pst["reviews"] = append(reviews, reviewID)
	if err := status.Write(parent, pst); err != nil {
		return "", "", "", err
	}
	return reviewID, material, prompt, nil
}
