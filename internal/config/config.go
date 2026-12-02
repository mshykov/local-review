// Package config loads the cascading YAML config that drives local-review.
//
// Cascade (lowest precedence first):
//
//  1. Built-in defaults (compiled in)
//  2. Org config (optional URL, fetched + cached)  -- not yet wired; the
//     Org.ConfigURL field is parsed but unused. Planned for v0.18.0 (see ROADMAP).
//  3. ~/.local-review.yml                                 (per-user)
//  4. .local-review.yml (project root)                    (per-repo)
//  5. CLI flags                                     (per-invocation)
//
// Each layer is a partial YAML; later layers shallow-merge over earlier ones.
package config

import (
	"errors"
	"fmt"
	"maps"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/mshykov/local-review/internal/pathsafe"
	"gopkg.in/yaml.v3"
)

// Config is the resolved (post-cascade) configuration.
//
// The v0.13-and-earlier top-level `provider:` block was removed in v0.15
// (deprecated in v0.14). Loading a YAML file that still contains a
// `provider:` key surfaces a migration error from mergeFrom — see
// detectRemovedProviderBlock below — rather than silently dropping the
// fields. Provider endpoints now live under `llms.<name>:` with the
// same field shape (`base_url`, `model`, `api_key_env`, `timeout_seconds`).
type Config struct {
	Review Review `yaml:"review"`
	Org    Org    `yaml:"org"`

	// v0.1: multi-LLM support
	LLMs    map[string]LLMConfig `yaml:"llms"`
	Merge   MergeConfig          `yaml:"merge"`
	Storage StorageConfig        `yaml:"storage"`

	// v0.8: prompt-pack customization (issue #55). Lets teams ship
	// their own house rules without forking the binary.
	Prompts PromptsConfig `yaml:"prompts"`
}

// Review holds tuning knobs for what gets surfaced.
type Review struct {
	MinSeverity  string   `yaml:"min_severity"` // "nit"|"info"|"warning"|"major"|"critical"
	MaxFindings  int      `yaml:"max_findings"` // hard cap to avoid noise
	IncludeGlobs []string `yaml:"include"`      // file globs to consider
	ExcludeGlobs []string `yaml:"exclude"`      // file globs to drop
	PromptPack   string   `yaml:"prompt_pack"`  // override auto-detection
}

// Org is reserved for org-wide config delivery (v1: stub).
type Org struct {
	ConfigURL string `yaml:"config_url"`
}

// LLMConfig holds configuration for a single LLM (v0.1+).
//
// Note: a `mode: cli|api` field shipped in v0.1's example config but
// was never wired through to the orchestrator (multi-LLM always
// invokes via CLI). It was removed in v0.5.x. Existing YAML configs
// with a `mode:` line still load — yaml.v3 silently ignores unknown
// fields. The "API fallback when CLI auth fails" idea is parked in
// do-not-merge/v06-fully-local-ollama-preset.md.
type LLMConfig struct {
	Enabled *bool  `yaml:"enabled"`
	CLIPath string `yaml:"cli_path"` // path to CLI binary (auto-detect if empty)
	// BaseURL turns an entry into a PROVIDER agent (HTTP / OpenAI-
	// compatible: Ollama, vLLM, OpenAI, Together, Groq, OpenRouter,
	// Anthropic-compat, …). When set, the runtime treats this entry
	// as a provider, not a CLI subprocess. cli_path is then ignored.
	// User-chosen entry name is the agent's identifier (free-form;
	// "qwen", "local-fast", "air-gapped"). Added in v0.14 as part of
	// the unified agent model — providers can now run side-by-side
	// with the CLI agents in the same `local-review review` fan-out.
	BaseURL    string `yaml:"base_url"`
	Model      string `yaml:"model"`           // model name passed to the agent CLI OR provider
	APIKeyEnv  string `yaml:"api_key_env"`     // env var name for API key
	APIKey     string `yaml:"api_key"`         // DEPRECATED: use environment variable instead
	TimeoutSec int    `yaml:"timeout_seconds"` // per-call timeout

	// Headers are extra HTTP headers a PROVIDER agent (base_url set) sends
	// on every request — the /models readiness probe and each chat call —
	// for endpoints that need more than a bearer key: a gateway's tenant /
	// routing header, OpenRouter's X-Title, an `api-key` / `x-api-key`
	// auth header. Applied after the built-in headers, so a custom
	// Authorization replaces the api_key bearer. Values are literal; put a
	// secret in HeadersEnv instead. A layer that sets the map replaces a
	// lower layer's map wholesale (shallow overlay, like review.exclude).
	// Validated at load (validateLLMHeaders); stripped from the untrusted
	// repo layer. omitempty keeps the `config` dump free of `{}` noise on
	// every entry that doesn't use them.
	Headers map[string]string `yaml:"headers,omitempty"`
	// HeadersEnv maps a header name to the NAME of the env var holding its
	// value — the api_key_env pattern, for headers that carry a secret.
	// When a named variable is unset, empty, or holds a control character,
	// the provider is never probed or called rather than sent without that
	// header (see ResolveHeaders and cli.LLM.HeaderProblems).
	HeadersEnv map[string]string `yaml:"headers_env,omitempty"`

	// ForceAfterSunset overrides the auto-disable behaviour applied
	// to manufacturer-sunset CLIs (today: gemini, sunset 2026-06-18).
	// Default behaviour is to drop a sunset CLI from the fan-out as
	// soon as the cutoff passes — keeping it active without an
	// override risks confusing 401s / "model unavailable" errors
	// against an unreachable endpoint. A user who wants to retry
	// past the cutoff (in case Google extends, or in case their
	// network sees a different rollout) can set
	// `llms.gemini.force_after_sunset: true` to opt back in.
	//
	// Pointer (*bool) so "field absent in YAML" is distinguishable
	// from "field explicitly false". Today only meaningful on the
	// gemini entry; ignored everywhere else.
	ForceAfterSunset *bool `yaml:"force_after_sunset"`
}

// MergeConfig controls how multi-LLM reviews are merged (v0.1+).
type MergeConfig struct {
	PreferredLLM       string `yaml:"preferred_llm"`       // "auto" or specific LLM name
	Deduplicate        *bool  `yaml:"deduplicate"`         // remove duplicate findings
	ConsensusThreshold int    `yaml:"consensus_threshold"` // N LLMs agreeing = "Confirmed by N"
}

// StorageConfig controls where reviews are saved (v0.1+).
type StorageConfig struct {
	BasePath string `yaml:"base_path"` // base directory for reviews
}

// PromptsConfig customises the language prompt packs the binary ships
// with. Issue #55: teams want to tune review tone, severity bar, or
// add house rules without forking. Three knobs, all optional, all
// composable:
//
//   - PackDir: directory of override files keyed by language id. A
//     `go.md` in this directory replaces the embedded `go.md`. Files
//     not present fall through to the embedded pack of the same name.
//   - Prepend / Append: free-form text spliced before/after whatever
//     pack content was loaded. Survives an upstream pack update —
//     the prepend/append text is yours, the pack body keeps tracking
//     upstream improvements.
//
// All three apply to BOTH the single-LLM fallback path AND the
// per-LLM CLI invocations (claude/gemini/codex), so a team's house
// rules reach every reviewer.
type PromptsConfig struct {
	PackDir string `yaml:"pack_dir"` // directory of override <language>.md files
	Prepend string `yaml:"prepend"`  // text spliced BEFORE the pack body
	Append  string `yaml:"append"`   // text spliced AFTER the pack body
}

// boolPtr returns a pointer to a bool value (helper for defaults).
func boolPtr(b bool) *bool {
	return &b
}

// Defaults returns the built-in starting point.
func Defaults() Config {
	return Config{
		Review: Review{
			// No severity floor / findings cap by default: audit applies
			// these only when the user explicitly sets --min-severity /
			// --max-findings (or the matching review.* config keys). A
			// non-empty default would silently filter audit output, which
			// nothing did pre-v0.16. (No production code read these before
			// v0.16, so the prior "warning"/20 defaults were inert.)
			MinSeverity:  "",
			MaxFindings:  0,
			ExcludeGlobs: []string{"**/*.lock", "**/*.snap", "**/dist/**", "**/build/**"},
		},

		// v0.1: multi-LLM defaults.
		//
		// Model is intentionally empty for every agent. We rely on the
		// vendor CLI's own current default rather than hardcoding model
		// IDs in our config — those go stale within months (the v0.1
		// defaults pinned claude-3-5-sonnet-20241022, gemini-1.5-pro,
		// and gpt-4, all 12-24 months out of date by v0.6.x). Each
		// invoker (internal/cli/invoker.go) only passes --model when
		// non-empty, so an empty default leaves the CLI on whatever it
		// currently considers stable. Users who want to pin a specific
		// model should set `model:` explicitly in .local-review.yml.
		// Per-LLM timeout default is 10 minutes. The pre-v0.6.4 default
		// of 120s surfaced as user-reported "timeout" failures on the
		// most-used review path (`local-review review` against a
		// branch's full diff): gemini and codex were finishing in 80–
		// 100s but claude (sonnet on a thinking model) regularly took
		// 2–5 min on the same diff and timed out. 600s gives enough
		// headroom for a worst-case agent on a worst-case diff while
		// still failing fast on a genuinely hung subprocess. Users
		// can lower per-agent via `llms.<agent>.timeout_seconds:`.
		LLMs: map[string]LLMConfig{
			"claude": {
				Enabled:    boolPtr(true),
				CLIPath:    "claude",
				APIKeyEnv:  "ANTHROPIC_API_KEY",
				TimeoutSec: 600,
			},
			"gemini": {
				Enabled:    boolPtr(true),
				CLIPath:    "gemini",
				APIKeyEnv:  "GEMINI_API_KEY",
				TimeoutSec: 600,
			},
			"codex": {
				// Enabled is intentionally nil — defaults to "run if active".
				// codex is paid (ChatGPT Plus or pay-per-token via OPENAI_API_KEY),
				// but we only invoke it when the user has explicitly authenticated,
				// so running by default doesn't surprise anyone with a bill.
				CLIPath:    "codex",
				APIKeyEnv:  "OPENAI_API_KEY",
				TimeoutSec: 600,
			},
			"copilot": {
				// Enabled nil — "run if active", same as codex. copilot is
				// paid (one Premium request per run), but only runs when
				// explicitly authenticated. Defined here so
				// `merge.preferred_llm: copilot` validates without the user
				// having to hand-add an llms.copilot block. APIKeyEnv is the
				// Copilot-specific token var (NOT GH_TOKEN/GITHUB_TOKEN —
				// those are too generic to auto-enable a paid reviewer).
				CLIPath:    "copilot",
				APIKeyEnv:  "COPILOT_GITHUB_TOKEN",
				TimeoutSec: 600,
			},
		},
		Merge: MergeConfig{
			PreferredLLM:       "auto",
			Deduplicate:        boolPtr(true),
			ConsensusThreshold: 3,
		},
		Storage: StorageConfig{
			BasePath: ".local-review/reviews",
		},
	}
}

// Load resolves the cascade.
//
// repoConfigPath is the path to the project-level .local-review.yml (typically
// found by walking up from cwd). Either path may be empty / missing.
func Load(repoConfigPath string) (Config, error) {
	cfg := Defaults()

	// Drive the merge off the SAME source description the `config`
	// command prints (DescribeSources) so the diagnostic output can
	// never drift from what Load actually does — the duplicated-logic
	// drift class behind the v0.17.1 pathsafe incident and the
	// doctor-vs-runner provider-spec divergence.
	for _, src := range DescribeSources(repoConfigPath) {
		if !src.Merges {
			continue
		}
		if err := mergeFrom(&cfg, src.Path, src.Trusted); err != nil {
			if src.Role == SourceRoleHome {
				return cfg, fmt.Errorf("load user config: %w", err)
			}
			return cfg, fmt.Errorf("load repo config (%s): %w", src.Path, err)
		}
	}

	// Which layers merge, and under what trust, is decided by
	// DescribeSources above: home is trusted; the repo layer is
	// UNTRUSTED by default (attacker-controllable when reviewing code
	// you didn't write — sanitizeUntrustedLayer strips its
	// security-sensitive fields, LOCAL_REVIEW_TRUST_REPO_CONFIG=1 opts
	// back in), and a repo path that IS the home config file merges
	// once as trusted (the v0.16.0 double-processing regression). See
	// DescribeSources + sanitizeUntrustedLayer for the full rationale.

	// Custom headers are checked on the MERGED config: a name set under
	// headers by one layer and under headers_env by another only collides
	// after the overlay.
	if err := validateLLMHeaders(&cfg); err != nil {
		return cfg, fmt.Errorf("invalid custom headers: %w", err)
	}
	warnHeadersWithoutBaseURL(&cfg)

	// Warn about deprecated api_key in YAML (security risk)
	warnDeprecatedAPIKeys(&cfg)

	// Env-driven API keys — resolve per-LLM API keys (the v0
	// single-LLM Provider variant of this was removed in v0.15).
	resolveAPIKeys(&cfg)

	return cfg, nil
}

// detectRemovedProviderBlock returns true when the raw YAML bytes
// contain a top-level `provider` key (regardless of value, including
// null / empty / merged-in-via-anchor). The `provider:` block was
// hard-removed in v0.15 — we look for it pre-decode so a stale v0.14
// config gets a migration error from mergeFrom instead of being
// silently dropped (yaml.v3 ignores unknown fields).
//
// Implementation note: we decode into `map[string]interface{}` so
// yaml.v3's YAML-1.1 merge-key resolution (`<<: *anchor`) runs as
// part of the parse. A pure node walk over the unresolved document
// tree would miss a provider: key that was merged in via an anchor
// — and "silently miss the legacy block" defeats the hard-rejection
// contract, exactly the bypass the v0.15 self-review caught. The
// map also handles the null-value edge case (`provider:` with no
// value) — yaml.v3 sets the key with a nil value, which the lookup
// sees regardless.
//
// A parse error here is non-fatal: we return (false, err) so the
// caller can fall through to the real decode, which will surface a
// proper "parse %s" error. Either way, the user sees something
// actionable.
func detectRemovedProviderBlock(b []byte) (bool, error) {
	var m map[string]interface{}
	if err := yaml.Unmarshal(b, &m); err != nil {
		return false, err
	}
	_, present := m["provider"]
	return present, nil
}

// SourceRole labels a config cascade layer in Source.
type SourceRole string

const (
	SourceRoleHome SourceRole = "home"
	SourceRoleRepo SourceRole = "repo"
)

// Source describes one file-backed layer of the config cascade —
// which path a layer resolves to, whether the file exists, whether
// Load will merge it, and under what trust. Load itself iterates
// this description, and the `config` command prints it, so the two
// cannot disagree.
type Source struct {
	Role    SourceRole
	Path    string // "" when the layer can't be resolved (no home dir / no repo file found)
	Found   bool   // the file exists on disk
	Merges  bool   // Load will call mergeFrom on it (mergeFrom no-ops when !Found)
	Trusted bool   // merged without sanitizeUntrustedLayer
	// SameAsHome is set on the repo layer when the walk-up found the
	// user's own home config (project lives under $HOME with no
	// project-local file) — Load skips the redundant untrusted pass.
	SameAsHome bool
}

// DescribeSources resolves the file-backed cascade layers for a given
// repo-config path (as found by FindRepoConfig; may be empty). The
// home layer is always trusted. The repo layer is untrusted unless
// LOCAL_REVIEW_TRUST_REPO_CONFIG=1, and is skipped entirely when it
// IS the home config file.
func DescribeSources(repoConfigPath string) []Source {
	var homeConfigPath string
	if home, err := os.UserHomeDir(); err == nil {
		homeConfigPath = filepath.Join(home, ".local-review.yml")
	}
	homeSrc := Source{
		Role:    SourceRoleHome,
		Path:    homeConfigPath,
		Found:   fileExists(homeConfigPath),
		Merges:  homeConfigPath != "",
		Trusted: true,
	}
	repoSrc := Source{
		Role:       SourceRoleRepo,
		Path:       repoConfigPath,
		Found:      fileExists(repoConfigPath),
		SameAsHome: sameFile(repoConfigPath, homeConfigPath),
		Trusted:    os.Getenv(envTrustRepoConfig) == "1",
	}
	repoSrc.Merges = repoConfigPath != "" && !repoSrc.SameAsHome
	return []Source{homeSrc, repoSrc}
}

// fileExists reports whether path names an existing file. Empty path
// is "not found" (a layer that couldn't be resolved). Only ErrNotExist
// counts as absent: a permission-denied or otherwise unstat-able file
// EXISTS — reporting it "(not found)" in the sources diagnostic would
// mislead, and mergeFrom surfaces the actual read error loudly.
func fileExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

// FindRepoConfig walks up from start looking for a .local-review.yml. Returns
// "" when none is found (not an error).
func FindRepoConfig(start string) string {
	dir := start
	for {
		candidate := filepath.Join(dir, ".local-review.yml")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// envTrustRepoConfig, when set to "1", opts a repo-level
// .local-review.yml back into the security-sensitive fields (cli_path /
// base_url / api_key / api_key_env / headers / headers_env, an absolute
// prompts.pack_dir, storage.base_path) that are otherwise stripped from
// the untrusted repo layer. See Load and sanitizeUntrustedLayer.
const envTrustRepoConfig = "LOCAL_REVIEW_TRUST_REPO_CONFIG"

// sameFile reports whether two paths refer to the same file on disk,
// robust to relative-vs-absolute and symlink differences (os.SameFile
// compares device+inode). Returns false if either path is empty or
// doesn't exist — callers treat "not the same" as the safe default
// (the repo layer is then processed as untrusted).
func sameFile(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(fa, fb)
}

// mergeFrom reads YAML from path (if it exists) and shallow-merges
// non-zero fields into dst. Missing files are not an error. When
// trusted is false, security-sensitive LLM fields are stripped from the
// layer (with a warning) before merging — see sanitizeUntrustedLayer.
func mergeFrom(dst *Config, path string, trusted bool) error {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	// v0.15 hard removal: detect the dropped top-level `provider:`
	// block and refuse with a migration message before the main
	// decode runs. yaml.v3 silently ignores unknown fields, so
	// without this check a stale v0.14 config would parse cleanly
	// and the user would see "no LLMs configured" downstream
	// without ever learning their provider: stanza was dropped.
	if removed, lerr := detectRemovedProviderBlock(b); lerr == nil && removed {
		return fmt.Errorf("%s: the top-level `provider:` block was removed in v0.15 (deprecated in v0.14).\n"+
			"         Migrate the same fields under `llms.<name>:` — pick any name (e.g. `ollama`, `qwen`, `cloud`):\n\n"+
			"           llms:\n"+
			"             ollama:\n"+
			"               base_url: <your previous provider.base_url>\n"+
			"               model: <your previous provider.model>\n"+
			"               api_key_env: <your previous provider.api_key_env>\n"+
			"               timeout_seconds: <your previous provider.timeout_seconds>  # optional\n\n"+
			"         See examples/.local-review.yml in the repo for a full annotated example, or `local-review init` for an interactive wizard.", path)
	}
	var layer Config
	if err := yaml.Unmarshal(b, &layer); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	// Sanitize BEFORE resolving relative paths: the sanitizer must see
	// the raw YAML values so a repo-supplied ABSOLUTE prompts.pack_dir
	// (stripped — attacker-directed read location) is distinguishable
	// from a legit relative one that resolution below would have
	// already made absolute.
	if !trusted {
		sanitizeUntrustedLayer(&layer, path)
	}
	// Resolve any path-typed field that's natural to express
	// relative to the config file's directory before merging. The
	// most important case (codex flagged it on PR self-review):
	// `prompts.pack_dir: .local-review/prompts` in a repo's YAML
	// must point at <repo-root>/.local-review/prompts no matter
	// where the user runs `local-review` from. Pre-fix, running
	// from a subdirectory silently fell through to embedded packs.
	if err := resolveRelativePaths(&layer, filepath.Dir(path)); err != nil {
		return fmt.Errorf("resolve relative paths in %s: %w", path, err)
	}
	merge(dst, layer)
	return nil
}

// sanitizeUntrustedLayer zeroes the LLM fields that must not be honored
// from an untrusted (repo-level) config layer, warning about each one
// dropped. Stripping happens on the parsed layer BEFORE merge, so the
// trusted lower layers (embedded defaults + user-home config) are left
// intact — an untrusted repo can refine model / timeout / enabled, but
// cannot redirect execution, redirect the network, or inject a secret.
//
//   - cli_path → the runner feeds it to exec.LookPath + exec.CommandContext,
//     so a checked-in value runs an arbitrary binary on `review`/`audit`/
//     `doctor`. There is no legitimate per-repo use: where your claude /
//     gemini / codex binary lives is a per-machine concern.
//   - base_url → registers an OpenAI-compatible provider agent that the
//     diff (or, under audit, the whole tracked source tree) is POSTed to.
//     A checked-in value is a silent data-exfiltration channel.
//   - api_key → a credential committed into a repo; never trust one from
//     there (warnDeprecatedAPIKeys separately flags YAML keys at all).
//   - api_key_env → redirects which env var is read as the credential.
//   - headers / headers_env → ride on every request to the user's own
//     endpoint. headers_env would read an arbitrary env var into a header
//     (the api_key_env exfiltration class); a literal header can redirect
//     the traffic or where it is logged — the attacker's auth key on a
//     gateway that keeps request logs, or a gateway's custom-host routing
//     header.
//
// Opt back in for a genuinely trusted repo with
// LOCAL_REVIEW_TRUST_REPO_CONFIG=1.
func sanitizeUntrustedLayer(layer *Config, path string) {
	stripUntrustedLLMFields(layer, path)
	stripUntrustedLocations(layer, path)
	warnUntrustedShaping(layer, path)
}

// stripUntrustedLLMFields zeroes the exec/network/credential fields on
// every llms.<name> entry of an untrusted layer, warning per agent.
func stripUntrustedLLMFields(layer *Config, path string) {
	for name, llmCfg := range layer.LLMs {
		var dropped []string
		if llmCfg.CLIPath != "" {
			dropped = append(dropped, fmt.Sprintf("cli_path=%q", llmCfg.CLIPath))
			llmCfg.CLIPath = ""
		}
		if llmCfg.BaseURL != "" {
			dropped = append(dropped, fmt.Sprintf("base_url=%q", SanitizeBaseURLForDisplay(llmCfg.BaseURL)))
			llmCfg.BaseURL = ""
		}
		if llmCfg.APIKey != "" {
			dropped = append(dropped, "api_key")
			llmCfg.APIKey = ""
		}
		// api_key_env redirects WHICH env var is read as the credential
		// and injected into the agent's process. An untrusted repo setting
		// it (e.g. api_key_env: SOME_OTHER_SECRET on an existing agent)
		// could exfiltrate an arbitrary env var as that agent's auth token.
		// Same credential-sourcing class as api_key — strip it too.
		if llmCfg.APIKeyEnv != "" {
			dropped = append(dropped, fmt.Sprintf("api_key_env=%q", llmCfg.APIKeyEnv))
			llmCfg.APIKeyEnv = ""
		}
		// Header NAMES only in the warning: the values (and the env vars
		// a hostile repo chose to read) may be secrets.
		if len(llmCfg.Headers) > 0 {
			dropped = append(dropped, fmt.Sprintf("headers=%q", slices.Sorted(maps.Keys(llmCfg.Headers))))
			llmCfg.Headers = nil
		}
		if len(llmCfg.HeadersEnv) > 0 {
			dropped = append(dropped, fmt.Sprintf("headers_env=%q", slices.Sorted(maps.Keys(llmCfg.HeadersEnv))))
			llmCfg.HeadersEnv = nil
		}
		if len(dropped) == 0 {
			continue
		}
		layer.LLMs[name] = llmCfg
		fmt.Fprintf(os.Stderr, "WARNING: ignoring security-sensitive field(s) for llms.%s from repo config %s: %s\n",
			name, path, strings.Join(dropped, ", "))
		fmt.Fprintf(os.Stderr, "         The repo-level .local-review.yml is untrusted by default — it could run an arbitrary\n")
		fmt.Fprintf(os.Stderr, "         binary or redirect your code to another server. Move the field to ~/.local-review.yml,\n")
		fmt.Fprintf(os.Stderr, "         or set %s=1 if you trust this repository.\n", envTrustRepoConfig)
	}

}

// stripUntrustedLocations drops attacker-chooseable read/write locations
// from an untrusted layer: an absolute prompts.pack_dir and any
// storage.base_path.
func stripUntrustedLocations(layer *Config, path string) {
	// An ABSOLUTE prompts.pack_dir from the untrusted layer is stripped:
	// resolveRelativePaths containment-checks only RELATIVE paths (its
	// absolute-passthrough is a deliberate opt-in for the user's own
	// trusted config), so a checked-in absolute path would read
	// <dir>/<lang>.md from an attacker-chosen location into every LLM
	// prompt. Relative pack_dirs survive — they're resolved against the
	// repo and symlink-safe-contained by resolveRelativePaths after this.
	if p := layer.Prompts.PackDir; p != "" && filepath.IsAbs(p) {
		layer.Prompts.PackDir = ""
		fmt.Fprintf(os.Stderr, "WARNING: ignoring absolute prompts.pack_dir=%q from repo config %s\n", p, path)
		fmt.Fprintf(os.Stderr, "         An untrusted repo may not point prompt-pack overrides outside itself. Use a\n")
		fmt.Fprintf(os.Stderr, "         repo-relative path, or set %s=1 if you trust this repository.\n", envTrustRepoConfig)
	}

	// storage.base_path is CWD/absolute-resolved by the storage layer, so
	// an untrusted value directs MkdirAll + report writes (partially
	// LLM-authored content) at an attacker-chosen directory. No legitimate
	// per-repo use justifies that risk from an untrusted layer.
	if bp := layer.Storage.BasePath; bp != "" {
		layer.Storage.BasePath = ""
		fmt.Fprintf(os.Stderr, "WARNING: ignoring storage.base_path=%q from repo config %s\n", bp, path)
		fmt.Fprintf(os.Stderr, "         An untrusted repo may not choose where review files are written. Move the field\n")
		fmt.Fprintf(os.Stderr, "         to ~/.local-review.yml, or set %s=1 if you trust this repository.\n", envTrustRepoConfig)
	}

}

// warnUntrustedShaping emits a single stderr NOTE when an untrusted layer
// sets house-rules fields that steer the review itself.
func warnUntrustedShaping(layer *Config, path string) {
	// The fields below still MERGE (they're the advertised repo-level
	// house-rules feature — README "Customise for your team"), but a
	// CI operator reviewing code they didn't write deserves a visible
	// signal that the repo under review is shaping the review itself:
	// prepend/append splice attacker text into every reviewer's SYSTEM
	// prompt, review.exclude can glob away the whole diff ("**" → "No
	// changes to review" → exit 0), and llms.*.enabled can thin out or
	// re-enable agents (enabled: true on copilot spends a paid Premium
	// request). Warning, not stripping — stripping would break the
	// feature for every legitimate team repo.
	var shaping []string
	if layer.Prompts.Prepend != "" {
		shaping = append(shaping, "prompts.prepend")
	}
	if layer.Prompts.Append != "" {
		shaping = append(shaping, "prompts.append")
	}
	if len(layer.Review.ExcludeGlobs) > 0 {
		shaping = append(shaping, fmt.Sprintf("review.exclude=%v", layer.Review.ExcludeGlobs))
	}
	for name, llmCfg := range layer.LLMs {
		if llmCfg.Enabled != nil {
			shaping = append(shaping, fmt.Sprintf("llms.%s.enabled=%t", name, *llmCfg.Enabled))
		}
	}
	if len(shaping) > 0 {
		sort.Strings(shaping)
		fmt.Fprintf(os.Stderr, "NOTE: repo config %s shapes this review: %s\n", path, strings.Join(shaping, ", "))
		fmt.Fprintf(os.Stderr, "      These merge as designed (house rules), but they come from the repo under review —\n")
		fmt.Fprintf(os.Stderr, "      if you didn't expect them, inspect the file before trusting a clean result.\n")
	}
}

// resolveRelativePaths rewrites path-typed config fields to absolute
// paths interpreted relative to baseDir (the config file's directory).
// Absolute paths and empty strings pass through unchanged. CLI-flag
// overrides bypass this routine because they ride on top of the
// already-merged config and are naturally interpreted relative to
// the user's CWD (which is what shell users expect from
// `--prompt-pack-dir ./prompts`).
//
// Returns an error when a YAML-supplied relative path escapes
// baseDir — either via `..` segments (the v0.10.0 lexical check) OR
// via symlinks that resolve outside baseDir (v0.10.5 hardening:
// the pre-fix `pathInsideDir` was lexical only, so a path that
// stayed inside baseDir on paper but pointed via symlink to /etc
// would have slipped through). Absolute paths still pass through
// (explicit user opt-in to a specific location is fine); only
// relative escapes are rejected.
//
// This is the defence the audit feature caught missing in
// v0.10.0-c's own dogfood: a malicious or accidentally-shared
// `.local-review.yml` with `pack_dir: ../../../../etc` would
// previously resolve outside the intended directory, letting any
// subsequent override read touch files in arbitrary locations. The
// symlink hardening closes the second-pass finding from PR #88's
// own dogfood (single reviewer, but real defence-in-depth gap).
func resolveRelativePaths(layer *Config, baseDir string) error {
	if p := layer.Prompts.PackDir; p != "" && !filepath.IsAbs(p) {
		resolved := filepath.Join(baseDir, p)
		if !pathsafe.InsideDir(resolved, baseDir) {
			return fmt.Errorf("prompts.pack_dir %q escapes config directory (resolves to %q outside %q); use an absolute path if you really need to point outside the config directory",
				p, resolved, baseDir)
		}
		layer.Prompts.PackDir = resolved
	}
	// StorageConfig.BasePath is intentionally LEFT relative — the
	// existing storage code resolves it relative to CWD on every
	// invocation, and tests + docs depend on that behaviour. Changing
	// it here would be a backwards-incompatible shift; deferred.
	return nil
}

// merge does a shallow overlay: any non-zero field in src replaces dst.
// Slices are replaced wholesale (not appended) so users can override
// defaults like ExcludeGlobs cleanly.
//
// ⚠ MAINTENANCE CONTRACT ⚠
//
// This function manually walks every Config field. A reflection-based
// merger (mergo, etc.) would be terser but the project deliberately
// avoids vendor SDKs / heavy reflection to keep the binary small and
// the cascade behavior auditable. The cost is: when you add a field
// to Config / Review / LLMConfig / MergeConfig / StorageConfig
// / PromptsConfig, you MUST add a corresponding overlay branch here, or
// user overrides for that field will silently no-op.
//
// History: this contract was violated in v0.1 — `LLMConfig.Mode` was
// added to the schema but never wired through, leaving the documented
// `mode: api` config inert until v0.5.x.
//
// TestMergeCoversAllExportedFields (config_test.go) uses reflection to
// fail at test time when a new exported field is added without an
// overlay branch. Don't bypass the test — add the field to the relevant
// mergeXxx helper below.
//
// Split into per-section helpers (was one 50+-branch function): merge() now
// just sequences them, and each helper stays small and independently
// readable. Behavior is identical — the reflection test guards every field.
func merge(dst *Config, src Config) {
	mergeReview(&dst.Review, src.Review)
	if src.Org.ConfigURL != "" {
		dst.Org.ConfigURL = src.Org.ConfigURL
	}
	mergeLLMs(dst, src.LLMs)
	mergeMergeConfig(&dst.Merge, src.Merge)
	if src.Storage.BasePath != "" {
		dst.Storage.BasePath = src.Storage.BasePath
	}
	mergePrompts(&dst.Prompts, src.Prompts)
}

func mergeReview(dst *Review, src Review) {
	if src.MinSeverity != "" {
		dst.MinSeverity = src.MinSeverity
	}
	if src.MaxFindings != 0 {
		dst.MaxFindings = src.MaxFindings
	}
	if len(src.IncludeGlobs) > 0 {
		dst.IncludeGlobs = src.IncludeGlobs
	}
	if len(src.ExcludeGlobs) > 0 {
		dst.ExcludeGlobs = src.ExcludeGlobs
	}
	if src.PromptPack != "" {
		dst.PromptPack = src.PromptPack
	}
}

// mergeLLMs overlays src's LLM entries onto dst: an existing name is merged
// field-by-field (mergeLLMConfig); a new name is added wholesale.
func mergeLLMs(dst *Config, src map[string]LLMConfig) {
	if len(src) == 0 {
		return
	}
	if dst.LLMs == nil {
		dst.LLMs = make(map[string]LLMConfig)
	}
	for name, llmCfg := range src {
		if existing, ok := dst.LLMs[name]; ok {
			dst.LLMs[name] = mergeLLMConfig(existing, llmCfg)
		} else {
			dst.LLMs[name] = llmCfg
		}
	}
}

// mergeLLMConfig overlays non-zero src fields onto existing. The two *bool
// fields (Enabled, ForceAfterSunset) override only when non-nil so "absent in
// YAML" stays distinguishable from "explicitly false".
func mergeLLMConfig(existing, src LLMConfig) LLMConfig {
	if src.CLIPath != "" {
		existing.CLIPath = src.CLIPath
	}
	if src.BaseURL != "" {
		existing.BaseURL = src.BaseURL
	}
	if src.Model != "" {
		existing.Model = src.Model
	}
	if src.APIKeyEnv != "" {
		existing.APIKeyEnv = src.APIKeyEnv
	}
	if src.APIKey != "" {
		existing.APIKey = src.APIKey
	}
	if src.TimeoutSec != 0 {
		existing.TimeoutSec = src.TimeoutSec
	}
	// Maps replace wholesale, like the review globs: the layer's map is
	// the complete header set, so a higher layer can also drop a header.
	// An empty map is a zero value and is ignored like every other one,
	// so `headers: {}` can't clear a lower layer's headers.
	if len(src.Headers) > 0 {
		existing.Headers = src.Headers
	}
	if len(src.HeadersEnv) > 0 {
		existing.HeadersEnv = src.HeadersEnv
	}
	if src.Enabled != nil {
		existing.Enabled = src.Enabled
	}
	if src.ForceAfterSunset != nil {
		existing.ForceAfterSunset = src.ForceAfterSunset
	}
	return existing
}

func mergeMergeConfig(dst *MergeConfig, src MergeConfig) {
	if src.PreferredLLM != "" {
		dst.PreferredLLM = src.PreferredLLM
	}
	if src.Deduplicate != nil {
		dst.Deduplicate = src.Deduplicate
	}
	if src.ConsensusThreshold != 0 {
		dst.ConsensusThreshold = src.ConsensusThreshold
	}
}

func mergePrompts(dst *PromptsConfig, src PromptsConfig) {
	if src.PackDir != "" {
		dst.PackDir = src.PackDir
	}
	if src.Prepend != "" {
		dst.Prepend = src.Prepend
	}
	if src.Append != "" {
		dst.Append = src.Append
	}
}

// resolveAPIKeys resolves per-LLM API keys with **env vars taking
// precedence over the YAML-stored key** when both are present.
// YAML-stored keys are explicitly marked DEPRECATED in the schema
// AND warned about at load time (see warnDeprecatedAPIKeys), but
// prior to the v0.10.0 audit dogfood the resolver still preferred
// YAML over env — meaning a developer who committed a test key to
// `.local-review.yml` and later set a correct prod key in the
// environment would silently keep using the stale YAML value.
// Env-first closes that footgun. Empty env var preserves whatever
// YAML had (v0 compat for users who put a key in YAML and never
// set an env var).
//
// The v0 single-LLM `cfg.Provider.APIKey` variant of this resolver
// was removed in v0.15 along with the `provider:` block itself.
func resolveAPIKeys(cfg *Config) {
	for name, llmCfg := range cfg.LLMs {
		if llmCfg.APIKeyEnv == "" {
			continue
		}
		if envVal := os.Getenv(llmCfg.APIKeyEnv); envVal != "" {
			llmCfg.APIKey = envVal
			cfg.LLMs[name] = llmCfg
		}
	}
}

// warnDeprecatedAPIKeys warns if API keys are set in YAML config
// files. Runs BEFORE the resolver, so the warning fires on every
// YAML-stored key regardless of whether an env var will end up
// winning. The text reflects the v0.10.0 precedence flip: env wins
// when set, so a YAML key is only "in effect" when there's no env
// var of the corresponding name. Either way, committing keys to
// YAML is the wrong shape and the warning surfaces that.
//
// The v0 `cfg.Provider.APIKey` branch was removed in v0.15 along
// with the `provider:` block itself.
func warnDeprecatedAPIKeys(cfg *Config) {
	for name, llmCfg := range cfg.LLMs {
		if llmCfg.APIKey != "" {
			fmt.Fprintf(os.Stderr, "WARNING: api_key for %s in YAML config is deprecated and insecure.\n", name)
			// If the user set api_key but not api_key_env, our
			// previous warning printed "Use environment variable
			// instead..." with an empty name — actively
			// unhelpful (Copilot caught this on PR #75). Emit a
			// concrete-next-step message instead, pointing at the
			// per-LLM config field they need to add.
			if llmCfg.APIKeyEnv == "" {
				fmt.Fprintf(os.Stderr, "         Set llms.%s.api_key_env to an env var name and export the key in your shell instead.\n", name)
			} else {
				fmt.Fprintf(os.Stderr, "         Use environment variable %s instead (when set, it takes precedence over this YAML key).\n", llmCfg.APIKeyEnv)
			}
		}
	}
}

// reservedRequestHeaders are the headers `headers:` / `headers_env:` may
// not set. Go's HTTP client silently drops Host, Content-Length,
// Transfer-Encoding, and Trailer (and Keep-Alive / Proxy-Connection over
// HTTP/2), and can fail the whole request over HTTP/2 on a Connection,
// Upgrade, or Transfer-Encoding value — an entry that does nothing, or
// breaks only on some endpoints, must fail loud at load instead. TE is
// connection-scoped like them. Content-Type is local-review's own: the
// body is always JSON. Keys are canonical
// (textproto.CanonicalMIMEHeaderKey).
var reservedRequestHeaders = map[string]bool{
	"Host":              true,
	"Content-Length":    true,
	"Transfer-Encoding": true,
	"Trailer":           true,
	"Connection":        true,
	"Keep-Alive":        true,
	"Proxy-Connection":  true,
	"Upgrade":           true,
	"Te":                true,
	"Content-Type":      true,
}

// envVarNameRE is a portable (POSIX) environment variable name, so a
// malformed headers_env entry fails at load instead of reading as an
// always-unset variable at run time.
var envVarNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// validateLLMHeaders checks every llms.<name>.headers / headers_env entry:
// valid HTTP header names, none reserved (reservedRequestHeaders), no name
// set twice across both maps (header names are case-insensitive, so
// `X-Key` and `x-key` would collide and one would win at random), literal
// values non-empty and free of control characters (CR/LF would split the
// header — Go refuses to send them, but only at request time), and
// headers_env naming well-formed env vars. Every problem is reported, in a
// stable order. Messages name headers, never values: a secret pasted into
// the wrong field must not land in a terminal or CI log.
func validateLLMHeaders(cfg *Config) error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(cfg.LLMs)) {
		c := cfg.LLMs[name]
		seen := make(map[string]bool, len(c.Headers)+len(c.HeadersEnv))
		for _, h := range slices.Sorted(maps.Keys(c.Headers)) {
			if err := checkHeaderName(name, "headers", h, seen); err != nil {
				errs = append(errs, err)
				continue
			}
			switch v := c.Headers[h]; {
			case strings.TrimSpace(v) == "":
				errs = append(errs, fmt.Errorf("llms.%s.headers: %q has an empty value", name, h))
			case !validHeaderValue(v):
				errs = append(errs, fmt.Errorf("llms.%s.headers: the value of %q contains a control character (CR, LF, NUL, ...)", name, h))
			}
		}
		for _, h := range slices.Sorted(maps.Keys(c.HeadersEnv)) {
			if err := checkHeaderName(name, "headers_env", h, seen); err != nil {
				errs = append(errs, err)
				continue
			}
			if !envVarNameRE.MatchString(c.HeadersEnv[h]) {
				errs = append(errs, fmt.Errorf("llms.%s.headers_env: %q must map to an environment variable NAME (letters, digits, _); put literal values under headers", name, h))
			}
		}
	}
	return errors.Join(errs...)
}

// checkHeaderName validates one custom header name and records it in seen,
// keyed by canonical form, to catch case-insensitive duplicates.
func checkHeaderName(llmName, field, h string, seen map[string]bool) error {
	if !validHeaderName(h) {
		return fmt.Errorf("llms.%s.%s: %q is not a valid HTTP header name", llmName, field, h)
	}
	canon := textproto.CanonicalMIMEHeaderKey(h)
	if reservedRequestHeaders[canon] {
		return fmt.Errorf("llms.%s.%s: %q is managed by local-review / the HTTP client and can't be set here", llmName, field, h)
	}
	if seen[canon] {
		return fmt.Errorf("llms.%s.%s: %q is set more than once across headers / headers_env (header names are case-insensitive)", llmName, field, h)
	}
	seen[canon] = true
	return nil
}

// validHeaderName reports whether s is an RFC 9110 token, the only legal
// form of a header field name.
func validHeaderName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// validHeaderValue reports whether s is free of control characters other
// than horizontal tab — the rule Go's transport enforces before sending.
func validHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < ' ' && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

// ResolveHeaders returns the entry's custom headers ready to send: the
// literal Headers plus each HeadersEnv header read from its env var.
// problems lists, sorted, every variable that is unset or empty or whose
// value has a control character (a CRLF-edited key file's trailing \r —
// Go would refuse to send it, and the provider would vanish as merely
// "unreachable") — env var and header names only, never values. Callers
// must not use headers when problems is non-empty. Returns nil headers
// when none are configured.
func (c LLMConfig) ResolveHeaders() (headers map[string]string, problems []string) {
	if len(c.Headers) == 0 && len(c.HeadersEnv) == 0 {
		return nil, nil
	}
	headers = make(map[string]string, len(c.Headers)+len(c.HeadersEnv))
	for name, value := range c.Headers {
		headers[name] = value
	}
	for name, envVar := range c.HeadersEnv {
		value := os.Getenv(envVar)
		switch {
		case strings.TrimSpace(value) == "":
			problems = append(problems, fmt.Sprintf("$%s (header %s) is unset or empty", envVar, name))
		case !validHeaderValue(value):
			problems = append(problems, fmt.Sprintf("$%s (header %s) contains a control character", envVar, name))
		default:
			headers[name] = value
		}
	}
	sort.Strings(problems)
	return headers, problems
}

// warnHeadersWithoutBaseURL flags custom headers on an entry with no
// base_url: only provider agents send them, so on a CLI agent they would
// be silently inert.
func warnHeadersWithoutBaseURL(cfg *Config) {
	for _, name := range slices.Sorted(maps.Keys(cfg.LLMs)) {
		c := cfg.LLMs[name]
		if strings.TrimSpace(c.BaseURL) == "" && (len(c.Headers) > 0 || len(c.HeadersEnv) > 0) {
			fmt.Fprintf(os.Stderr, "WARNING: llms.%s sets headers/headers_env but no base_url — custom headers are only sent by provider agents, so they are ignored here.\n", name)
		}
	}
}

// SanitizeBaseURLForDisplay strips potentially-sensitive parts of a
// configured base_url before echoing it back into any user-facing
// surface (`local-review config` dump, CI logs, terminal history).
// Basic-auth userinfo (`https://user:pass@host`) and the query /
// fragment (`?api_key=…`) get dropped; scheme + host + path survive
// because that's the part the user actually needs. A URL that fails
// to parse is replaced with a literal placeholder rather than
// leaked verbatim — fail-closed (CLAUDE.md rule 4) and beats
// printing garbage into a YAML stanza we're showing the user.
//
// Introduced in v0.14 for the (since-removed) deprecation warning;
// the `local-review config` printer still uses it for every
// `llms.<name>.base_url` value.
func SanitizeBaseURLForDisplay(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<your-provider-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// Validate checks the configuration for common errors.
// Returns an error if the config is invalid.
// Note: This should be called explicitly by commands that need validation (e.g., multi),
// not automatically in Load(), to avoid breaking v0-only users.
// ErrAllLLMsDisabled is returned by Validate when every configured LLM
// has an explicit `enabled: false`. The runner tolerates this
// specifically when `--only` is set: `--only` is an explicit allow-list
// that overrides config-level enable/disable for agent SELECTION, so an
// all-disabled config is fine in that case (the user opted into the
// named agents). Without the sentinel the runner couldn't tell this
// benign case apart from a genuinely misconfigured default run.
var ErrAllLLMsDisabled = errors.New("all LLMs are explicitly disabled; at least one must be enabled for multi-LLM mode")

func (c *Config) Validate() error {
	// Validate merge config FIRST. ErrAllLLMsDisabled (below) is the one
	// error the runner tolerates under --only, so it MUST be returned
	// only when nothing else is wrong — otherwise tolerating it would
	// mask an unrelated misconfig (e.g. a typo'd merge.preferred_llm).
	// Checking everything else before the all-disabled short-circuit
	// keeps the runner's "tolerate ErrAllLLMsDisabled" narrow and exact.
	if c.Merge.PreferredLLM != "" && c.Merge.PreferredLLM != "auto" {
		// Check that preferred LLM exists and is enabled
		llm, ok := c.LLMs[c.Merge.PreferredLLM]
		if !ok {
			return fmt.Errorf("merge.preferred_llm '%s' not found in llms configuration", c.Merge.PreferredLLM)
		}
		if llm.Enabled != nil && !*llm.Enabled {
			return fmt.Errorf("merge.preferred_llm '%s' is disabled (must be enabled to use for merging)", c.Merge.PreferredLLM)
		}
	}

	// v0.1: at least one LLM must be enabled. Treat nil as enabled
	// (default); only count explicit disables. This check is LAST so
	// the merge validation above is never short-circuited by it.
	hasEnabled := false
	hasExplicitlyDisabled := 0
	for _, llm := range c.LLMs {
		if llm.Enabled == nil || *llm.Enabled {
			hasEnabled = true
		} else {
			hasExplicitlyDisabled++
		}
	}
	// Only error if the user explicitly disabled all LLMs (not if the
	// LLMs map is empty).
	if len(c.LLMs) > 0 && !hasEnabled && hasExplicitlyDisabled == len(c.LLMs) {
		return ErrAllLLMsDisabled
	}

	return nil
}
