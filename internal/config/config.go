// Package config is the orchestrator's configuration: environment settings, the LLM
// provider table and the harness profiles / sandbox policies on disk. One Config is
// built at startup (Load) and passed to every component.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/taskerr"
)

// Sandbox paths (inside every sandbox).
const (
	SandboxWork      = "/sandbox/work"
	SandboxAgentDir  = "/sandbox/.pi/agent"
	SandboxSession   = "/sandbox/.pi/sessions"
	SandboxArtifacts = "/sandbox/artifacts" // working notes + subagent runs, kept for review
	SandboxReview    = "/sandbox/review"    // review tasks: material of the task under review
	SandboxPull      = "/sandbox/.pull"     // incremental pull state: <gen>.stamp / <gen>.list
)

// Interrupted is the error of tasks whose owner process went away.
const Interrupted = "orchestrator restarted"

// ThinkingLevels accepted by --thinking.
var ThinkingLevels = []string{"high", "low", "medium", "minimal", "off"}

var (
	// NameRE matches profile and policy names.
	NameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	// IDRE matches task and upload ids.
	IDRE = regexp.MustCompile(`^[a-f0-9]{12}$`)
)

// GeminiModels are the model ids of the Gemini providers.
var GeminiModels = []string{"gemini-4-hydrogen", "gemini-4-argon", "gemini-4-carbon"}

// Provider is one LLM backend.
//
//	Profile   = providers/<profile>.yaml (OpenShell provider type of the same id)
//	OpenShell = provider instance registered in the gateway (holds the real key)
//	Env       = credential env var (real value only in the orchestrator/gateway)
//	Pi        = pi provider id (harness/_shared/models.json, or built into pi)
//	Models    = model ids accepted by --model for this provider
//	Default   = model used when neither the task nor the profile names one
//
// Every provider with a key is attached to each sandbox, so subagents can use a
// different backend than the main agent (e.g. scout -> deepseek/deepseek-flash).
type Provider struct {
	Name, Profile, OpenShell, Env, Pi string
	Models                            []string
	Default                           string
}

// Config holds every setting. Getenv reads credentials at use time (a key added to
// the environment counts without a restart, as before).
type Config struct {
	GatewayURL, SandboxImage                       string
	DataDir, PolicyDir, HarnessDir, ProviderDir    string
	DefaultProvider, DefaultProfile, ReviewProfile string
	// VertexProject: with a project set, Vertex calls target locations/global.
	VertexProject string

	TaskTimeout      time.Duration
	PreflightTimeout time.Duration
	PiTimeoutGrace   time.Duration // extra time before we kill `sandbox exec` ourselves
	OpTimeout        time.Duration // openshell create/delete/one push chunk
	XferTimeout      time.Duration // whole-tree transfers
	ChatSync         time.Duration // 0 = only at exit
	SlotPoll         time.Duration
	UploadTTL        time.Duration
	ProgressPoll     time.Duration
	ProgressBeat     time.Duration
	// ClientLease: a task started by the agent CLI is interrupted when the CLI has not
	// renewed results/.leases/<id> for this long (it died, or its terminal closed).
	ClientLease time.Duration
	LeasePoll   time.Duration

	MaxUploadBytes int64
	MaxParallel    int

	Providers []Provider // ordered: setup and sandbox attach order
	Getenv    func(string) string
}

// Load builds the configuration from the environment.
func Load(getenv func(string) string) (*Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	str := func(k, def string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return def
	}
	var errs []string
	num := func(k string, def float64) float64 {
		raw := getenv(k)
		if raw == "" {
			return def
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s=%q is not a number", k, raw))
			return def
		}
		return v
	}
	secs := func(k string, def float64) time.Duration {
		return time.Duration(num(k, def) * float64(time.Second))
	}
	defModel := str("DEFAULT_MODEL", "gemini-4-hydrogen")
	c := &Config{
		GatewayURL:      str("OPENSHELL_GATEWAY_URL", "http://gateway:8080"),
		SandboxImage:    str("SANDBOX_IMAGE", "tqt-sandbox:0.2.0"),
		DataDir:         str("DATA_DIR", "/data"),
		PolicyDir:       str("POLICY_DIR", "/app/policies"),
		HarnessDir:      str("HARNESS_DIR", "/app/harness"),
		ProviderDir:     str("PROVIDER_DIR", "/app/providers"),
		DefaultProvider: str("DEFAULT_PROVIDER", "vertex"),
		DefaultProfile:  str("DEFAULT_PROFILE", "default"),
		ReviewProfile:   str("REVIEW_PROFILE", "review"),
		VertexProject:   strings.TrimSpace(getenv("GOOGLE_CLOUD_PROJECT")),

		TaskTimeout:      secs("TASK_TIMEOUT_SECONDS", 1800),
		PreflightTimeout: secs("PREFLIGHT_TIMEOUT_SECONDS", 300),
		PiTimeoutGrace:   60 * time.Second,
		OpTimeout:        secs("OPENSHELL_OP_TIMEOUT", 120),
		XferTimeout:      secs("OPENSHELL_XFER_TIMEOUT", 900),
		ChatSync:         secs("CHAT_SYNC_SECONDS", 5),
		SlotPoll:         time.Second,
		UploadTTL:        time.Duration(num("UPLOAD_TTL_HOURS", 24) * float64(time.Hour)),
		ProgressPoll:     secs("PROGRESS_POLL_SECONDS", 1),
		ProgressBeat:     5 * time.Second,
		ClientLease:      secs("CLIENT_LEASE_SECONDS", 60),
		LeasePoll:        time.Second,

		MaxUploadBytes: int64(num("MAX_UPLOAD_MB", 4096)) * 1024 * 1024,
		MaxParallel:    max(1, int(num("MAX_PARALLEL_SANDBOXES", 2))),
		Getenv:         getenv,
	}
	c.Providers = []Provider{
		{Name: "vertex", Profile: "vertex-express", OpenShell: "vertex", Env: "GOOGLE_CLOUD_API_KEY",
			Pi: "google-vertex", Models: GeminiModels, Default: defModel},
		{Name: "aistudio", Profile: "gemini-aistudio", OpenShell: "gemini", Env: "GEMINI_API_KEY",
			Pi: "google", Models: GeminiModels, Default: defModel},
		// Built-in pi provider (api.deepseek.com, OpenAI-compatible). Ids from
		// `pi --list-models deepseek` (pi 1.5.2).
		{Name: "deepseek", Profile: "deepseek", OpenShell: "deepseek", Env: "DEEPSEEK_API_KEY",
			Pi: "deepseek", Models: []string{"deepseek-flash", "deepseek-v4-pro"},
			Default: str("DEEPSEEK_DEFAULT_MODEL", "deepseek-flash")},
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("bad configuration: %s", strings.Join(errs, "; "))
	}
	return c, nil
}

// Provider returns the provider called name.
func (c *Config) Provider(name string) (Provider, bool) {
	for _, p := range c.Providers {
		if p.Name == name {
			return p, true
		}
	}
	return Provider{}, false
}

// ProviderNames in table order.
func (c *Config) ProviderNames() []string {
	out := make([]string, len(c.Providers))
	for i, p := range c.Providers {
		out[i] = p.Name
	}
	return out
}

// HasKey reports whether the provider's credential is set.
func (c *Config) HasKey(p Provider) bool { return c.Getenv(p.Env) != "" }

// Configured returns the providers that have a key, in table order.
func (c *Config) Configured() []Provider {
	var out []Provider
	for _, p := range c.Providers {
		if c.HasKey(p) {
			out = append(out, p)
		}
	}
	return out
}

// Options are the resolved settings of one task.
type Options struct {
	Profile  string `json:"profile"`
	Policy   string `json:"policy"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Thinking string `json:"thinking"` // "" = pi's default (null in JSON)
}

// Map returns the options as status.json fields (thinking null when unset).
func (o Options) Map() map[string]any {
	var thinking any
	if o.Thinking != "" {
		thinking = o.Thinking
	}
	return map[string]any{"profile": o.Profile, "policy": o.Policy, "provider": o.Provider,
		"model": o.Model, "thinking": thinking}
}

// Policies lists the policy names (policies/<name>.yaml).
func (c *Config) Policies() []string {
	files, _ := filepath.Glob(filepath.Join(c.PolicyDir, "*.yaml"))
	var out []string
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".yaml")
		if NameRE.MatchString(name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// Profiles returns every harness profile with its profile.json (empty when absent).
func (c *Config) Profiles() (map[string]map[string]any, error) {
	entries, err := os.ReadDir(c.HarnessDir)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]any{}
	for _, e := range entries {
		if e.IsDir() && NameRE.MatchString(e.Name()) {
			p, err := c.LoadProfile(e.Name())
			if err != nil {
				return nil, err
			}
			out[e.Name()] = p
		}
	}
	return out, nil
}

// ProfileNames lists the harness profiles, sorted.
func (c *Config) ProfileNames() []string {
	entries, _ := os.ReadDir(c.HarnessDir)
	var out []string
	for _, e := range entries {
		if e.IsDir() && NameRE.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// LoadProfile reads harness/<name>/profile.json.
func (c *Config) LoadProfile(name string) (map[string]any, error) {
	if st, err := os.Stat(filepath.Join(c.HarnessDir, name)); !NameRE.MatchString(name) || err != nil || !st.IsDir() {
		return nil, taskerr.New("unknown profile %s; available: %s", pyQuote(name), pyList(c.ProfileNames()))
	}
	data, err := os.ReadFile(filepath.Join(c.HarnessDir, name, "profile.json"))
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	var prof map[string]any
	if err := json.Unmarshal(data, &prof); err != nil {
		return nil, fmt.Errorf("harness/%s/profile.json: %w", name, err)
	}
	if prof == nil {
		prof = map[string]any{}
	}
	return prof, nil
}

func profStr(prof map[string]any, key string) string {
	s, _ := prof[key].(string)
	return s
}

// ResolveOptions applies request value > profile.json > env default, and validates.
func (c *Config) ResolveOptions(profile, policy, model, thinking, provider string) (Options, error) {
	if profile == "" {
		profile = c.DefaultProfile
	}
	prof, err := c.LoadProfile(profile)
	if err != nil {
		return Options{}, err
	}
	policy = firstOf(policy, profStr(prof, "policy"), "offline")
	provider = firstOf(provider, profStr(prof, "provider"), c.DefaultProvider)
	thinking = firstOf(thinking, profStr(prof, "thinking"))
	if !slices.Contains(c.Policies(), policy) {
		return Options{}, taskerr.New("unknown policy %s; available: %s", pyQuote(policy), pyList(c.Policies()))
	}
	p, ok := c.Provider(provider)
	if !ok {
		names := c.ProviderNames()
		sort.Strings(names)
		return Options{}, taskerr.New("provider must be one of %s", pyList(names))
	}
	if !c.HasKey(p) {
		return Options{}, taskerr.New("provider %s has no key (%s empty in .env)", pyQuote(provider), p.Env)
	}
	model = firstOf(model, profStr(prof, "model"), p.Default)
	if !slices.Contains(p.Models, model) {
		return Options{}, taskerr.New("model for provider %s must be one of %s", pyQuote(provider), pyList(p.Models))
	}
	if thinking != "" && !slices.Contains(ThinkingLevels, thinking) {
		return Options{}, taskerr.New("thinking must be one of %s", pyList(ThinkingLevels))
	}
	return Options{Profile: profile, Policy: policy, Provider: provider, Model: model, Thinking: thinking}, nil
}

func firstOf(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// pyQuote / pyList keep the error texts users and scripts already know ('x', ['a', 'b']).
func pyQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `\'`) + "'" }

func pyList(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = pyQuote(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// Summary is the `config` command / GET /config payload.
func (c *Config) Summary() (map[string]any, error) {
	profiles, err := c.Profiles()
	if err != nil {
		return nil, err
	}
	providers := map[string]any{}
	for _, p := range c.Providers {
		providers[p.Name] = map[string]any{"configured": c.HasKey(p), "models": p.Models, "default_model": p.Default}
	}
	var defModel any
	if p, ok := c.Provider(c.DefaultProvider); ok {
		defModel = p.Default
	}
	policies := c.Policies()
	if policies == nil {
		policies = []string{}
	}
	return map[string]any{"profiles": profiles, "policies": policies, "providers": providers,
		"default_provider": c.DefaultProvider, "default_model": defModel,
		"default_profile": c.DefaultProfile, "max_upload_mb": c.MaxUploadBytes / (1 << 20)}, nil
}
