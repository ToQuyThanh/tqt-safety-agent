package task

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/fsx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/jsonx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/openshell"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/progress"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/taskerr"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/textutil"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/trace"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/workspace"
)

var repoRE = regexp.MustCompile(`^https://[\w.-]+/[\w./-]+$`)

// CheckUTF8 refuses text that is not valid UTF-8 (a non-UTF-8 console, issue #21).
func CheckUTF8(text, what string) error {
	if !utf8.ValidString(text) {
		return taskerr.New("%s %s", what, textutil.NotUTF8Hint)
	}
	return nil
}

// NewTask validates the request, creates the task dir with its input staged in
// input/ and writes the first status.json. id "" = a new random id.
// input/ = workspace before the task, work/ = workspace after (mirrors /sandbox/work).
func (s *Service) NewTask(prompt string, opts config.Options, repo, uploadID, mode, id string) (string, error) {
	if mode == "" {
		mode = "run"
	}
	if mode == "run" && strings.TrimSpace(prompt) == "" {
		return "", taskerr.New("prompt is empty")
	}
	if repo != "" && !repoRE.MatchString(repo) {
		return "", taskerr.New("repo must be an https:// git URL")
	}
	if uploadID != "" && (!config.IDRE.MatchString(uploadID) || !fsx.IsDir(filepath.Join(s.Cfg.DataDir, "uploads", uploadID))) {
		return "", taskerr.New("unknown upload_id %s", workspace.PyRepr(uploadID))
	}
	if id != "" && !config.IDRE.MatchString(id) {
		return "", taskerr.New("task id must be 12 lowercase hex chars")
	}
	if err := CheckUTF8(prompt, "prompt"); err != nil {
		return "", err
	}
	if id == "" {
		id = openshell.RandHex(6)
	}
	dir := s.TaskDir(id)
	input := filepath.Join(dir, "input")
	var warnings []string
	if fsx.Lexists(dir) {
		// A dir made by `stage` (input/ already extracted) is adopted, anything else is taken.
		if uploadID != "" && IsStaged(dir) {
			return "", taskerr.New("task %s already has staged input; upload_id not allowed", id)
		}
		w, ok := claimStaged(dir)
		if !ok {
			return "", taskerr.New("task %s already exists", id)
		}
		warnings = w
	} else if err := os.MkdirAll(input, 0o755); err != nil {
		return "", err
	}
	if uploadID != "" {
		if err := fsx.LinkTree(filepath.Join(s.Cfg.DataDir, "uploads", uploadID), input); err != nil {
			return "", err
		}
	}
	// status.json keeps only the first 500 chars.
	if err := os.WriteFile(filepath.Join(dir, "prompt.txt"), []byte(prompt), 0o644); err != nil {
		return "", err
	}
	st := status.Status{"id": id, "mode": mode, "status": "queued", "prompt": textutil.Truncate(prompt, 500),
		"repo": nullable(repo), "upload_id": nullable(uploadID), "created": progress.Now(),
		"owner": status.Self().Map()}
	for k, v := range opts.Map() {
		st[k] = v
	}
	if len(warnings) > 0 {
		st["upload_warnings"] = warnings
	}
	return id, status.Write(dir, st)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

var agentModelRE = regexp.MustCompile(`(?m)^model:\s*([\w.-]+)/\S+\s*$`)

// BuildHarness writes the merged pi config of one sandbox into dest: _shared, then the
// profile overlay (same name wins), then per-host fixups that cannot live in files.
func (s *Service) BuildHarness(profile, dest string) error {
	if err := fsx.LinkTree(filepath.Join(s.Cfg.HarnessDir, "_shared"), dest); err != nil {
		return err
	}
	overlay := filepath.Join(s.Cfg.HarnessDir, profile)
	items, err := os.ReadDir(overlay)
	if err != nil {
		return err
	}
	for _, it := range items {
		if it.Name() == "profile.json" {
			continue
		}
		src, target := filepath.Join(overlay, it.Name()), filepath.Join(dest, it.Name())
		if fsx.IsDir(src) {
			if err := fsx.LinkTree(src, target); err != nil {
				return err
			}
			continue
		}
		os.Remove(target)
		if err := fsx.CopyFile(src, target, nil); err != nil {
			return err
		}
	}
	configured := s.Cfg.Configured()
	hasVertex := false
	available := map[string]bool{}
	for _, p := range configured {
		available[p.Pi] = true
		hasVertex = hasVertex || p.Name == "vertex"
	}
	// pi does not expand $VARS in baseUrl: write the project-scoped Vertex URL.
	modelsFile := filepath.Join(dest, "models.json")
	if s.Cfg.VertexProject != "" && hasVertex && fsx.Lexists(modelsFile) {
		if !regexp.MustCompile(`^[a-z0-9-]{4,40}$`).MatchString(s.Cfg.VertexProject) {
			return taskerr.New("GOOGLE_CLOUD_PROJECT must be a project id or number")
		}
		data, err := os.ReadFile(modelsFile)
		if err != nil {
			return err
		}
		var models map[string]any
		if err := json.Unmarshal(data, &models); err != nil {
			return fmt.Errorf("models.json: %w", err)
		}
		prov, _ := models["providers"].(map[string]any)
		vx, _ := prov["google-vertex"].(map[string]any)
		if vx == nil {
			return fmt.Errorf("models.json has no providers.google-vertex")
		}
		vx["baseUrl"] = "https://aiplatform.googleapis.com/v1/projects/" + s.Cfg.VertexProject + "/locations/global"
		out, err := jsonx.Indent(models)
		if err != nil {
			return err
		}
		os.Remove(modelsFile) // may be a hard link into harness/: never write through it
		if err := os.WriteFile(modelsFile, out, 0o644); err != nil {
			return err
		}
	}
	// Subagents pinned to a backend without a key (e.g. scout -> deepseek when
	// DEEPSEEK_API_KEY is empty) fall back to the main agent's model.
	agents, _ := filepath.Glob(filepath.Join(dest, "agents", "*.md"))
	sort.Strings(agents)
	for _, f := range agents {
		data, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		text := string(data)
		m := agentModelRE.FindStringSubmatchIndex(text)
		if m == nil || available[text[m[2]:m[3]]] {
			continue
		}
		end := min(m[1]+1, len(text))
		os.Remove(f)
		if err := os.WriteFile(f, []byte(text[:m[0]]+text[end:]), 0o644); err != nil {
			return err
		}
		trace.Printf("+ agent %s: provider %s has no key, inherits the task model",
			strings.TrimSuffix(filepath.Base(f), ".md"), text[m[2]:m[3]])
	}
	return nil
}

// gitBaseline makes the workspace a git repo whose first commit is the upload.
var gitBaseline = fmt.Sprintf(`mkdir -p "%s" && cd "%s" || exit 1
[ -e .git ] && exit 0  # the workspace brought its own repo: leave it alone
git init -q && git config user.name tqt-agent && git config user.email agent@sandbox.invalid &&
git -c core.hooksPath=/dev/null add -A -f &&
git -c core.hooksPath=/dev/null -c commit.gpgsign=false commit -q --no-verify --allow-empty -m "workspace snapshot (before task)"
`, config.SandboxWork, config.SandboxWork)

// GitBaseline is the sandbox script that snapshots the workspace into git.
func GitBaseline() string { return gitBaseline }

func warnTask(taskDir, msg string) {
	fmt.Fprintf(os.Stderr, "warning: %s\n", msg)
	_ = fsx.AppendLine(filepath.Join(taskDir, "stderr.log"), "warning: "+msg)
}

// CreateSandbox creates the sandbox (policy + provider credentials) and pushes the
// merged harness.
func (s *Service) CreateSandbox(ctx context.Context, name string, opts config.Options) error {
	// Main provider first, then every other backend with a key (for subagents).
	main, _ := s.Cfg.Provider(opts.Provider)
	attach := []string{main.OpenShell}
	for _, p := range s.Cfg.Configured() {
		if p.Name != opts.Provider {
			attach = append(attach, p.OpenShell)
		}
	}
	if err := s.Shell.Create(ctx, name, s.Cfg.SandboxImage, filepath.Join(s.Cfg.PolicyDir, opts.Policy+".yaml"), attach); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "harness-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := s.BuildHarness(opts.Profile, filepath.Join(tmp, "agent")); err != nil {
		return err
	}
	if _, err := s.Shell.PushDir(ctx, name, filepath.Join(tmp, "agent"), config.SandboxAgentDir, s.Cfg.XferTimeout); err != nil {
		return err
	}
	_, err = s.Shell.Sh(ctx, name, fmt.Sprintf(`mkdir -p "%s" "%s"`, config.SandboxArtifacts, config.SandboxSession), nil, 0)
	return err
}

// PrepareSandbox creates the sandbox and pushes harness + workspace (+ review material,
// + the pi session to continue). The workspace becomes a git repo whose first commit is
// the uploaded snapshot, and pull generation 0 (= input/) is recorded so the first pull
// already transfers only what the agent changed.
func (s *Service) PrepareSandbox(ctx context.Context, name, taskDir string, opts config.Options, repo, reviewSrc, sessionSrc string) error {
	staged := filepath.Join(taskDir, "input")
	if repo != "" { // clone on the orchestrator side so the sandbox needs no GitHub egress
		args := []string{"git", "clone", "--depth", "1", repo, filepath.Join(staged, "repo")}
		res, err := openshell.Run(ctx, openshell.Cmd{Args: args})
		if err != nil {
			return err
		}
		if res.Code != 0 {
			return fmt.Errorf("command '%s' returned non-zero exit status %d", strings.Join(args, " "), res.Code)
		}
	}
	if err := s.CreateSandbox(ctx, name, opts); err != nil {
		return err
	}
	if reviewSrc != "" {
		if _, err := s.Shell.PushDir(ctx, name, reviewSrc, config.SandboxReview, s.Cfg.XferTimeout); err != nil {
			return err
		}
	}
	if sessionSrc != "" && fsx.IsDir(sessionSrc) && !fsx.DirEmpty(sessionSrc) {
		if _, err := s.Shell.PushDir(ctx, name, sessionSrc, config.SandboxSession, s.Cfg.XferTimeout); err != nil {
			return err
		}
	}
	if !fsx.DirEmpty(staged) {
		if _, err := s.Shell.PushDir(ctx, name, staged, config.SandboxWork, s.Cfg.XferTimeout); err != nil {
			return err
		}
	}
	// Agents use git status / git diff; never fatal.
	if _, err := s.Shell.Sh(ctx, name, gitBaseline, nil, s.Cfg.XferTimeout); err != nil {
		warnTask(taskDir, "git baseline of the workspace failed: "+err.Error())
	}
	os.Remove(filepath.Join(taskDir, workspace.PullStateFile))
	baseline := true
	if _, err := s.Shell.Sh(ctx, name, workspace.PullScript(config.SandboxWork, config.SandboxPull, -1, false), nil, s.Cfg.XferTimeout); err != nil {
		warnTask(taskDir, "pull baseline failed (first pull will be a full one): "+err.Error())
		baseline = false
	}
	if err := fsx.LinkTree(staged, filepath.Join(taskDir, "work")); err != nil { // work/ starts equal to input/
		return err
	}
	if baseline {
		return workspace.WritePullGen(filepath.Join(taskDir, workspace.PullStateFile), name, 0)
	}
	return nil
}

// PullResults brings workspace, working notes/subagent runs and the pi session back.
// tar warnings (skipped files) go to the task's stderr.log.
func (s *Service) PullResults(ctx context.Context, name, taskDir string) bool {
	log := filepath.Join(taskDir, "stderr.log")
	synced := s.Puller.PullWork(ctx, name, taskDir, log, false)
	s.Puller.PullDir(ctx, name, filepath.Join(taskDir, "artifacts"), config.SandboxArtifacts, log, false)
	s.Puller.PullDir(ctx, name, filepath.Join(taskDir, "session"), config.SandboxSession, log, false)
	return synced
}

// PiArgs is the pi command line for the options.
func (s *Service) PiArgs(opts config.Options, resume bool) []string {
	p, _ := s.Cfg.Provider(opts.Provider)
	args := []string{"pi", "--provider", p.Pi, "--model", opts.Model}
	if opts.Thinking != "" {
		args = append(args, "--thinking", opts.Thinking)
	}
	if resume { // pi 1.5.2: "Continue the most recent session for the current directory"
		args = append(args, "--continue")
	}
	return args
}

// PiEnv: image ENV is not propagated to `sandbox exec`, so pi's settings go explicitly.
func PiEnv() []string {
	var out []string
	for _, kv := range []string{"PI_CODING_AGENT_DIR=" + config.SandboxAgentDir, "PI_OFFLINE=1", "HOME=/sandbox",
		"TQT_ARTIFACT_DIR=" + config.SandboxArtifacts} {
		out = append(out, "--env", kv)
	}
	return out
}
