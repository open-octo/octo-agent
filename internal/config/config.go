// Package config holds the user's persisted CLI defaults at
// ~/.octo/config.yml — a list of named model configurations plus global
// settings, so a fresh `octo` works without re-typing flags or
// re-exporting env vars every session.
//
// Precedence is resolved by the caller (cmd/octo): an explicit CLI flag beats
// this file, which beats the built-in default. API keys are read from the
// environment first; storing one here is opt-in and discouraged (it lands in
// plaintext, mode 0600), so callers fall back to the entry's APIKey only when
// the matching env var is empty.
//
// The file was previously ~/.octo/config.yaml with a single top-level
// provider/model pair. Load reads that legacy file (and legacy fields) when
// config.yml is absent, normalising it into a one-entry Models list; the
// first Save writes the new schema to config.yml and parks the legacy file
// as config.yaml.bak.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/open-octo/octo-agent/internal/datahome"
	"github.com/open-octo/octo-agent/internal/lockfile"
)

// ModelEntry is one model configuration: everything needed to build a sender
// for it. PR5 deleted the per-entry ReasoningEffort/ShowReasoning fields —
// reasoning is global now (Config.ReasoningEffort/Config.ShowReasoning).
// ModelEntry is kept as a projection type: EntryByModel returns it, with fields
// projected from (Endpoint, EndpointModel) — see projectToModelEntry.
type ModelEntry struct {
	// EndpointID identifies the deployment this projected entry came from.
	// It is runtime metadata, not part of either persisted config schema.
	EndpointID string `yaml:"-" json:"-"`
	Provider   string `yaml:"provider,omitempty"`
	Model      string `yaml:"model,omitempty"`
	// ContextWindow is the actual deployment limit for this endpoint/model
	// pair, in tokens. Zero leaves resolution to the built-in model table.
	ContextWindow int `yaml:"context_window,omitempty"`
	// Protocol ("anthropic" | "openai" | "openai-responses") is the wire format
	// for the Custom vendor, which has no registry-pinned protocol. Ignored for
	// named vendors.
	Protocol string `yaml:"protocol,omitempty"`
	// BaseURL is an optional endpoint override; empty uses the vendor default.
	BaseURL string `yaml:"base_url,omitempty"`
	// APIKey, when set, is a plaintext fallback used only if the provider's
	// env var is empty. Opt-in via `octo config` and stored mode 0600. Prefer
	// the env var.
	APIKey string `yaml:"api_key,omitempty"`
	// Headers are extra HTTP headers sent with every request to this entry's
	// endpoint. Projected from Endpoint.Headers — see projectToModelEntry.
	Headers map[string]string `yaml:"headers,omitempty"`
	// RPM and MaxConcurrency are the endpoint's rate limits, projected here so
	// sender construction sees them without re-reading the endpoint. See
	// Endpoint.RPM.
	RPM            int `yaml:"rpm,omitempty"`
	MaxConcurrency int `yaml:"max_concurrency,omitempty"`
	// ServerWebSearch declares DeepSeek's server-side deepseek_web_search tool
	// on this endpoint's requests. Projected from Endpoint.ServerWebSearch.
	ServerWebSearch bool `yaml:"server_web_search,omitempty"`
	// Vision controls whether tools may hand this model images (e.g. the
	// browser tool's screenshot). It is always recorded: predefined models get
	// their catalogue value at add time, custom models are answered by the user.
	// Set false for text-only models (e.g. qwen-plus) so image content isn't
	// sent and rejected. A legacy file with no `vision:` key is backfilled from
	// ModelSupportsVision at load (see UnmarshalYAML).
	Vision bool `yaml:"vision"`
}

// UnmarshalYAML backfills Vision for legacy config files written before the
// field existed. A non-pointer bool can't distinguish an absent key from an
// explicit `vision: false`, so a small probe detects presence: when the key is
// missing, the heuristic (ModelSupportsVision) supplies the value — matching the
// runtime behaviour those files had before — and the next Save records it.
func (e *ModelEntry) UnmarshalYAML(node *yaml.Node) error {
	type plain ModelEntry
	var p plain
	if err := node.Decode(&p); err != nil {
		return err
	}
	*e = ModelEntry(p)

	var probe struct {
		Vision *bool `yaml:"vision"`
	}
	if err := node.Decode(&probe); err != nil {
		return err
	}
	if probe.Vision == nil {
		e.Vision = ModelSupportsVision(e.Model)
	}
	return nil
}

// Endpoint is a user-configured channel: a bundle of models sharing one set
// of connection parameters (base_url + api_key + protocol). The two-level
// schema (endpoints → models) replaces the flat models list so the same model
// can be reached via multiple channels (e.g. an official vendor endpoint and
// a relay endpoint), which the flat list forbade ("Two entries may not share
// a model string", see ModelEntry). An Endpoint is referenced from Default /
// Lite / channel bindings via the composite id "<ID>::<model>".
type Endpoint struct {
	// ID is the unique identifier and the composite-id prefix. Must match
	// ^[a-zA-Z0-9_-]+$ and must not contain "::". Legacy entries migrated
	// from the flat schema get IDs of the form "legacy-<host>-<n>"; users
	// can rename them to anything friendly.
	ID string `yaml:"id"`
	// Name is the optional display name shown in the UI. May differ from ID.
	Name string `yaml:"name,omitempty"`
	// Provider is the vendor id ("anthropic" | "openai" | "custom" | ...).
	// Named vendors pin base_url/protocol via the registry; the "custom"
	// vendor requires an explicit BaseURL and Protocol.
	Provider string `yaml:"provider"`
	// BaseURL is the endpoint URL. Empty for named vendors uses the vendor
	// default; required for the "custom" vendor.
	BaseURL string `yaml:"base_url,omitempty"`
	// APIKey is a plaintext fallback used only if the provider's env var is
	// empty. Stored mode 0600. Prefer the env var.
	APIKey string `yaml:"api_key,omitempty"`
	// Protocol is the wire format ("anthropic" | "openai" | "openai-responses").
	// Only the "custom" vendor needs it set explicitly; named vendors pin it.
	Protocol string `yaml:"protocol,omitempty"`
	// Headers are extra HTTP headers sent with every request to this
	// endpoint's BaseURL. Applied after the client's built-in headers
	// (Content-Type/User-Agent/Authorization/x-api-key/anthropic-version), so
	// a key here overrides the built-in value — lets a reverse-proxy gateway
	// that requires a non-standard auth header take over from the client
	// default. Values are static plaintext; no env-var interpolation.
	Headers map[string]string `yaml:"headers,omitempty"`
	// RPM caps how many provider calls octo starts against this endpoint per
	// rolling 60-second window; MaxConcurrency caps how many may be in flight
	// at once. Retries within one call don't spend a second permit, so a call
	// that keeps failing can put up to retry.Default().MaxAttempts requests on
	// the wire against one permit.
	// Zero (the default) means unlimited. Both gate every caller sharing the
	// endpoint — main loop, sub-agents, workflows, title generation, the
	// vision helper — so a free-tier quota holds no matter how many of them
	// run at once. There is no UI for these: hand-edit config.yml.
	RPM            int `yaml:"rpm,omitempty"`
	MaxConcurrency int `yaml:"max_concurrency,omitempty"`
	// ServerWebSearch declares DeepSeek's server-side deepseek_web_search tool
	// on this endpoint's requests. Only effective for a DeepSeek endpoint on the
	// official host with the deepseek-flash model — see
	// ServerWebSearchEligible. Hand-editable and shown in the endpoint editor;
	// takes effect on the next turn, no restart.
	ServerWebSearch bool `yaml:"server_web_search,omitempty"`
	// Models is the list of models offered through this endpoint. Each
	// carries its own Vision flag (model-level capability, not endpoint-level).
	Models []EndpointModel `yaml:"models"`
}

// EndpointModel is one model entry under an Endpoint.
type EndpointModel struct {
	// Model is the model id sent to the API (e.g. claude-sonnet-4-6).
	Model string `yaml:"model"`
	// ContextWindow overrides the published model limit for this specific
	// deployment. Values below the configured floor are ignored at runtime.
	ContextWindow int `yaml:"context_window,omitempty"`
	// Vision reports whether this model accepts image input. It is a
	// model-level capability: the same endpoint may expose a vision model
	// and a text-only model side by side.
	Vision bool `yaml:"vision"`
}

// EffectiveContextWindow returns a usable per-model override. Hand-edited
// invalid values are treated as absent so serve does not operate with a tiny
// window when config.Load is used without an explicit Validate call.
func (e ModelEntry) EffectiveContextWindow() int {
	if e.ContextWindow < MinFallbackContextWindow {
		return 0
	}
	return e.ContextWindow
}

// CompositeID returns the "<ID>::<Model>" reference for this endpoint+model.
// Used by Default / Lite / channel bindings. The caller is responsible for
// ensuring the model exists under this endpoint.
func (e Endpoint) CompositeID(model string) string {
	return e.ID + "::" + model
}

// MinFallbackContextWindow is the floor for fallback_context_window. It exists
// to catch the unit mistake (writing 32 to mean 32k), which would otherwise put
// the compaction trigger below a single message. Not a claim about real models.
const MinFallbackContextWindow = 1000

// Config is the persisted set of CLI defaults. Every field is optional; a
// missing file (or a missing field) leaves the zero value, and the caller
// substitutes its built-in default.
type Config struct {
	// Endpoints is the authoritative list of user-configured channels (the
	// two-level schema). Each bundles shared connection params and a list of
	// models. PR5 flipped the write path: Save emits this field, and the
	// legacy flat Models/DefaultModel/LiteModel fields are deleted from the
	// runtime struct (only fileConfig.Models survives as a Load-only
	// intermediate for reading old files).
	Endpoints []Endpoint `yaml:"endpoints,omitempty"`
	// Default is the composite id "<endpoint_id>::<model>" selecting the
	// endpoint+model used when nothing else picks one. Empty falls back to
	// the first endpoint's first model (see ResolveDefault).
	Default string `yaml:"default,omitempty"`
	// Lite is the composite id for the compaction lite model. Empty means
	// there is no lite model: compaction and title generation run on the
	// session's primary model. Nothing is inferred from the vendor.
	Lite string `yaml:"lite,omitempty"`
	// VisionHelper is the composite id (or bare model name) of a vision-capable
	// model that describes images on behalf of a text-only primary model. Empty
	// disables the feature: images keep the historical refusal/path-note
	// treatment. The referenced model must exist under some endpoint AND carry
	// Vision: true — see ResolveVisionHelper, which is the only sanctioned way
	// to read this field.
	VisionHelper string `yaml:"vision_helper,omitempty"`

	PermissionMode string `yaml:"permission_mode,omitempty"`
	// Coauthor, when true, instructs the agent to append a Co-authored-by line
	// to every git commit message it writes. Default is true (enabled).
	Coauthor *bool `yaml:"coauthor,omitempty"`
	// AccessKey is the shared secret for Web UI / API authentication.
	// When empty, `octo serve` falls back to OCTO_ACCESS_KEY env var or
	// generates a random key on startup.
	AccessKey string `yaml:"access_key,omitempty"`
	// CompactAutoPct is the auto-compaction threshold as a percentage of the
	// model's context window (0–100). When CompactThreshold == 0, the agent
	// compacts once the context exceeds this share of the window. Zero means
	// the built-in default (75%).
	CompactAutoPct int `yaml:"compact_auto_pct,omitempty"`
	// FallbackContextWindow is the context window (in tokens) assumed for a
	// model whose name matches no entry in the built-in table — a self-hosted
	// or renamed model, where the built-in 128k guess may be far larger than
	// what the serving process was actually started with. Zero means the
	// built-in default. A model that DOES match the table keeps the table's
	// value; this never overrides a known model.
	FallbackContextWindow int `yaml:"fallback_context_window,omitempty"`
	// Tools holds opt-in tooling behaviour (Tool Search for MCP, etc.). A
	// missing block leaves the built-in defaults.
	Tools ToolsConfig `yaml:"tools,omitempty"`
	// ReasoningEffort is the unified reasoning intensity ("low" | "medium" |
	// "high" | "off"). PR5 removed per-entry reasoning — this is the only
	// place reasoning effort is stored. Per-session overrides via /thinking
	// are runtime-only and not persisted here.
	ReasoningEffort string `yaml:"reasoning_effort,omitempty"`
	// ShowReasoning is the global default for whether a reasoning model's
	// thinking trace is surfaced. PR5 removed per-entry overrides.
	ShowReasoning *bool `yaml:"show_reasoning,omitempty"`
	// Browser configures the built-in browser automation backend.
	Browser BrowserConfig `yaml:"browser,omitempty"`
	// Goal configures the session-goal feature (/goal and the goal tools).
	Goal GoalConfig `yaml:"goal,omitempty"`
	// MemoryBackend optionally configures an external semantic memory
	// service (hindsight, mem0, or agentmemory). Empty Type means disabled — this
	// is separate from and does not affect the built-in MEMORY.md layer.
	MemoryBackend MemoryBackendConfig `yaml:"memory_backend,omitempty"`
	// WorkspaceDir sets the default working directory new web sessions are
	// created with. Empty (default) resolves to ~/Octo (see
	// tools.ResolveWorkspaceDir); anything else is used as a literal path,
	// letting the user override the global default explicitly. Does not
	// affect CLI/TUI sessions or the server's own cwd, and composes with the
	// per-session working_dir override.
	WorkspaceDir string `yaml:"workspace_dir,omitempty"`
	// Language persists the user's UI language preference ("en" | "zh").
	// Empty means the default (English).
	Language string `yaml:"language,omitempty"`
	// Trash configures the file recycle bin (agent-issued deletes and
	// overwrites are staged there for recovery).
	Trash TrashConfig `yaml:"trash,omitempty"`
	// Uploads configures age-out for web/IM attachment files (~/.octo/uploads
	// and IM-channel temp attachments).
	Uploads UploadsConfig `yaml:"uploads,omitempty"`
	// Notify controls whether the TUI sends a desktop notification when a turn
	// completes and is waiting for input (Ghostty / iTerm2 / Kitty forward the
	// OSC sequence to the OS; other terminals fall back to the terminal bell).
	// nil means the built-in default (enabled).
	Notify *bool `yaml:"notify,omitempty"`
	// TerminalTitle controls whether the TUI sets the terminal tab/window title
	// (via OSC 2) to the session name on startup. nil means the built-in default
	// (enabled).
	TerminalTitle *bool `yaml:"terminal_title,omitempty"`
	// UpdateCheck controls octo's only outbound request that isn't a model
	// call: the latest-release lookup against GitHub (see internal/upgrade).
	// nil means the built-in default (enabled). Setting it false silences
	// every automatic check — the web version badge and the desktop shell's
	// daily poll — so an install makes no network request of its own. An
	// explicitly invoked `octo upgrade` (or the tray's "Check for updates…")
	// still reaches out: typing the command is the consent.
	UpdateCheck *bool `yaml:"update_check,omitempty"`
	// OnboardAttempted is the LEGACY location of the soul_setup nudge marker.
	// It is only READ now (see the package-level OnboardAttempted /
	// MarkOnboardAttempted, which use the standalone ~/.octo/.onboard_attempted
	// file so a config.yml rewrite can't clobber it — #1660). Kept as a field
	// so installs that recorded it in config.yml before the marker file existed
	// still count as attempted; nothing writes it anymore.
	OnboardAttempted bool `yaml:"onboard_attempted,omitempty"`
	// Agents groups agent-profile-related settings (curated expert visibility).
	Agents AgentsConfig `yaml:"agents,omitempty"`
}

// AgentsConfig groups agent-profile-related settings under the `agents:` block.
type AgentsConfig struct {
	// DisabledDefaults lists curated expert-agent IDs the user has hidden from
	// the gallery. Hidden, not deleted — the underlying
	// ~/.octo/agents-default/<id>.md is untouched and can be re-shown.
	DisabledDefaults []string `yaml:"disabled_defaults,omitempty"`
}

// TrashConfig configures the file recycle bin.
type TrashConfig struct {
	// OverwriteBackup stages a copy of a file into the trash before write_file
	// or edit_file overwrites it, so an overwrite that destroys uncommitted
	// work is recoverable. Files that are tracked by git and clean are skipped
	// regardless — git already holds a recoverable copy. nil means the default
	// (enabled).
	OverwriteBackup *bool `yaml:"overwrite_backup,omitempty"`
	// RetentionDays ages out trash entries older than this at startup. 0 means
	// the default (14); a negative value disables the age-out.
	RetentionDays int `yaml:"retention_days,omitempty"`
	// MaxSizeMB caps the trash: once it exceeds this, the oldest entries are
	// evicted at startup until it's back under. 0 means the default (10240 =
	// 10 GiB); a negative value disables the cap.
	MaxSizeMB int `yaml:"max_size_mb,omitempty"`
}

// OverwriteBackupEnabled reports whether write/edit overwrites are staged into
// the trash first (default true).
func (c *Config) OverwriteBackupEnabled() bool {
	return c.Trash.OverwriteBackup == nil || *c.Trash.OverwriteBackup
}

// NotifyEnabled controls whether the TUI sends a desktop notification when a
// turn completes (default true).
func (c *Config) NotifyEnabled() bool {
	return c.Notify == nil || *c.Notify
}

// TerminalTitleEnabled controls whether the TUI sets the terminal tab/window
// title to the session name on startup (default true).
func (c *Config) TerminalTitleEnabled() bool {
	return c.TerminalTitle == nil || *c.TerminalTitle
}

// TrashRetention returns how long entries are kept before age-out (default 14
// days; a negative config value disables it, returning 0).
func (c *Config) TrashRetention() time.Duration {
	switch {
	case c.Trash.RetentionDays == 0:
		return 14 * 24 * time.Hour
	case c.Trash.RetentionDays < 0:
		return 0
	default:
		return time.Duration(c.Trash.RetentionDays) * 24 * time.Hour
	}
}

// TrashMaxBytes returns the trash size cap in bytes (default 10 GiB; a negative
// config value disables it, returning 0).
func (c *Config) TrashMaxBytes() int64 {
	switch {
	case c.Trash.MaxSizeMB == 0:
		return 10240 * 1024 * 1024
	case c.Trash.MaxSizeMB < 0:
		return 0
	default:
		return int64(c.Trash.MaxSizeMB) * 1024 * 1024
	}
}

// UploadsConfig configures the age-out of files received as attachments —
// web uploads and IM-channel images/documents.
type UploadsConfig struct {
	// RetentionDays ages out attachment files older than this at startup. 0
	// means the default (30); a negative value disables the age-out.
	RetentionDays int `yaml:"retention_days,omitempty"`
}

// UploadsRetention returns how long attachment files are kept before age-out
// (default 30 days; a negative config value disables it, returning 0).
func (c *Config) UploadsRetention() time.Duration {
	switch {
	case c.Uploads.RetentionDays == 0:
		return 30 * 24 * time.Hour
	case c.Uploads.RetentionDays < 0:
		return 0
	default:
		return time.Duration(c.Uploads.RetentionDays) * 24 * time.Hour
	}
}

// GoalConfig configures session goals (persistent objectives the agent keeps
// pursuing across turns).
type GoalConfig struct {
	// Enabled gates the /goal surface and the get_goal/create_goal/
	// update_goal tools. nil means enabled — the feature is inert until a
	// goal is explicitly created, so there is no default-behavior change.
	Enabled *bool `yaml:"enabled,omitempty"`
}

// GoalEnabled reports whether the session-goal feature is on (default true).
func (c *Config) GoalEnabled() bool {
	return c.Goal.Enabled == nil || *c.Goal.Enabled
}

// MemoryBackendConfig configures an optional external semantic memory
// backend. Exactly one of hindsight/mem0/agentmemory can be active at a time.
type MemoryBackendConfig struct {
	// Type selects the backend: "hindsight", "mem0", or "agentmemory". Empty
	// disables the feature.
	Type string `yaml:"type,omitempty"`
	// BaseURL is the backend's REST endpoint, e.g. http://localhost:8888.
	BaseURL string `yaml:"base_url,omitempty"`
	// APIKey is optional; required by some backends (mem0 by default),
	// optional for others (hindsight, agentmemory default to no auth).
	APIKey string `yaml:"api_key,omitempty"`
	// Namespace scopes stored/recalled memories (hindsight bank_id, mem0
	// user_id, agentmemory project). Defaults to "default" when empty.
	Namespace string `yaml:"namespace,omitempty"`
	// Mode selects between deployment variants of the same Type. Meaningful for
	// "mem0" and "hindsight": "cloud" talks to the vendor's hosted Platform API
	// (auto-filling its fixed base_url) instead of a self-hosted server — see the
	// memory-backends guide. Ignored by other backend types.
	Mode string `yaml:"mode,omitempty"`
	// AutoRecall, when true, automatically calls Recall with the user's
	// message before every turn and injects the result as context —
	// independent of the memory_recall tool, which stays available either
	// way. Off by default: it adds a bounded synchronous delay to every turn
	// once a backend is configured.
	AutoRecall bool `yaml:"auto_recall,omitempty"`
}

// MemoryBackendEnabled reports whether an external memory backend is
// configured.
func (c *Config) MemoryBackendEnabled() bool {
	return c.MemoryBackend.Type != ""
}

// BrowserConfig configures how the browser tool connects to Chrome.
type BrowserConfig struct {
	// AttachRunning attaches to the user's already-running Chrome (discovered via
	// its default profile's DevToolsActivePort), reusing the logged-in session
	// without relaunching. Requires that Chrome was started with remote
	// debugging enabled.
	AttachRunning bool `yaml:"attach_running,omitempty"`
	// ConnectPort attaches to a Chrome already running with
	// --remote-debugging-port=<port> via the /json HTTP endpoint. Use when the
	// port is known and that endpoint is served.
	ConnectPort int `yaml:"connect_port,omitempty"`
	// UserDataDir is the Chrome profile dir to attach to when AttachRunning is
	// set — its DevToolsActivePort is read to reach the logged-in session.
	UserDataDir string `yaml:"user_data_dir,omitempty"`
	// ExecPath overrides Chrome executable auto-detection (used to locate Chrome
	// for the availability probe).
	ExecPath string `yaml:"exec_path,omitempty"`
	// DownloadDir is where captured downloads are written. Empty uses a temp dir.
	DownloadDir string `yaml:"download_dir,omitempty"`
}

// EffectiveShowReasoning resolves the effective show-reasoning flag for a
// model entry. The entry-level value overrides the global default; when both
// are unset the built-in default is enabled (true).
func (c Config) EffectiveShowReasoning(entry *bool) bool {
	if entry != nil {
		return *entry
	}
	if c.ShowReasoning != nil {
		return *c.ShowReasoning
	}
	return true
}

// EffectiveCoauthor resolves whether commits should get a Co-authored-by
// line: the OCTO_COAUTHOR env var when set, else the config value, else the
// built-in default (true). Mirrors cmd/octo's CLI-only resolveCoauthor
// (which layers a --no-coauthor flag ahead of this same precedence) so every
// caller — CLI or server — resolves the config/env layers identically.
func (c Config) EffectiveCoauthor() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OCTO_COAUTHOR"))) {
	case "0", "false", "off", "no":
		return false
	case "1", "true", "on", "yes":
		return true
	}
	if c.Coauthor != nil {
		return *c.Coauthor
	}
	return true
}

// EffectiveFallbackContextWindow resolves the window assumed for models the
// built-in table doesn't know: OCTO_FALLBACK_CONTEXT_WINDOW when set, else the
// config value, else 0 — which leaves the agent's own built-in default in
// place. Mirrors EffectiveCoauthor: every caller, CLI or server, resolves the
// env and config layers identically, so a value that works under `octo` works
// under `octo serve` (which loads ~/.octo/serve.env into the environment
// before reading any of this).
//
// A value below MinFallbackContextWindow is dropped rather than honored — it is
// the unit mistake (32 meaning 32k), and 32 tokens would put the compaction
// trigger below a single message. A rejected layer falls through to the next
// rather than disabling the feature, so a bad env var still leaves the config
// file's value in force.
//
// Returns the reasons alongside the value because Validate never sees the
// environment, and Load never calls Validate — without this the only report of
// a bad value would be `octo doctor`.
func (c Config) EffectiveFallbackContextWindow() (int, []string) {
	var problems []string
	reject := func(src string, n int) {
		problems = append(problems, fmt.Sprintf("ignoring %s %d — the value is in tokens, so 32k is 32000, not 32", src, n))
	}
	if env := strings.TrimSpace(os.Getenv("OCTO_FALLBACK_CONTEXT_WINDOW")); env != "" {
		switch n, err := strconv.Atoi(env); {
		case err != nil:
			problems = append(problems, fmt.Sprintf("ignoring OCTO_FALLBACK_CONTEXT_WINDOW %q — not a number", env))
		case n < 0:
			problems = append(problems, fmt.Sprintf("ignoring OCTO_FALLBACK_CONTEXT_WINDOW %d — negative", n))
		case n == 0: // explicit zero means "unset"; fall through to the file
		case n < MinFallbackContextWindow:
			reject("OCTO_FALLBACK_CONTEXT_WINDOW", n)
		default:
			return n, problems
		}
	}
	switch {
	case c.FallbackContextWindow < 0:
		problems = append(problems, fmt.Sprintf("ignoring fallback_context_window %d — negative", c.FallbackContextWindow))
	case c.FallbackContextWindow == 0:
	case c.FallbackContextWindow < MinFallbackContextWindow:
		reject("fallback_context_window", c.FallbackContextWindow)
	default:
		return c.FallbackContextWindow, problems
	}
	return 0, problems
}

// UpdateCheckEnabled reports whether automatic latest-release lookups are
// allowed. Missing config means the built-in default (true). There is no env
// layer — unlike EffectiveCoauthor, this is a single stored preference, so
// the config file is the only place it can be set.
func (c Config) UpdateCheckEnabled() bool {
	if c.UpdateCheck != nil {
		return *c.UpdateCheck
	}
	return true
}

// ModelVision reports whether the named model accepts image content. When the
// model matches a configured entry, its recorded Vision value is authoritative
// (Load backfills legacy entries, so it is always set). A model not present in
// the config — e.g. a bare `octo --model X` — falls back to the heuristic.
//
// PR5: scans c.Endpoints instead of the deleted c.Models. A bare model name
// matches the first endpoint whose Models contains it; a composite id
// "<endpoint>::<model>" matches only that endpoint.
func (c Config) ModelVision(model string) bool {
	if endpointID, modelName, ok := splitCompositeID(model); ok {
		for _, ep := range c.Endpoints {
			if ep.ID != endpointID {
				continue
			}
			for _, m := range ep.Models {
				if m.Model == modelName {
					return m.Vision
				}
			}
		}
		return ModelSupportsVision(modelName)
	}
	for _, ep := range c.Endpoints {
		for _, m := range ep.Models {
			if m.Model == model {
				return m.Vision
			}
		}
	}
	return ModelSupportsVision(model)
}

// ModelSupportsVision is a best-effort guess at whether a model id accepts
// image input, used when an entry doesn't set Vision explicitly so vision
// tracks the model automatically. It errs toward true (most frontier chat
// models are multimodal); only well-known text-only families return false. An
// explicit vision marker (e.g. qwen-vl) wins over its text-only family. The
// heuristic is necessarily incomplete — ModelEntry.Vision is the override.
func ModelSupportsVision(model string) bool {
	m := strings.ToLower(model)
	for _, mark := range []string{"-vl", "vl-", "vision", "-omni", "gpt-4o", "gpt-4.1", "claude-3", "claude-4", "claude-opus", "claude-sonnet", "claude-haiku", "gemini", "pixtral", "llava", "internvl"} {
		if strings.Contains(m, mark) {
			return true
		}
	}
	for _, textOnly := range []string{"qwen", "deepseek", "kimi", "moonshot", "baichuan", "ernie", "glm-", "spark", "abab", "yi-", "longcat"} {
		if strings.Contains(m, textOnly) {
			return false
		}
	}
	return true
}

// ToolsConfig groups per-tool behaviour knobs under the `tools:` block.
type ToolsConfig struct {
	// ToolSearch defers MCP tool schemas behind a search/describe/call bridge.
	ToolSearch ToolSearchConfig `yaml:"tool_search,omitempty"`
	// Computer gates the experimental desktop computer-use tool.
	Computer ComputerConfig `yaml:"computer,omitempty"`
	// DisabledSkills lists skill names the user has toggled off. Disabled skills
	// are hidden from the model (not injected into the system prompt) and from
	// the UI, but remain on disk.
	DisabledSkills []string `yaml:"disabled_skills,omitempty"`
	// SubAgentMaxConcurrency caps how many sub-agents one session runs at
	// once. Zero means the built-in default (16).
	SubAgentMaxConcurrency int `yaml:"sub_agent_max_concurrency,omitempty"`
	// WebMaxConcurrency caps how many web_fetch / web_search calls run at once
	// across the whole process, sub-agents included. Zero means unlimited.
	WebMaxConcurrency int `yaml:"web_max_concurrency,omitempty"`
}

// ToolSearchConfig mirrors the documented tools.tool_search block. Empty fields
// fall back to the tools-package defaults (auto / 10%).
type ToolSearchConfig struct {
	// Enabled is "auto" (default), "on", or "off".
	Enabled string `yaml:"enabled,omitempty"`
	// ThresholdPct is the auto-mode activation threshold as a percent of the
	// model's context window.
	ThresholdPct int `yaml:"threshold_pct,omitempty"`
}

// ComputerConfig mirrors the tools.computer block. The tool drives the real
// desktop (mouse/keyboard/AX), so it ships dark: Enabled is "off" (default)
// or "on". See dev-docs/agentic-computer-use-design.md.
type ComputerConfig struct {
	// Enabled is "off" (default) or "on".
	Enabled string `yaml:"enabled,omitempty"`
}

// DefaultEntry returns the entry matching cfg.Default (composite id), falling
// back to the first endpoint's first model, or a zero ModelEntry when none are
// configured.
//
// PR5: scans Endpoints instead of the deleted Models. This function is
// slated for removal in Slice 2.1 (replaced by ResolveDefault + projectToModelEntry);
// kept for now so callsites that still read ModelEntry keep working during
// the migration.
func (c Config) DefaultEntry() ModelEntry {
	if e, ok := c.EntryByModel(c.Default); ok {
		return e
	}
	for _, ep := range c.Endpoints {
		for _, m := range ep.Models {
			return projectToModelEntry(ep, m)
		}
	}
	return ModelEntry{}
}

// projectToModelEntry projects an (Endpoint, EndpointModel) pair into the
// flat ModelEntry shape that sender-building code (cachedSenderForEntry,
// buildSender) still reads. Provider/BaseURL/APIKey/Protocol come from the
// Endpoint; Model/Vision come from the EndpointModel. PR5 added this helper
// because Config.Models is deleted — callers that previously read a flat
// ModelEntry from c.Models now read this projection from c.Endpoints.
func projectToModelEntry(ep Endpoint, m EndpointModel) ModelEntry {
	return ModelEntry{
		EndpointID:      ep.ID,
		Provider:        ep.Provider,
		Model:           m.Model,
		ContextWindow:   m.ContextWindow,
		BaseURL:         ep.BaseURL,
		APIKey:          ep.APIKey,
		Protocol:        ep.Protocol,
		Headers:         ep.Headers,
		Vision:          m.Vision,
		ServerWebSearch: ep.ServerWebSearch,

		RPM:            ep.RPM,
		MaxConcurrency: ep.MaxConcurrency,
	}
}

// maxRateLimitValue bounds Endpoint.RPM / Endpoint.MaxConcurrency. Far above
// any real provider quota, low enough that a mistyped extra digit is caught
// before it sizes an allocation.
const maxRateLimitValue = 100000

// EntryFor projects an endpoint + one of its models into a ModelEntry. It is
// the exported face of projectToModelEntry, for callers outside this package
// that resolved the pair themselves (ParseModelFlag) and would otherwise
// hand-copy the fields — which is how Headers came to be missing from the IM
// /model path until the rate-limit fields were added beside it.
func EntryFor(ep Endpoint, m EndpointModel) ModelEntry {
	return projectToModelEntry(ep, m)
}

// Validate reports semantic problems in a config that already parsed cleanly —
// issues Load tolerates by falling back silently (a mistyped Default, a
// duplicated or half-filled entry) but which usually mean a hand edit went
// wrong. It returns a human-readable list; empty means the config is usable. A
// config with no endpoints (the valid pre-onboarding state) reports nothing.
//
// PR5 lifted the "pure new schema" guard from PR1 — Config.Models is deleted,
// so every config is on the new schema now. Endpoint-level checks always run:
// id uniqueness/legality, each endpoint has at least one model, model names
// non-empty, no duplicate models within one endpoint, Default/Lite composite
// ids resolve. Global scalar fields with a bounded value set are value-checked
// too (permission_mode, reasoning_effort, compact_auto_pct, language,
// tools.tool_search.enabled/threshold_pct, memory_backend.type/base_url), so a
// hand edit that bypasses the CLI/API write-path validation still shows up in
// `octo doctor` and the post-edit config guard.
func (c Config) Validate() []string {
	var problems []string

	// Global scalar fields with a bounded value set (permission_mode /
	// reasoning_effort moved here from per-model in PR5; language, the
	// tool_search knobs and memory_backend were always global). Their write-path
	// entries — CLI flags and the server PUT handlers — reject a bad value, but a
	// hand edit of config.yml bypasses those and then falls back silently at
	// runtime. Check the value legality here so `octo doctor` and the post-edit
	// config guard surface a typo. These run regardless of endpoints (a config
	// may carry only global settings pre-onboarding), so they sit before the
	// no-endpoints early return below. The accepted sets mirror those write-path
	// entries; config is a leaf package, so the literals are spelled out rather
	// than imported from permission/ or memorybackend/ (which would cycle). Bool
	// and free-form string fields need no check: a bad bool fails YAML decode
	// (caught by Load), and a free-form string (access_key, paths, namespaces)
	// has nothing to validate against.
	if pm := strings.ToLower(strings.TrimSpace(c.PermissionMode)); pm != "" &&
		pm != "interactive" && pm != "auto" && pm != "strict" {
		problems = append(problems, fmt.Sprintf("permission_mode %q is not one of interactive, auto, strict", c.PermissionMode))
	}
	// "off" stays accepted here for Configs constructed in memory; anything
	// arriving through Load never carries it (normalize maps it to "").
	if re := strings.ToLower(strings.TrimSpace(c.ReasoningEffort)); re != "" &&
		re != "off" && re != "low" && re != "medium" && re != "high" && re != "xhigh" && re != "max" {
		problems = append(problems, fmt.Sprintf("reasoning_effort %q is not one of off, low, medium, high, xhigh, max", c.ReasoningEffort))
	}
	if c.CompactAutoPct < 0 || c.CompactAutoPct > 100 {
		problems = append(problems, fmt.Sprintf("compact_auto_pct %d is out of range (0–100; 0 means the built-in default)", c.CompactAutoPct))
	}
	// No upper bound: million-token windows are real. The floor rejects the
	// mistake that actually happens — writing "32" for 32k, which would put the
	// compaction trigger below a single message.
	if c.FallbackContextWindow < 0 {
		problems = append(problems, fmt.Sprintf("fallback_context_window %d is negative (0 means the built-in default)", c.FallbackContextWindow))
	} else if c.FallbackContextWindow > 0 && c.FallbackContextWindow < MinFallbackContextWindow {
		problems = append(problems, fmt.Sprintf("fallback_context_window %d is below the %d-token floor — the value is in tokens, so 32k is 32000, not 32", c.FallbackContextWindow, MinFallbackContextWindow))
	}
	if lang := strings.ToLower(strings.TrimSpace(c.Language)); lang != "" && lang != "en" && lang != "zh" {
		problems = append(problems, fmt.Sprintf("language %q is not one of en, zh", c.Language))
	}
	if ts := strings.ToLower(strings.TrimSpace(c.Tools.ToolSearch.Enabled)); ts != "" && ts != "auto" && ts != "on" && ts != "off" {
		problems = append(problems, fmt.Sprintf("tools.tool_search.enabled %q is not one of auto, on, off", c.Tools.ToolSearch.Enabled))
	}
	if cu := strings.ToLower(strings.TrimSpace(c.Tools.Computer.Enabled)); cu != "" && cu != "on" && cu != "off" {
		problems = append(problems, fmt.Sprintf("tools.computer.enabled %q is not one of on, off", c.Tools.Computer.Enabled))
	}
	if pct := c.Tools.ToolSearch.ThresholdPct; pct < 0 || pct > 100 {
		problems = append(problems, fmt.Sprintf("tools.tool_search.threshold_pct %d is out of range (0–100; 0 means the built-in default)", pct))
	}
	if n := c.Tools.SubAgentMaxConcurrency; n < 0 || n > maxRateLimitValue {
		problems = append(problems, fmt.Sprintf("tools.sub_agent_max_concurrency %d is out of range (0–%d; 0 means the built-in default)", n, maxRateLimitValue))
	}
	if n := c.Tools.WebMaxConcurrency; n < 0 || n > maxRateLimitValue {
		problems = append(problems, fmt.Sprintf("tools.web_max_concurrency %d is out of range (0–%d; 0 means unlimited)", n, maxRateLimitValue))
	}
	// memory_backend: an empty Type disables the feature (nothing to check).
	// When set, Type must be a known backend and base_url is required — except
	// in "cloud" mode for backends that auto-fill a fixed hosted URL (mem0 and
	// hindsight), which mirrors memorybackend.New.
	if mt := strings.ToLower(strings.TrimSpace(c.MemoryBackend.Type)); mt != "" {
		if mt != "hindsight" && mt != "mem0" && mt != "agentmemory" {
			problems = append(problems, fmt.Sprintf("memory_backend.type %q is not one of hindsight, mem0, agentmemory", c.MemoryBackend.Type))
		}
		cloudAutoFill := strings.ToLower(strings.TrimSpace(c.MemoryBackend.Mode)) == "cloud" && (mt == "mem0" || mt == "hindsight")
		if c.MemoryBackend.BaseURL == "" && !cloudAutoFill {
			problems = append(problems, "memory_backend.base_url is required when memory_backend.type is set")
		}
	}

	if len(c.Endpoints) == 0 {
		return problems
	}
	seenEndpointID := make(map[string]bool, len(c.Endpoints))
	for i, ep := range c.Endpoints {
		if strings.TrimSpace(ep.ID) == "" {
			problems = append(problems, fmt.Sprintf("endpoints[%d] has no id", i))
		} else if !isValidEndpointID(ep.ID) {
			problems = append(problems, fmt.Sprintf("endpoint id %q contains illegal chars (allowed: a-z A-Z 0-9 _ -, and no \"::\")", ep.ID))
		}
		if seenEndpointID[ep.ID] {
			problems = append(problems, fmt.Sprintf("duplicate endpoint id %q", ep.ID))
		}
		seenEndpointID[ep.ID] = true

		if len(ep.Models) == 0 {
			problems = append(problems, fmt.Sprintf("endpoint %q has no models", ep.ID))
		}
		// The rate-limit knobs have no UI — a hand edit is the only way in, so
		// a bad value has nothing else to catch it. The upper bound matters
		// because rpm sizes an allocation in the limiter: a stray extra digit
		// shouldn't ask for gigabytes.
		if ep.RPM < 0 || ep.RPM > maxRateLimitValue {
			problems = append(problems, fmt.Sprintf("endpoint %q has an out-of-range rpm (%d; 0–%d, where 0 means unlimited)", ep.ID, ep.RPM, maxRateLimitValue))
		}
		if ep.MaxConcurrency < 0 || ep.MaxConcurrency > maxRateLimitValue {
			problems = append(problems, fmt.Sprintf("endpoint %q has an out-of-range max_concurrency (%d; 0–%d, where 0 means unlimited)", ep.ID, ep.MaxConcurrency, maxRateLimitValue))
		}
		seenModel := make(map[string]bool, len(ep.Models))
		for j, m := range ep.Models {
			if strings.TrimSpace(m.Model) == "" {
				problems = append(problems, fmt.Sprintf("endpoint %q models[%d] has no model name", ep.ID, j))
				continue
			}
			if seenModel[m.Model] {
				problems = append(problems, fmt.Sprintf("duplicate model %q in endpoint %q", m.Model, ep.ID))
			}
			seenModel[m.Model] = true
			if m.ContextWindow < 0 {
				problems = append(problems, fmt.Sprintf("endpoint %q model %q has a negative context_window %d", ep.ID, m.Model, m.ContextWindow))
			} else if m.ContextWindow > 0 && m.ContextWindow < MinFallbackContextWindow {
				problems = append(problems, fmt.Sprintf("endpoint %q model %q context_window %d is below the %d-token floor — the value is in tokens, so 32k is 32000, not 32", ep.ID, m.Model, m.ContextWindow, MinFallbackContextWindow))
			}
		}

		for k := range ep.Headers {
			if strings.TrimSpace(k) == "" {
				problems = append(problems, fmt.Sprintf("endpoint %q has a header with an empty name", ep.ID))
			}
		}
	}

	// Default/Lite composite-id resolution.
	if c.Default != "" {
		if _, _, ok := c.resolveCompositeID(c.Default); !ok {
			problems = append(problems, fmt.Sprintf("default %q does not resolve to any endpoint+model", c.Default))
		}
	}
	if c.Lite != "" {
		if _, _, ok := c.resolveCompositeID(c.Lite); !ok {
			problems = append(problems, fmt.Sprintf("lite %q does not resolve to any endpoint+model", c.Lite))
		}
	}
	// vision_helper must land on a model that can actually see. Unlike
	// Default/Lite this is checked through ResolveVisionHelper so the Vision
	// flag is part of the verdict: a text-only model here would leave the
	// feature silently dead at runtime.
	if c.VisionHelper != "" {
		if _, ok := c.ResolveVisionHelper(); !ok {
			problems = append(problems, fmt.Sprintf("vision_helper %q does not resolve to a vision-capable endpoint model%s", c.VisionHelper, c.visionModelHint()))
		}
	}
	return problems
}

// visionModelHint lists the composite ids of every vision-capable model in the
// config, for the vision_helper validation message. Returns "" when there are
// none — the message then just states the failure rather than trailing an
// empty "available:" list.
func (c Config) visionModelHint() string {
	var ids []string
	for _, ep := range c.Endpoints {
		for _, m := range ep.Models {
			if m.Vision {
				ids = append(ids, ep.CompositeID(m.Model))
			}
		}
	}
	if len(ids) == 0 {
		return " (no vision-capable model is configured)"
	}
	return " (available: " + strings.Join(ids, ", ") + ")"
}

// isValidEndpointID reports whether id matches the endpoint id regex
// ^[a-zA-Z0-9_-]+$ and does not contain the composite-id separator "::". The
// "::" check is redundant with the regex (":" isn't in the allowed set) but
// spelled out for clarity — a future regex relaxation must still reject "::".
func isValidEndpointID(id string) bool {
	if id == "" || strings.Contains(id, "::") {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// resolveCompositeID parses "<endpoint_id>::<model>" and reports whether both
// the endpoint and the model under it exist. Used by Validate to check Default
// and Lite without coupling to ParseModelFlag's error messages (Validate
// produces its own "does not resolve" wording).
func (c Config) resolveCompositeID(id string) (Endpoint, EndpointModel, bool) {
	endpointID, model, ok := splitCompositeID(id)
	if !ok {
		return Endpoint{}, EndpointModel{}, false
	}
	for _, ep := range c.Endpoints {
		if ep.ID != endpointID {
			continue
		}
		for _, m := range ep.Models {
			if m.Model == model {
				return ep, m, true
			}
		}
	}
	return Endpoint{}, EndpointModel{}, false
}

// EntryByModel returns the entry with the given model string. An empty model
// never matches.
//
// PR2 (design §8.2): the input may be either a bare model string (legacy
// session files, pre-PR4) or a composite id "<endpoint_id>::<model>" (new
// session files). A composite id is resolved against c.Endpoints first —
// the matching EndpointModel is projected back into a ModelEntry shape so
// callers that still read ModelEntry fields (Provider, BaseURL, APIKey,
// Protocol, Vision) get consistent values. A bare model falls back to the
// legacy flat c.Models lookup. This keeps every callsite that reads
// sess.ModelConfig / sess.Model (server.go, handlers.go, ws_handlers.go)
// working without each one having to know about the composite-id form.
func (c Config) EntryByModel(model string) (ModelEntry, bool) {
	if model == "" {
		return ModelEntry{}, false
	}
	// Composite-id path: resolve against Endpoints.
	if endpointID, modelName, ok := splitCompositeID(model); ok {
		for _, ep := range c.Endpoints {
			if ep.ID != endpointID {
				continue
			}
			for _, m := range ep.Models {
				if m.Model == modelName {
					return projectToModelEntry(ep, m), true
				}
			}
		}
		// Composite id didn't resolve against c.Endpoints — fall through to
		// the bare-model path rather than returning false. This only fires on
		// a mixed-schema config (Endpoints populated AND Models populated, e.g.
		// a hand-edited file with both blocks, or an in-memory config where
		// Load's normalize synthesised Endpoints from Models): a stale
		// composite id whose endpoint was deleted might still find the bare
		// model in c.Models and degrade gracefully. On a pure-new-schema
		// config (Endpoints only, Models empty) the bare scan below finds
		// nothing and returns false, which is correct — the caller should
		// fall back to ResolveDefault.
	}
	// Bare-model path: scan Endpoints for the first endpoint whose Models
	// contains this model. Prefer the default endpoint when set, mirroring
	// ParseModelFlag step 2a; else the first hit. PR5 replaced the legacy
	// c.Models scan (deleted) with this Endpoints scan.
	if c.Default != "" {
		if defEp, defM, ok := c.ResolveDefault(); ok && defM.Model == model {
			return projectToModelEntry(defEp, defM), true
		}
	}
	var first ModelEntry
	firstEndpoint := ""
	matches := 0
	for _, ep := range c.Endpoints {
		for _, m := range ep.Models {
			if m.Model == model {
				if matches == 0 {
					first = projectToModelEntry(ep, m)
					firstEndpoint = ep.ID
				}
				matches++
			}
		}
	}
	if matches > 1 {
		warnAmbiguousModelOnce(model, firstEndpoint, matches)
	}
	if matches > 0 {
		return first, true
	}
	return ModelEntry{}, false
}

// ambiguousModelWarned remembers which bare-model ambiguities have already
// been logged. EntryByModel runs on every agent build and turn under serve,
// so an unconditional warning would repeat the same line indefinitely for a
// config the user has not touched. The key includes the picked endpoint and
// match count so a changed ambiguity is reported afresh; saveLocked clears
// the set so any config write re-arms the warning.
var ambiguousModelWarned struct {
	mu   sync.Mutex
	seen map[string]bool
}

func warnAmbiguousModelOnce(model, pickedEndpoint string, matches int) {
	key := fmt.Sprintf("%s\x00%s\x00%d", model, pickedEndpoint, matches)
	ambiguousModelWarned.mu.Lock()
	if ambiguousModelWarned.seen[key] {
		ambiguousModelWarned.mu.Unlock()
		return
	}
	if ambiguousModelWarned.seen == nil {
		ambiguousModelWarned.seen = make(map[string]bool)
	}
	ambiguousModelWarned.seen[key] = true
	ambiguousModelWarned.mu.Unlock()
	slog.Warn("config: model reference matches multiple endpoints, using the first match",
		"model", model,
		"picked_endpoint", pickedEndpoint,
		"hint", fmt.Sprintf("use <endpoint>::%s to disambiguate", model))
}

// resetAmbiguousModelWarnings forgets every logged ambiguity so the next
// EntryByModel against a still-ambiguous config warns again.
func resetAmbiguousModelWarnings() {
	ambiguousModelWarned.mu.Lock()
	ambiguousModelWarned.seen = nil
	ambiguousModelWarned.mu.Unlock()
}

// ResolveVisionHelper resolves the vision_helper reference to the endpoint
// model that will describe images for text-only models. ok is false when the
// field is empty, doesn't resolve, or resolves to a model with Vision: false —
// all three mean "no vision helper", and every caller (validation, the tool
// gates, the describer closure) must treat them identically.
//
// Deliberately built on EntryByModel rather than ModelVision: ModelVision falls
// back to the ModelSupportsVision heuristic for a model that isn't in the
// config, and that heuristic errs toward true, so a typo would resolve to a
// model nothing can send to.
func (c Config) ResolveVisionHelper() (ModelEntry, bool) {
	if strings.TrimSpace(c.VisionHelper) == "" {
		return ModelEntry{}, false
	}
	entry, ok := c.EntryByModel(c.VisionHelper)
	if !ok || !entry.Vision {
		return ModelEntry{}, false
	}
	return entry, true
}

// UpsertEndpoint inserts or replaces the endpoint with ep.ID. If an endpoint
// with that ID already exists, it's replaced in place; otherwise ep is
// appended. Default/Lite composite-id references are NOT rewritten here — use
// RenameEndpoint for id changes. Returns the index of the upserted endpoint.
//
// PR5 replaced SetDefaultEntry/SetEntry (flat Models mutations) with this
// endpoint-aware API (design §3.1).
func (c *Config) UpsertEndpoint(ep Endpoint) int {
	for i := range c.Endpoints {
		if c.Endpoints[i].ID == ep.ID {
			c.Endpoints[i] = ep
			return i
		}
	}
	c.Endpoints = append(c.Endpoints, ep)
	return len(c.Endpoints) - 1
}

// UpsertModel inserts or replaces the model under the given endpoint. If
// endpointID doesn't exist, returns ErrEndpointNotFound. If a model with the
// same Model id already exists under the endpoint, it's replaced; otherwise
// appended. Default/Lite references pointing at this endpoint+old-model-shape
// are NOT updated — callers that change a model id should call
// SetDefaultComposite / repair Lite explicitly.
func (c *Config) UpsertModel(endpointID string, m EndpointModel) error {
	for i := range c.Endpoints {
		if c.Endpoints[i].ID != endpointID {
			continue
		}
		for j := range c.Endpoints[i].Models {
			if c.Endpoints[i].Models[j].Model == m.Model {
				c.Endpoints[i].Models[j] = m
				return nil
			}
		}
		c.Endpoints[i].Models = append(c.Endpoints[i].Models, m)
		return nil
	}
	return fmt.Errorf("%w: %s", ErrEndpointNotFound, endpointID)
}

// SetDefaultComposite sets cfg.Default to the given composite id. Does NOT
// validate the id resolves — Validate() catches dangling Default. Does NOT
// invalidate sender cache (a default switch doesn't rebuild senders, only
// changes which sender ResolveDefault returns next time).
func (c *Config) SetDefaultComposite(cid string) {
	c.Default = cid
}

// RenameEndpoint renames an endpoint id across the config: it updates the
// endpoint's ID field AND rewrites any Default/Lite composite-id prefixes
// that point at the old id. The rename runs under the config flock so a
// concurrent Save can't interleave and drop the reference update (design §6).
//
// Session files (which carry their own model_config composite-id references
// in ~/.octo/sessions/*.jsonl) are NOT scanned or updated — that's
// intentionally deferred. A stale composite id whose endpoint was renamed
// falls through EntryByModel's bare-model path (Slice 2.2), which finds the
// model in c.Models (still populated during PR1-3) and degrades gracefully.
// Scanning every session file on every rename is a heavy operation for a
// rare event, and the fall-through makes the staleness tolerable. PR4 may
// revisit this if the fall-through proves insufficient.
//
// newID must not collide with another endpoint's ID — RenameEndpoint checks
// and returns ErrEndpointIDInUse if it would. The caller is still expected
// to have validated newID against the id regex (^[a-zA-Z0-9_-]+$) first;
// RenameEndpoint does the collision check defensively but not the format
// check.
//
// Returns ErrEndpointNotFound (wrap-target for errors.Is) if oldID doesn't
// match any endpoint.
func (c *Config) RenameEndpoint(oldID, newID string) error {
	// Find the endpoint and bail if it doesn't exist — renaming a
	// non-existent endpoint is a caller bug.
	idx := -1
	for i := range c.Endpoints {
		if c.Endpoints[i].ID == oldID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("%w: %s", ErrEndpointNotFound, oldID)
	}

	// Defensive collision check — renaming onto an existing id would produce
	// a duplicate, which Validate classifies as unfixable (§14.3). The doc
	// says the caller must validate, but a one-line check here prevents a
	// caller bug from silently corrupting the config.
	for i, ep := range c.Endpoints {
		if i != idx && ep.ID == newID {
			return fmt.Errorf("%w: %s", ErrEndpointIDInUse, newID)
		}
	}

	// Update the endpoint's own ID.
	c.Endpoints[idx].ID = newID

	// Rewrite Default/Lite composite-id prefixes. A composite id is
	// "<endpoint_id>::<model>" — we only swap the prefix, the model stays.
	c.Default = renameCompositePrefix(c.Default, oldID, newID)
	c.Lite = renameCompositePrefix(c.Lite, oldID, newID)
	c.VisionHelper = renameCompositePrefix(c.VisionHelper, oldID, newID)
	return nil
}

// renameCompositePrefix rewrites a composite id's endpoint prefix from oldID
// to newID. If id doesn't match the "<oldID>::..." shape, it's returned
// unchanged (it might point at a different endpoint, or be empty).
func renameCompositePrefix(id, oldID, newID string) string {
	if id == "" {
		return ""
	}
	prefix := oldID + "::"
	if !strings.HasPrefix(id, prefix) {
		return id // points at a different endpoint, leave it
	}
	return newID + "::" + strings.TrimPrefix(id, prefix)
}

// ErrEndpointNotFound is returned by RenameEndpoint (and future endpoint
// mutations) when the named endpoint doesn't exist in c.Endpoints. Wrap-target
// for errors.Is — callers can distinguish "not found" from other errors.
var ErrEndpointNotFound = errors.New("endpoint not found")

// ErrEndpointIDInUse is returned by RenameEndpoint when newID already matches
// another endpoint's ID — renaming onto it would produce a duplicate, which
// Validate classifies as unfixable (§14.3). Wrap-target for errors.Is.
var ErrEndpointIDInUse = errors.New("endpoint id already in use")

// Mutate performs an atomic read-modify-write on config.yml under the flock:
// it acquires the exclusive lock, Loads the latest config, applies fn (which
// may modify the Config in place), and Saves the result. Use this for any
// mutation that depends on the current state of the file (renaming an
// endpoint, updating Default/Lite references, etc.) — without it, two
// concurrent goroutines can both Load the pre-mutation state and the later
// Save silently drops the earlier mutation.
//
// fn must not call Save itself (Mutate does that via saveLocked, which skips
// re-locking) and must not take long (it holds the lock). If fn returns an
// error, Mutate aborts without saving and returns the error.
func Mutate(fn func(*Config) error) error {
	path, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	held := lockfile.Acquire(path)
	defer held.Release()

	cfg, err := Load()
	if err != nil {
		return fmt.Errorf("config.Mutate: load: %w", err)
	}
	if err := fn(&cfg); err != nil {
		return err
	}
	return cfg.saveLocked(path)
}

// Path returns the absolute path to the config file (~/.octo/config.yml).
func Path() (string, error) {
	return datahome.Path("config.yml")
}

// legacyPath returns the pre-rename location (~/.octo/config.yaml).
func legacyPath() (string, error) {
	return datahome.Path("config.yaml")
}

// onboardMarkerPath returns ~/.octo/.onboard_attempted — a standalone marker
// that records the soul_setup auto-nudge has fired once. It lives OUTSIDE
// config.yml on purpose: config.yml is rewritten by many non-atomic
// Load+modify+Save callers during first-run (the setup panel's key save,
// language, the /onboard skill), any of which could clobber a bool folded into
// the same file. A dedicated file can't be lost that way (#1660 follow-up).
func onboardMarkerPath() (string, error) {
	p, err := Path()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(p), ".onboard_attempted"), nil
}

// OnboardAttempted reports whether the soul_setup auto-nudge has already fired
// once. It honours both the standalone marker file (current) and the legacy
// config.yml onboard_attempted field (installs that recorded it before the
// marker file existed) so an upgrade never re-nudges.
func OnboardAttempted() bool {
	if p, err := onboardMarkerPath(); err == nil {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	if cfg, err := Load(); err == nil && cfg.OnboardAttempted {
		return true
	}
	return false
}

// MarkOnboardAttempted records that the soul_setup nudge fired by creating the
// standalone marker file. Idempotent; safe to call concurrently with any
// config.yml write (it touches a different file).
func MarkOnboardAttempted() error {
	p, err := onboardMarkerPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte("1\n"), 0o600)
}

// fileConfig is the on-disk superset: the current Endpoints-based schema plus
// the legacy flat top-level model fields, so both file generations unmarshal
// through one struct and normalize to the Endpoints form.
//
// PR5 deleted Config.Models/DefaultModel/LiteModel from the runtime struct
// (Endpoints is authoritative now). fileConfig carries them as independent
// legacy fields so an old `models:`-block file still Loads — normalize()
// migrates them into c.Endpoints, then they're discarded. Per-entry
// reasoning_effort/show_reasoning fields in old files are silently dropped
// (yaml.Unmarshal ignores struct fields that don't exist); the user must
// re-set the global ReasoningEffort/ShowReasoning (design §11.6).
type fileConfig struct {
	Config `yaml:",inline"`

	// Legacy flat models: block (only present in pre-PR5 files).
	LegacyModels       []ModelEntry `yaml:"models,omitempty"`
	LegacyDefaultModel string       `yaml:"default_model,omitempty"`
	LegacyLiteModel    string       `yaml:"lite_model,omitempty"`

	// Legacy top-level single-entry fields (pre-endpoints era).
	LegacyProvider string `yaml:"provider,omitempty"`
	LegacyModel    string `yaml:"model,omitempty"`
	LegacyBaseURL  string `yaml:"base_url,omitempty"`
	LegacyAPIKey   string `yaml:"api_key,omitempty"`
	// LegacyReasoningEffort is intentionally NOT read: the top-level
	// reasoning_effort key is read into Config.ReasoningEffort (the global
	// default). Per-entry reasoning in legacy files is dropped on migration
	// (design §11.6).
}

// normalize folds legacy flat fields into the Endpoints form. Files already on
// the new schema pass through untouched; legacy fields are migrated into
// c.Endpoints (and Default/Lite composite ids), then dropped from the runtime
// Config.
//
// Precedence (design §4.1): if the file carries an explicit endpoints: block
// the user is already on the new schema and we honour it as-is — rebuilding
// from legacy fields would silently drop their endpoints: edits. Otherwise we
// synthesise Endpoints from the legacy flat Models list (or the single
// top-level provider/model/api_key fields) so new code reads the two-level
// shape.
func (f fileConfig) normalize() Config {
	c := f.Config
	// "off" is only ever a wire/UI sentinel; the canonical stored form of
	// disabled reasoning is "". Files written by the pre-fix global PUT (or
	// by hand) can carry the literal, which the provider layer would treat
	// as thinking-ON (any non-empty effort enables) — normalize it away.
	if strings.EqualFold(c.ReasoningEffort, "off") {
		c.ReasoningEffort = ""
	}
	if len(c.Endpoints) > 0 {
		// Already on the new schema — Endpoints/Default/Lite are authoritative.
		// Migrate any provider aliases on legacy Models (now only in
		// fileConfig, but normalize() doesn't touch them since they're discarded
		// anyway).
		return c
	}
	if len(f.LegacyModels) > 0 {
		legacy := f.LegacyModels
		for i := range legacy {
			migrateEntryProvider(&legacy[i])
		}
		c.Endpoints = synthesizeEndpointsFromLegacy(legacy)
		c.Default = mapLegacyBareModelToComposite(c.Endpoints, f.LegacyDefaultModel)
		c.Lite = mapLegacyBareModelToComposite(c.Endpoints, f.LegacyLiteModel)
		return c
	}
	if f.LegacyProvider == "" && f.LegacyModel == "" && f.LegacyBaseURL == "" && f.LegacyAPIKey == "" {
		return c
	}
	e := ModelEntry{
		Provider: f.LegacyProvider,
		Model:    f.LegacyModel,
		BaseURL:  f.LegacyBaseURL,
		APIKey:   f.LegacyAPIKey,
		// Per-entry reasoning fields are dropped on migration (design §11.6):
		// LegacyReasoningEffort is intentionally NOT copied onto anything.
		// The legacy schema predates the vision field; backfill from the id so
		// the first Save records it, mirroring the models-list migration path.
		Vision: ModelSupportsVision(f.LegacyModel),
	}
	migrateEntryProvider(&e)
	c.Endpoints = synthesizeEndpointsFromLegacy([]ModelEntry{e})
	c.Default = mapLegacyBareModelToComposite(c.Endpoints, f.LegacyModel)
	return c
}

// synthesizeEndpointsFromModels populates c.Endpoints from the legacy flat
// Models. Aggregation is by (provider, base_url): entries sharing the same
// provider and base_url collapse into one endpoint. Each migrated endpoint
// gets a stable implicit ID "legacy-<host>-<n>" so repeated loads produce the
// same ID. api_key/protocol are taken from the first entry of each group; if
// a later entry in the same group carried a different key, it's dropped with
// a slog.Warn.
//
// Default/Lite mapping (bare-model → composite-id) is done by the caller via
// mapLegacyBareModelToComposite — this helper only builds the endpoint list.
//
// (Formerly syncEndpointsFromModels which also kept c.Models in sync; PR5
// dropped the c.Models field so this helper returns []Endpoint instead of
// mutating a Config.)
func synthesizeEndpointsFromLegacy(entries []ModelEntry) []Endpoint {
	if len(entries) == 0 {
		return nil
	}
	type group struct {
		provider string
		baseURL  string
		entries  []ModelEntry
	}
	var groups []group
	groupIdx := map[string]int{} // key: provider+"\x00"+baseURL → index in groups
	for _, e := range entries {
		key := e.Provider + "\x00" + e.BaseURL
		if idx, ok := groupIdx[key]; ok {
			groups[idx].entries = append(groups[idx].entries, e)
			continue
		}
		groupIdx[key] = len(groups)
		groups = append(groups, group{provider: e.Provider, baseURL: e.BaseURL, entries: []ModelEntry{e}})
	}

	// Per-baseURL counter for the legacy-<host>-<n> suffix so two endpoints
	// sharing a host (e.g. regional variants) get distinct IDs.
	hostCounter := map[string]int{}
	var endpoints []Endpoint
	for _, g := range groups {
		host := hostFromBaseURL(g.baseURL)
		n := hostCounter[host]
		hostCounter[host] = n + 1
		ep := Endpoint{
			ID:       legacyEndpointID(host, n),
			Provider: g.provider,
			BaseURL:  g.baseURL,
		}
		for i, e := range g.entries {
			if i == 0 {
				ep.APIKey = e.APIKey
				ep.Protocol = e.Protocol
			} else if e.APIKey != "" && e.APIKey != g.entries[0].APIKey {
				// Log only a non-reversible fingerprint of the dropped key —
				// CodeQL (correctly) flags any clear-text key material as a
				// sensitive-data leak, even a truncated prefix (the first 8
				// chars of an sk-... key are enough to identify it). The
				// length plus a 4-char sha256 prefix is enough for the user
				// to tell which key was dropped without any key material
				// landing in the log.
				slog.Warn("config: multiple api_keys found for same base_url, keeping the first",
					"base_url", g.baseURL,
					"dropped_key_len", len(e.APIKey),
					"dropped_key_fp", keyFingerprint(e.APIKey))
			}
			ep.Models = append(ep.Models, EndpointModel{Model: e.Model, ContextWindow: e.ContextWindow, Vision: e.Vision})
		}
		endpoints = append(endpoints, ep)
	}
	return endpoints
}

// mapLegacyBareModelToComposite returns the composite id for a legacy bare
// model string by locating the first endpoint whose Models contains it. Used
// by normalize() to map legacy default_model/lite_model to the new Default/Lite
// composite-id form. Empty input or no match returns "".
func mapLegacyBareModelToComposite(endpoints []Endpoint, bareModel string) string {
	if bareModel == "" {
		return ""
	}
	for _, ep := range endpoints {
		for _, m := range ep.Models {
			if m.Model == bareModel {
				return ep.CompositeID(m.Model)
			}
		}
	}
	return ""
}

// hostFromBaseURL extracts the URL host (lowercased) for use in a
// legacy-<host>-<n> endpoint ID. Hosts are case-insensitive per RFC 3986
// (url.Parse normalises the scheme but not the host), so lowercasing gives a
// stable id regardless of how the user cased the base_url in the YAML —
// design §4.4 requires the implicit id to be stable across repeated
// Load→Save cycles, and a case change in the file must not rotate it. On a
// parse failure it falls back to the raw string lowercased so a malformed
// base_url still yields a stable (if ugly) ID rather than aborting
// normalisation.
func hostFromBaseURL(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return strings.ToLower(baseURL)
	}
	return strings.ToLower(u.Host)
}

// legacyEndpointID builds the "legacy-<host>-<n>" ID for an implicit endpoint
// migrated from the flat schema. Non-alphanumeric characters in the host are
// replaced with "-" so the result matches the endpoint ID regex
// ^[a-zA-Z0-9_-]+$.
func legacyEndpointID(host string, n int) string {
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, host)
	return fmt.Sprintf("legacy-%s-%d", safe, n)
}

// keyFingerprint returns a short, non-reversible fingerprint of an API key for
// use in logs — the first 4 hex chars of sha256(key). This is enough for the
// user to tell which key was dropped (by matching against `sha256sum` of their
// known keys) without any clear-text key material landing on disk. CodeQL
// flags any clear-text key material — even a truncated prefix — as a
// sensitive-data leak, so the old `key[:8] + "…"` shape was flagged.
func keyFingerprint(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:2])
}

// ResolveDefault returns the (endpoint, model) pair the session should run on
// when nothing else selects one. It implements the four-step fallback chain
// from the design doc (§5.3):
//
//  1. Default parses to (endpointID, model) and both resolve → that pair.
//  2. Default's endpoint resolves but the model doesn't (e.g. the relay
//     dropped it) → keep the endpoint, fall back to its first model.
//  3. Default's endpoint doesn't exist (e.g. user deleted it) → fall back
//     to the first endpoint's first model.
//  4. No endpoints at all → zero values, ok=false (caller surfaces a
//     "please configure" error).
//
// An empty Default is the normal fresh-install state, not a fallback: step 3
// applies silently (no warn) so a brand-new config doesn't log noise on every
// turn. Every other step that falls back logs a slog.Warn with the reason so
// the user can see why their turns aren't running on the model they expected.
//
// The (endpoint, model, ok) shape mirrors DefaultEntry/EntryByModel: callers
// that only need a ModelEntry for the legacy sender-building path can read
// the returned Endpoint and EndpointModel directly.
func (c Config) ResolveDefault() (Endpoint, EndpointModel, bool) {
	if len(c.Endpoints) == 0 {
		return Endpoint{}, EndpointModel{}, false
	}

	// Parse Default into (endpointID, model). An empty Default or one missing
	// the separator is treated as "no default set" — step 3 applies silently.
	endpointID, model, hasDefault := splitCompositeID(c.Default)

	if hasDefault {
		// Step 1 + 2: find the endpoint Default points at.
		for i := range c.Endpoints {
			if c.Endpoints[i].ID != endpointID {
				continue
			}
			ep := &c.Endpoints[i]
			if len(ep.Models) == 0 {
				// Step 2 dead-end: endpoint exists but is empty. Fall through
				// to step 3 (first non-empty endpoint), with a warn that the
				// targeted endpoint was empty. Carry resolved_to like the
				// other fallback paths so log scanners see a uniform shape.
				if first := firstNonEmptyEndpoint(c.Endpoints); first != nil {
					slog.Warn("config: default model resolution fell back",
						"default", c.Default, "reason", "empty_endpoint",
						"endpoint_id", endpointID,
						"resolved_to", first.CompositeID(first.Models[0].Model))
					return *first, first.Models[0], true
				}
				// No non-empty endpoint to fall back to — log the failure
				// (no resolved_to, since nothing resolved) and return ok=false
				// so the caller surfaces a "please configure" error.
				slog.Warn("config: default model resolution failed",
					"default", c.Default, "reason", "empty_endpoint_no_fallback",
					"endpoint_id", endpointID)
				return Endpoint{}, EndpointModel{}, false
			}
			// Step 1: exact model hit.
			for j := range ep.Models {
				if ep.Models[j].Model == model {
					return *ep, ep.Models[j], true
				}
			}
			// Step 2: endpoint found, model not found — fall back to the
			// endpoint's first model.
			slog.Warn("config: default model resolution fell back",
				"default", c.Default, "resolved_to", ep.CompositeID(ep.Models[0].Model),
				"reason", "model_not_found")
			return *ep, ep.Models[0], true
		}

		// Step 3: Default's endpoint doesn't exist.
		if first := firstNonEmptyEndpoint(c.Endpoints); first != nil {
			slog.Warn("config: default model resolution fell back",
				"default", c.Default,
				"resolved_to", first.CompositeID(first.Models[0].Model),
				"reason", "endpoint_not_found")
			return *first, first.Models[0], true
		}
		return Endpoint{}, EndpointModel{}, false
	}

	// Empty Default — fresh install, not a fallback. Step 3 applies silently.
	if first := firstNonEmptyEndpoint(c.Endpoints); first != nil {
		return *first, first.Models[0], true
	}
	return Endpoint{}, EndpointModel{}, false
}

// splitCompositeID splits "<endpoint_id>::<model>" into its parts. hasDefault
// is false when the input is empty or doesn't contain the "::" separator —
// both mean "no default set" to ResolveDefault. A composite id with an empty
// endpoint id or empty model (e.g. "::model" or "ep::") is treated as set
// (hasDefault true) so ResolveDefault can report the specific failure rather
// than silently ignoring it.
func splitCompositeID(id string) (endpointID, model string, hasDefault bool) {
	if id == "" {
		return "", "", false
	}
	idx := strings.Index(id, "::")
	if idx < 0 {
		// Bare model with no endpoint prefix — not a valid composite id. Treat
		// as "no default set" so the caller falls back rather than reporting a
		// parse error mid-turn.
		return "", "", false
	}
	return id[:idx], id[idx+2:], true
}

// firstNonEmptyEndpoint returns the first endpoint in the slice that has at
// least one model, or nil if none do. An endpoint with zero models is
// unusable (nothing to run), so the fallback chain skips them.
func firstNonEmptyEndpoint(endpoints []Endpoint) *Endpoint {
	for i := range endpoints {
		if len(endpoints[i].Models) > 0 {
			return &endpoints[i]
		}
	}
	return nil
}

// ParseModelFlag resolves a --model flag value (or env *_MODEL value) to the
// (endpoint, model) pair it selects. It accepts two forms:
//
//   - Composite id "<endpoint_id>::<model>" — resolves to exactly that pair.
//     An unknown endpoint id or unknown model under a known endpoint is an
//     error naming the missing part and listing the available ones.
//   - Bare model "<model>" — resolves via the precedence in S5.4:
//     1. If the Default endpoint's model matches, use the Default endpoint
//     (Default is "my main endpoint", a bare name prefers it).
//     2. Otherwise scan all endpoints; a unique hit returns it.
//     3. Multiple hits return the first match and slog.Warn naming the
//     picked endpoint so the user can disambiguate with a composite id.
//     4. No hit is an error listing the available models.
//
// An empty flag is an error — callers should treat empty as "no --model given"
// and fall back to ResolveDefault rather than calling ParseModelFlag.
func (c Config) ParseModelFlag(flag string) (Endpoint, EndpointModel, error) {
	if flag == "" {
		return Endpoint{}, EndpointModel{}, fmt.Errorf("model flag is empty")
	}

	// Composite-id path.
	if endpointID, model, ok := splitCompositeID(flag); ok {
		for i := range c.Endpoints {
			if c.Endpoints[i].ID != endpointID {
				continue
			}
			ep := &c.Endpoints[i]
			for j := range ep.Models {
				if ep.Models[j].Model == model {
					return *ep, ep.Models[j], nil
				}
			}
			available := availableModelsInEndpoint(ep)
			return Endpoint{}, EndpointModel{}, fmt.Errorf("model %q not found in endpoint %q (available: %s)", model, endpointID, available)
		}
		available := availableEndpoints(c.Endpoints)
		return Endpoint{}, EndpointModel{}, fmt.Errorf("endpoint %q not found (available: %s)", endpointID, available)
	}

	// Bare-model path.
	// Step 2a: prefer the Default endpoint if its model matches. Only applies
	// when the user explicitly set a Default (c.Default != "") — an empty
	// Default falling back to the first endpoint (ResolveDefault step 3) is
	// NOT a "user-designated main endpoint", so it shouldn't short-circuit
	// the ambiguity check in step 2b. Without this guard, two endpoints
	// exposing the same model with no Default set would silently pick the
	// first instead of warning about the ambiguity (design §5.4 rationale:
	// "用户配 default 说明这是我的主 endpoint" — no Default, no preference).
	if c.Default != "" {
		if defEp, defM, ok := c.ResolveDefault(); ok && defM.Model == flag {
			return defEp, defM, nil
		}
	}
	// Step 2b: scan all endpoints for a match.
	var hits []endpointModelIndex
	for i := range c.Endpoints {
		for j := range c.Endpoints[i].Models {
			if c.Endpoints[i].Models[j].Model == flag {
				hits = append(hits, endpointModelIndex{ep: i, m: j})
			}
		}
	}
	switch len(hits) {
	case 0:
		available := availableModelsAcrossEndpoints(c.Endpoints)
		return Endpoint{}, EndpointModel{}, fmt.Errorf("model %q not found in any endpoint (available: %s)", flag, available)
	case 1:
		h := hits[0]
		return c.Endpoints[h.ep], c.Endpoints[h.ep].Models[h.m], nil
	default:
		h := hits[0]
		picked := c.Endpoints[h.ep]
		pickedModel := picked.Models[h.m]
		// Warn so the user knows the bare flag was ambiguous and can switch
		// to a composite id to pin a specific endpoint.
		slog.Warn("config: model flag matches multiple endpoints, using the first match",
			"flag", flag, "picked_endpoint", picked.ID,
			"hint", fmt.Sprintf("use %s::%s to disambiguate", picked.ID, pickedModel.Model))
		return picked, pickedModel, nil
	}
}

// endpointModelIndex pairs an endpoint index with a model index inside it.
type endpointModelIndex struct{ ep, m int }

// availableEndpoints returns a comma-joined list of endpoint ids for use in
// error messages.
func availableEndpoints(endpoints []Endpoint) string {
	ids := make([]string, 0, len(endpoints))
	for _, ep := range endpoints {
		ids = append(ids, ep.ID)
	}
	return strings.Join(ids, ", ")
}

// availableModelsInEndpoint returns a comma-joined list of model ids in one
// endpoint for use in error messages.
func availableModelsInEndpoint(ep *Endpoint) string {
	models := make([]string, 0, len(ep.Models))
	for _, m := range ep.Models {
		models = append(models, m.Model)
	}
	return strings.Join(models, ", ")
}

// availableModelsAcrossEndpoints returns a comma-joined list of every model
// across every endpoint for use in error messages. Duplicates (same model on
// multiple endpoints) are kept so the user sees the full picture.
func availableModelsAcrossEndpoints(endpoints []Endpoint) string {
	var models []string
	for _, ep := range endpoints {
		for _, m := range ep.Models {
			models = append(models, m.Model)
		}
	}
	return strings.Join(models, ", ")
}

// migrateEntryProvider folds the retired openai_compatible / anthropic_compatible
// catch-all vendors into the unified "custom" vendor, recovering the wire format
// into the new per-entry Protocol field so existing configs keep working.
func migrateEntryProvider(e *ModelEntry) {
	switch e.Provider {
	case "openai_compatible":
		e.Provider = "custom"
		if e.Protocol == "" {
			e.Protocol = "openai"
		}
	case "anthropic_compatible":
		e.Provider = "custom"
		if e.Protocol == "" {
			e.Protocol = "anthropic"
		}
	}
}

// Load reads ~/.octo/config.yml, falling back to the legacy
// ~/.octo/config.yaml. A missing file is not an error — it returns the zero
// Config so first-run callers need no special-casing. A present but malformed
// file IS an error, so a typo surfaces instead of silently reverting to
// defaults.
func Load() (Config, error) {
	path, err := Path()
	if err != nil {
		return Config{}, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		legacy, lerr := legacyPath()
		if lerr != nil {
			return Config{}, lerr
		}
		data, err = os.ReadFile(legacy)
		if errors.Is(err, fs.ErrNotExist) {
			return Config{}, nil
		}
	}
	if err != nil {
		return Config{}, err
	}
	var f fileConfig
	if err := yaml.Unmarshal(data, &f); err != nil {
		return Config{}, err
	}
	return f.normalize(), nil
}

// lastGood caches, per resolved config path, the most recently successfully
// loaded Config for LoadCached — see its doc comment. Keyed by path (like
// permission's cachedUserRules) rather than a single global value so tests
// using different HOME dirs in the same binary can't leak cached state into
// each other.
var lastGood struct {
	mu     sync.Mutex
	byPath map[string]Config
}

// LoadCached is Load with a validate-then-replace cache: octo serve re-reads
// config.yml on every turn (so changes apply without a restart), but with no
// cache a hand-edit that leaves invalid YAML mid-session would revert every
// in-flight, config-derived feature (per-session model binding, the
// compaction lite model, the coauthor flag, browser vision) to its hardcoded
// default the instant the bad file is saved — a config typo turning into a
// live behavior change across every session. LoadCached instead keeps
// serving the last config that parsed cleanly until the file is fixed,
// logging a warning so the failure isn't entirely invisible. Only the very
// first call, before anything has loaded successfully, surfaces the raw
// error, matching Load's own contract for that case.
//
// Callers that need the file's actual current state (validation UI, `octo
// config show`) should call Load directly — LoadCached silently swallows a
// load error into the cached value once one exists.
func LoadCached() (Config, error) {
	cfg, err := Load()
	path, pathErr := Path() // cache key; a Path() failure (no home dir) just skips caching

	lastGood.mu.Lock()
	defer lastGood.mu.Unlock()

	if err == nil {
		if pathErr == nil {
			if lastGood.byPath == nil {
				lastGood.byPath = make(map[string]Config)
			}
			lastGood.byPath[path] = cfg
		}
		return cfg, nil
	}
	if pathErr == nil {
		if cached, ok := lastGood.byPath[path]; ok {
			slog.Warn("config: config.yml failed to load, using last known good config until it's fixed", "path", path, "err", err)
			return cached, nil
		}
	}
	return Config{}, err
}

// resetLastGoodForTest clears LoadCached's cache (tests only).
func resetLastGoodForTest() {
	lastGood.mu.Lock()
	defer lastGood.mu.Unlock()
	lastGood.byPath = nil
}

// Save writes the config to ~/.octo/config.yml with mode 0600 (it may hold
// API keys), creating ~/.octo if needed. A legacy config.yaml present at that
// moment is renamed to config.yaml.bak — best effort, because config.yml wins
// the read order regardless.
//
// PR5 (design §4.2): Save writes the authoritative Endpoints/Default/Lite
// form. The legacy flat Models/DefaultModel/LiteModel fields are deleted from
// the runtime Config (they survive only as fileConfig legacy fields for
// reading old files). Downgrading to a pre-PR5 build after this Save is NOT
// supported — the file will parse but the old code's cfg.Models will be empty.
// This is by design (§18.1, §11.1).
//
// PR3 (design §7.1): Save holds an exclusive flock on the lockfile for the
// duration of the write, serialising concurrent Save calls across processes.
// octo-agent has multiple entry points (TUI process + octo serve + octo
// config command) that can all write config.yml simultaneously; without
// the lock, a later writer would silently overwrite an earlier writer's
// changes. The lock is advisory (flock / LockFileEx) — co-operating
// processes honour it. NFS home directories are a known weak spot; documented
// in dev-docs/endpoint-design.md §7.3.
//
// Callers that need read-modify-write atomicity (e.g. renaming an endpoint
// and updating Default/Lite references) should use Mutate, which holds the
// lock across Load+modify+Save — calling Save directly in that pattern races.
func (c Config) Save() error {
	path, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	held := lockfile.Acquire(path)
	defer held.Release()
	return c.saveLocked(path)
}

// saveLocked writes the config without acquiring the lock. Used by Save (which
// takes it around this) and by Mutate (which already holds it and needs to save
// without re-taking it — the lock is per open file description, so a second
// acquire in the same process contends with the first rather than passing
// through).
//
// Re-taking it is no longer a hard deadlock: lockfile.Acquire gives up after
// lockfile.Timeout and proceeds unlocked. That makes a nested call a silent
// unsynchronised write instead of an obvious hang, so keeping the two entry
// points distinct is what prevents it — not the lock's own behaviour.
//
// PR5: marshals Config directly. Endpoints/Default/Lite are the authoritative
// fields now; nothing is cleared before marshal.
func (c Config) saveLocked(path string) error {
	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	// The file changed, so a bare-model ambiguity that was already logged is
	// worth logging once more if it survived the edit.
	resetAmbiguousModelWarnings()
	// Rolling backup of the last config we wrote (always valid, since it's a
	// marshaled Config): `octo config --fix` restores from it when a later hand
	// edit leaves config.yml unparseable. Best-effort — a backup failure must
	// never fail the save itself.
	_ = os.WriteFile(path+".bak", data, 0o600)
	if legacy, lerr := legacyPath(); lerr == nil {
		if _, statErr := os.Stat(legacy); statErr == nil {
			_ = os.Rename(legacy, legacy+".bak")
		}
	}
	return nil
}

// BackupPath returns the rolling-backup path (config.yml.bak) that Save writes
// and `octo config --fix` restores from.
func BackupPath() (string, error) {
	p, err := Path()
	if err != nil {
		return "", err
	}
	return p + ".bak", nil
}

// RestoreFromBackup replaces config.yml with config.yml.bak, used by
// `octo config --fix` when the current file no longer parses. It only proceeds
// when the backup itself parses cleanly, and first preserves the current
// (broken) file as config.yml.broken so the mangled edit isn't lost. It returns
// the path the broken file was saved to (empty if there was nothing to save),
// or an error when there is no usable backup.
func RestoreFromBackup() (brokenSaved string, err error) {
	path, err := Path()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path + ".bak")
	if err != nil {
		return "", fmt.Errorf("no backup at %s: %w", path+".bak", err)
	}
	var f fileConfig
	if err := yaml.Unmarshal(data, &f); err != nil {
		return "", fmt.Errorf("the backup %s is also invalid: %w", path+".bak", err)
	}
	// Preserve the current (broken) file as config.yml.broken BEFORE overwriting
	// it — it holds the user's edits and is otherwise the only copy. If that
	// preservation fails, abort rather than silently destroy it: a failed
	// restore the user can retry beats one that loses their file.
	if cur, rerr := os.ReadFile(path); rerr == nil {
		broken := path + ".broken"
		if werr := os.WriteFile(broken, cur, 0o600); werr != nil {
			return "", fmt.Errorf("refusing to overwrite %s: could not preserve it as %s first: %w", path, broken, werr)
		}
		brokenSaved = broken
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return brokenSaved, nil
}

// Repair auto-fixes the semantic problems Validate reports that have a safe,
// unambiguous resolution, returning the repaired config plus a list of what it
// changed and what still needs a human. Safe fixes: a dangling default_model is
// reset to the first entry; a dangling lite_model is cleared. A duplicate model
// or a half-filled entry is reported as unfixable — the intended value can't be
// guessed, so it's left for the user.
//
// PR1 layers endpoint-level auto-fixes on top of the legacy Models fixes
// (design §14.2): dangling Default resets to the first endpoint's first
// model; dangling Lite clears; an empty endpoint (no models) is deleted; Lite
// == Default clears Lite. Duplicate endpoint id, illegal id chars, missing
// model name, and duplicate model within one endpoint are unfixable (can't
// guess the intended value). Like Validate, the endpoint-level branch only
// runs on the pure new schema (Endpoints set, Models empty) to avoid
// double-acting on a migrated flat config; PR4 lifts that guard.
func (c Config) Repair() (repaired Config, fixed, unfixable []string) {
	repaired = c

	// PR5 lifted the "pure new schema" guard from PR1 — Config.Models is
	// deleted, so every config is on the new schema. Endpoint-level repair
	// always runs.

	// Scan for unfixable problems first so the auto-fixes below don't
	// act on garbage (e.g. an illegal id can't be safely renamed, so
	// the user must fix it before any auto-reset of Default makes
	// sense).
	seenID := make(map[string]bool, len(repaired.Endpoints))
	for i, ep := range repaired.Endpoints {
		if strings.TrimSpace(ep.ID) == "" {
			unfixable = append(unfixable, fmt.Sprintf("endpoints[%d] has no id — add one", i))
		} else if !isValidEndpointID(ep.ID) {
			unfixable = append(unfixable, fmt.Sprintf("endpoint id %q contains illegal chars — rename", ep.ID))
		}
		if seenID[ep.ID] {
			unfixable = append(unfixable, fmt.Sprintf("duplicate endpoint id %q — rename one", ep.ID))
		}
		seenID[ep.ID] = true

		seenModel := make(map[string]bool, len(ep.Models))
		for j, m := range ep.Models {
			if strings.TrimSpace(m.Model) == "" {
				unfixable = append(unfixable, fmt.Sprintf("endpoint %q models[%d] has no model name — add one or remove it", ep.ID, j))
				continue
			}
			if seenModel[m.Model] {
				unfixable = append(unfixable, fmt.Sprintf("duplicate model %q in endpoint %q — remove one", m.Model, ep.ID))
			}
			seenModel[m.Model] = true
		}
	}

	// Auto-fixes (safe, no guessing).

	// Delete empty endpoints (no models). These are unusable and a
	// dangling-Default reset below would have nothing to point at if all
	// endpoints were empty.
	var kept []Endpoint
	for _, ep := range repaired.Endpoints {
		if len(ep.Models) == 0 {
			fixed = append(fixed, fmt.Sprintf("deleted empty endpoint %q (had no models)", ep.ID))
			continue
		}
		kept = append(kept, ep)
	}
	repaired.Endpoints = kept

	// Find the first non-empty endpoint + its first model — the reset
	// target for a dangling Default. If there are none, leave Default
	// for the user (all-empty config is the pre-onboarding state).
	var firstEpID, firstModel string
	for _, ep := range repaired.Endpoints {
		if len(ep.Models) > 0 {
			firstEpID = ep.ID
			firstModel = ep.Models[0].Model
			break
		}
	}
	if repaired.Default != "" {
		if _, _, ok := repaired.resolveCompositeID(repaired.Default); !ok {
			if firstEpID != "" {
				newDefault := firstEpID + "::" + firstModel
				fixed = append(fixed, fmt.Sprintf("reset default %q → %q (first endpoint's first model)", repaired.Default, newDefault))
				repaired.Default = newDefault
			} else {
				fixed = append(fixed, fmt.Sprintf("cleared default %q (no endpoints with models to fall back to)", repaired.Default))
				repaired.Default = ""
			}
		}
	}
	if repaired.Lite != "" {
		// Lite dangles OR Lite == Default → clear. The "==" check is on
		// the raw composite-id strings — endpoint IDs must match
		// ^[a-zA-Z0-9_-]+$ (no spaces, no case variation), so two
		// different strings can never resolve to the same endpoint+model
		// in practice. Validate rejects any id that would; reaching here
		// with a valid composite id means the string form is canonical.
		_, _, liteOK := repaired.resolveCompositeID(repaired.Lite)
		if !liteOK || repaired.Lite == repaired.Default {
			fixed = append(fixed, fmt.Sprintf("cleared lite %q (matched no endpoint+model or equals default)", repaired.Lite))
			repaired.Lite = ""
		}
	}

	return repaired, fixed, unfixable
}
