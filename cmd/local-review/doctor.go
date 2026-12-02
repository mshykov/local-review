package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mshykov/local-review/internal/agentselect"
	"github.com/mshykov/local-review/internal/cli"
	"github.com/mshykov/local-review/internal/config"
	"github.com/mshykov/local-review/internal/prompts"
)

// claudeSessionFreshness caps how stale a session file can be before
// we stop counting it as "logged in". Claude Code stores tokens in the
// OS keychain (not a file we can read), so we use session activity as
// a proxy. A 30-day window allows infrequent users while still
// reflecting an explicit logout that wipes recent activity.
const claudeSessionFreshness = 30 * 24 * time.Hour

// envVarSetSuffix is the doctor "authenticated" detail shown when an agent's
// API-key env var is present (e.g. "OPENAI_API_KEY env var set").
const envVarSetSuffix = " env var set"

func doctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check LLM CLI installations and authentication status",
		Long: `Doctor checks each LLM CLI's installation, version, and authentication state.

It detects:
  - Claude CLI (claude) — auth via 'claude login' or ANTHROPIC_API_KEY
  - Gemini CLI (gemini) — auth via GEMINI_API_KEY (preferred) or 'gemini /auth' (Google OAuth). SUNSET: stopped serving 2026-06-18; migrate to Antigravity.
  - OpenAI Codex CLI (codex) — auth via 'codex login' (ChatGPT Plus) or OPENAI_API_KEY
  - Antigravity CLI (agy) — Google's Gemini-CLI successor; auth via Google OAuth ('agy' to log in)

For each CLI, doctor prints one of:
  ✓ ready                — installed, version detected, authenticated
  ⊘ excluded             — authenticated, but past its manufacturer sunset, so
                           it sits out the fan-out (run it anyway with --only,
                           or llms.<name>.force_after_sunset: true)
  ◐ experimental         — detected but excluded from the review fan-out (e.g. agy)
  ⚠ install broken       — binary in PATH but version probe failed
  ⚠ not authenticated    — installed and working, but no credentials/key found
  ✗ not installed        — binary not in PATH

Exit code is always 0; this is a diagnostic command, not a gate.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDoctor(cmd.OutOrStdout())
		},
	}
}

// runDoctor prints a diagnostic table of each LLM CLI's state. Output
// is structured so a user reading it knows exactly what's needed for
// each CLI: install it, log in, set an env var, or nothing.
//
// All writes go through an errWriter so the first I/O error (broken
// pipe, disk full, etc.) is preserved and returned at the end —
// otherwise `local-review doctor > /dev/full` would silently exit 0.
func runDoctor(out io.Writer) error {
	w := &errWriter{w: out}

	fmt.Fprintln(w, "Checking LLM installations and authentication...")
	fmt.Fprintln(w)

	cfg, cfgErr := loadConfig()
	if cfgErr != nil {
		// Surface the failure inline. doctor's whole job is "tell me
		// what state the user's setup is in"; silently falling back to
		// defaults here would print cli_path / api_key_env diagnostics
		// based on built-ins exactly when the user is debugging why
		// their config isn't taking effect.
		fmt.Fprintf(w, "WARNING: failed to load config: %v\n", cfgErr)
		fmt.Fprintln(w, "         Falling back to compiled-in defaults; cli_path / api_key_env shown below may not reflect your config.")
		fmt.Fprintln(w)
	}
	overrides, customEnvVars, models := doctorLLMOverrides(cfg, cfgErr)
	llms := cli.DetectAllWithOverrides(overrides)
	llms = append(llms, cli.DetectProviders(context.Background(), doctorProviderSpecs(cfg, cfgErr))...)

	// Capture `now` once so every clock-driven decision in this
	// run (sunset gate on the numerator AND denominator, sunset
	// banner rendering) sees the same instant. Pre-fix doctor
	// called time.Now() three times across the loop and the
	// banner; near the cutoff boundary that could produce a row
	// that says "sunset" while the denominator still counted the
	// agent as available, or vice versa. (v0.15 pre-release QA
	// catch from codex.)
	now := time.Now().UTC()
	readyCount, reviewCapable := printLLMRows(w, llms, cfg, customEnvVars, models, now)

	fmt.Fprintln(w)
	// Denominator is the review-capable count, not len(llms): an
	// experimental CLI (e.g. antigravity) is detected but can't join
	// the fan-out, so counting it would make "3/4 ready" read like a
	// fixable gap when nothing is wrong.
	fmt.Fprintf(w, "%d/%d LLMs ready for multi-review.\n", readyCount, reviewCapable)

	// Issue #55: warn when prompts.pack_dir is configured but the
	// directory is missing/empty. A misconfigured override is silent
	// at runtime (the resolver falls through to embedded packs), so
	// without doctor surfacing it the user would only notice their
	// house rules aren't applying after running a review and seeing
	// the wrong tone.
	if cfgErr == nil {
		checkPromptOverride(w, cfg)
	}

	return w.err
}

// doctorLLMOverrides mirrors the runner: honor cfg.LLMs[*].CLIPath overrides
// so doctor and runtime see the same binaries (without this a user with a
// custom cli_path would see ✗ in doctor but a successful run, or vice
// versa), plus per-LLM APIKeyEnv and Model overrides. Returns empty maps
// when cfg failed to load (cfgErr != nil) — same as runDoctor's pre-
// extraction behaviour, which only populated these from a successfully
// loaded cfg.
func doctorLLMOverrides(cfg config.Config, cfgErr error) (overrides, customEnvVars, models map[string]string) {
	overrides = map[string]string{}
	customEnvVars = map[string]string{}
	models = map[string]string{}
	if cfgErr != nil {
		return overrides, customEnvVars, models
	}
	for name, c := range cfg.LLMs {
		if c.CLIPath != "" {
			overrides[name] = c.CLIPath
		}
		// Honor cfg.LLMs[*].APIKeyEnv so a user with a key under,
		// say, MY_GEMINI_KEY sees ✓ ready instead of "not authed".
		// Empty falls through to the canonical default per LLM.
		if c.APIKeyEnv != "" {
			customEnvVars[name] = c.APIKeyEnv
		}
		// Surface the configured model so doctor exposes "which
		// weights will run" — pre-fix the user only learned the
		// model name when `review` printed the roster, too late
		// to catch a misconfigured model before triggering an
		// expensive call.
		if c.Model != "" {
			models[name] = c.Model
		}
	}
	return overrides, customEnvVars, models
}

// doctorProviderSpecs builds the provider agents (entries with base_url in
// cfg.LLMs) for doctor's readiness summary. Nil when cfg failed to load.
// Delegates to agentselect.ProviderSpecsFromConfig — the SAME constructor
// the runner uses — so doctor and runtime cannot disagree about what
// counts as a provider. Doctor previously had its own hand-rolled copy,
// and it had already drifted (missing APIKeyEnv, no BaseURL TrimSpace):
// a whitespace-padded base_url showed a provider row in doctor that the
// runner skipped. Same duplicated-primitive defect class as the v0.17.1
// pathsafe incident — don't re-inline this.
func doctorProviderSpecs(cfg config.Config, cfgErr error) []cli.ProviderSpec {
	if cfgErr != nil {
		return nil
	}
	return agentselect.ProviderSpecsFromConfig(cfg)
}

// printLLMRows prints one row per detected LLM and returns the ready /
// review-capable counts runDoctor needs for the "N/M LLMs ready" summary.
func printLLMRows(w io.Writer, llms []cli.LLM, cfg config.Config, customEnvVars, models map[string]string, now time.Time) (readyCount, reviewCapable int) {
	for _, llm := range llms {
		var force bool
		if c, ok := cfg.LLMs[llm.Name]; ok && c.ForceAfterSunset != nil {
			force = *c.ForceAfterSunset
		}
		sunsetGated := cli.AgentExcludedBySunset(llm, force, now)

		if cli.IsReviewCapable(llm.Name) && !sunsetGated {
			reviewCapable++
		}
		status, auth := classify(llm, customEnvVars[llm.Name])
		// Mirror the runtime fan-out: a sunset CLI without
		// force_after_sunset is NOT going to participate, so it
		// must NOT count toward "N/M LLMs ready for multi-review".
		// Numerator and denominator both apply the same gate now.
		if status == statusReady && !sunsetGated {
			readyCount++
		}
		printLLMRow(w, llm, status, auth, models[llm.Name], force, now)
	}
	return readyCount, reviewCapable
}

// checkPromptOverride writes a warning line when cfg.Prompts.PackDir
// is set but doesn't resolve to a populated directory of <lang>.md
// override files. Silent fall-through is the documented Resolve
// behaviour, but at the doctor level we surface it explicitly so a
// typo'd path or an unmounted directory becomes visible.
func checkPromptOverride(w io.Writer, cfg config.Config) {
	dir := cfg.Prompts.PackDir
	if dir == "" {
		return
	}
	info, err := os.Stat(dir)
	if err != nil {
		fmt.Fprintf(w, "\n⚠ Prompt pack_dir %q does not exist or is unreadable (%v)\n", dir, err)
		fmt.Fprintln(w, "  Reviews will fall through to the embedded packs. Fix the path or remove `prompts.pack_dir` from your config.")
		return
	}
	if !info.IsDir() {
		fmt.Fprintf(w, "\n⚠ Prompt pack_dir %q is a file, not a directory.\n", dir)
		fmt.Fprintln(w, "  prompts.pack_dir must point at a directory of <language>.md override files (e.g. go.md, default.md).")
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		fmt.Fprintf(w, "\n⚠ Prompt pack_dir %q is unreadable: %v\n", dir, err)
		return
	}
	overrideCount, unreadable := scanPromptOverrides(dir, entries)
	if overrideCount == 0 {
		fmt.Fprintf(w, "\n⚠ Prompt pack_dir %q has no <language>.md files matching a shipped pack.\n", dir)
		fmt.Fprintln(w, "  Drop a file like `go.md` or `default.md` into the directory to override the embedded pack.")
		return
	}
	if len(unreadable) > 0 {
		fmt.Fprintf(w, "\n⚠ Prompt override file(s) in %q present but unreadable:\n", dir)
		for _, u := range unreadable {
			fmt.Fprintf(w, "    %s\n", u)
		}
		fmt.Fprintln(w, "  Reviews will silently fall through to embedded packs for those languages. Fix permissions or remove the file.")
	}
}

// scanPromptOverrides counts <language>.md files in dir matching a shipped
// pack and lists any that are unreadable or empty. Two things to check,
// both caught by self-review iterations:
//
//  1. Counting any *.md file silenced the diagnostic when the user dropped
//     a README.md into the prompts directory but no actual override files.
//     Fix: match against the known language-id set.
//
//  2. A known-language override file that EXISTS but isn't READABLE (perms
//     drift, broken symlink, NFS hiccup) would pass the count check but get
//     silently skipped at review time by the resolver's fall-through-on-
//     error contract. Fix: actively probe readability here, where surfacing
//     the problem doesn't disrupt a real review run. The resolver stays
//     resilient; doctor stays loud.
func scanPromptOverrides(dir string, entries []os.DirEntry) (overrideCount int, unreadable []string) {
	knownLangs := promptLanguageSet()
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		lang := strings.TrimSuffix(name, ".md")
		if _, ok := knownLangs[lang]; !ok {
			continue
		}
		overrideCount++
		path := filepath.Join(dir, name)
		// Use os.ReadFile (matching the resolver's Resolve path
		// in internal/prompts/prompts.go) so this probe agrees
		// with what review-time actually does. The pre-fix
		// `os.Open + Close` shape passed on edge cases the
		// resolver fails on — most notably a symlink whose
		// target is a directory, where Open(O_RDONLY) succeeds
		// but ReadFile errors out — letting doctor report ✓ on
		// an override the runtime would silently fall through.
		// Empty / whitespace-only files also fall through at
		// review time (resolver's TrimSpace check defends
		// against an accidentally-truncated pack neutering the
		// system prompt), so we mirror that here.
		b, err := os.ReadFile(path)
		if err != nil {
			unreadable = append(unreadable, fmt.Sprintf("%s (%v)", name, err))
			continue
		}
		if strings.TrimSpace(string(b)) == "" {
			unreadable = append(unreadable, fmt.Sprintf("%s (empty)", name))
		}
	}
	return overrideCount, unreadable
}

// promptLanguageSet returns the set of language ids that have a
// shipped pack, used to validate override filenames in pack_dir.
// Pulled from prompts.Available so adding a new language pack
// automatically extends the doctor check without a separate edit.
// Returns an empty set on error (the embedded FS would have to be
// broken; the resolver itself catches that case loudly).
func promptLanguageSet() map[string]struct{} {
	ids, err := prompts.Available()
	if err != nil {
		return map[string]struct{}{}
	}
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}

// errWriter is an io.Writer that captures the first error from the
// underlying writer and short-circuits subsequent writes. Lets the
// caller string together many fmt.Fprintln calls and then check one
// error at the end.
type errWriter struct {
	w   io.Writer
	err error
}

func (ew *errWriter) Write(p []byte) (int, error) {
	if ew.err != nil {
		return 0, ew.err
	}
	n, err := ew.w.Write(p)
	if err != nil {
		ew.err = err
	}
	return n, err
}

// llmStatus is the consolidated state of an LLM CLI as we want to
// surface it to the user. It collapses the install + version + auth
// signals into one of four buckets so the doctor output is unambiguous.
type llmStatus int

const (
	statusReady               llmStatus = iota // installed, version-detected, authenticated
	statusBrokenInstall                        // binary found, version probe failed
	statusNotAuthed                            // installed + version-detected, but no credentials
	statusNotInstalled                         // binary not in PATH
	statusExperimental                         // installed but excluded from the review fan-out (cli.IsReviewCapable == false)
	statusProviderUnreachable                  // provider entry (BaseURL set) but /v1/models probe failed
)

// classify returns both the bucket and the underlying authStatus so
// the caller can render either without re-running auth checks.
//
// customEnvVar — when non-empty — replaces the canonical env var name
// in the auth check (e.g., a config with `api_key_env: MY_GEMINI_KEY`
// makes us look at $MY_GEMINI_KEY instead of $GEMINI_API_KEY). Empty
// keeps the canonical default.
func classify(llm cli.LLM, customEnvVar string) (llmStatus, authStatus) {
	// Provider agents (HTTP /v1 endpoints) — discriminate by BaseURL.
	// Available here means "the /v1/models probe succeeded" (set by
	// cli.DetectProviders). No subprocess, no version, no env-var auth
	// check: if the endpoint accepted us, we're ready. If it didn't,
	// surface a provider-specific status so printLLMRow renders an
	// endpoint-shaped error row instead of "binary not in PATH."
	if llm.BaseURL != "" {
		if llm.Available {
			return statusReady, authStatus{detail: llm.BaseURL}
		}
		return statusProviderUnreachable, authStatus{}
	}
	if !llm.Available {
		if llm.Path != "" {
			return statusBrokenInstall, authStatus{}
		}
		return statusNotInstalled, authStatus{}
	}
	// Detected but review-incapable (e.g. antigravity): surface it as
	// experimental without running an auth check — it never joins the
	// fan-out, so its auth state is moot, and agy has no API-key env
	// var to probe anyway.
	if !cli.IsReviewCapable(llm.Name) {
		return statusExperimental, authStatus{}
	}
	auth := checkAuth(llm.Name, customEnvVar)
	if !auth.authenticated {
		return statusNotAuthed, auth
	}
	return statusReady, auth
}

// printLLMRow emits one CLI's full diagnostic block, dispatching to a
// per-status renderer. configuredModel is the cfg.LLMs[name].Model
// value (or empty); a ready row always prints a model line — the
// pinned value, or a "vendor's default" notice with a pin instruction
// — so users can tell "I didn't pin one" apart from "config didn't
// load" at a glance, AND know how to take control. A not-authed row
// elides it when nothing is pinned, since that row's primary signal is
// the auth fix. A sunset-excluded row elides it too: see printReadyRow.
func printLLMRow(out io.Writer, llm cli.LLM, status llmStatus, auth authStatus, configuredModel string, forceAfterSunset bool, now time.Time) {
	displayName := getDisplayName(llm.Name)

	// Provider agents render an HTTP-endpoint-shaped row (no Path,
	// no Version — those are CLI-specific). Branched here rather than
	// in the switch below to keep CLI cases untouched.
	if llm.BaseURL != "" {
		switch status {
		case statusReady:
			fmt.Fprintf(out, "✓ %-15s provider     ready\n", displayName)
			fmt.Fprintf(out, "    endpoint:      %s\n", llm.BaseURL)
			if llm.Model != "" {
				fmt.Fprintf(out, "    model:         %s\n", llm.Model)
			} else {
				fmt.Fprintf(out, "    model:         (none pinned — set `llms.%s.model:` to the model id loaded on the endpoint)\n", llm.Name)
			}
		case statusProviderUnreachable:
			if len(llm.HeaderProblems) > 0 {
				// Not probed at all (fail closed), so the generic "probe
				// failed" note would mislead; name the unresolved headers.
				fmt.Fprintf(out, "✗ %-15s provider     not ready\n", displayName)
				fmt.Fprintf(out, "    endpoint:  %s\n", llm.BaseURL)
				fmt.Fprintf(out, "    problem:   llms.%s.headers_env: %s\n", llm.Name, strings.Join(llm.HeaderProblems, "; "))
				fmt.Fprintf(out, "    fix:       export (or fix the value of) the variable(s), or remove the header from llms.%s.headers_env — not probed: a declared header is never sent without its value\n", llm.Name)
				break
			}
			fmt.Fprintf(out, "✗ %-15s provider     unreachable\n", displayName)
			fmt.Fprintf(out, "    endpoint:  %s\n", llm.BaseURL)
			fmt.Fprintln(out, "    note:      the /v1/models probe failed; check the endpoint is up, the host/port is reachable, and the api_key / custom headers (if any) are correct")
		}
		fmt.Fprintln(out)
		return
	}

	switch status {
	case statusReady:
		printReadyRow(out, llm, displayName, auth, configuredModel, forceAfterSunset, now)

	case statusNotAuthed:
		printNotAuthedRow(out, llm, displayName, auth, configuredModel, forceAfterSunset, now)

	case statusBrokenInstall:
		printBrokenInstallRow(out, llm, displayName, forceAfterSunset, now)

	case statusExperimental:
		// Detected and usable as an interactive agent, but excluded
		// from the review fan-out: agy's `--print` mode runs an
		// autonomous agent loop (explores the repo, rebuilds its own
		// diff, emits step-narration) rather than returning a clean
		// review, so wiring it into the parallel fan-out ships an
		// empty/garbled report. Surfaced so users know it's recognised
		// and why it isn't reviewing — not a misconfiguration to fix.
		fmt.Fprintf(out, "◐ %-15s v%-10s detected (review integration: experimental)\n", displayName, llm.Version)
		fmt.Fprintf(out, "    installed:     %s\n", llm.Path)
		fmt.Fprintln(out, "    note:          agy is an autonomous agent; its --print mode does not yet")
		fmt.Fprintln(out, "                   emit a clean review, so it is excluded from the review")
		fmt.Fprintln(out, "                   fan-out. Tracked for a future release.")

	case statusNotInstalled:
		printNotInstalledRow(out, llm, displayName, forceAfterSunset, now)
	}

	// Gemini sunset notice. Google's Gemini CLI stopped serving
	// Pro/Ultra/free-tier requests on 2026-06-18 (`cli.GeminiSunsetDate`);
	// Antigravity (`agy`) is the replacement.
	//
	// v0.15 upgraded the static banner to a clock-aware variant:
	//   pre-sunset             → countdown ("N days until sunset, ...")
	//   post-sunset, !force    → "sunset (auto-disabled; ...)"
	//   post-sunset, force     → "sunset (overridden — running anyway, ...)"
	// Surfaced on every gemini row regardless of detection state so
	// the user sees the migration path even when claude/codex are
	// the active fan-out. Remove this block once gemini support is
	// dropped entirely in a post-cutoff release.
	if llm.Name == "gemini" {
		geminiSunsetBanner(out, now, forceAfterSunset)
	}

	fmt.Fprintln(out)
}

// geminiSunsetBanner renders the appropriate sunset notice for the
// gemini doctor row. Pure function: no time.Now() side effect (caller
// passes `now`), no I/O beyond the writer. Three modes:
//
//   - Pre-sunset → countdown ("19 days until Gemini CLI sunset on
//     2026-06-18; Antigravity (agy) is the announced replacement").
//   - Post-sunset, force=false → "Gemini CLI sunset 2026-06-18:
//     auto-disabled in the review fan-out. Migrate to Antigravity
//     (agy). To run gemini anyway: --only gemini, or set
//     llms.gemini.force_after_sunset: true for every run". Both
//     overrides are named because --only really does run a sunset
//     agent on its own (agentselect.selectOnly), and this banner is
//     the only sunset line a ready row gets.
//   - Post-sunset, force=true → "Gemini CLI sunset 2026-06-18:
//     force_after_sunset is set — running anyway. Expect 401 / model-
//     unavailable failures if Google has removed your tier".
func geminiSunsetBanner(out io.Writer, now time.Time, force bool) {
	sunset := cli.AgentSunsetDate("gemini")
	dateStr := sunset.Format("2006-01-02")
	if !cli.IsAgentSunset("gemini", now) {
		days := cli.DaysUntilAgentSunset("gemini", now)
		fmt.Fprintf(out, "    ⚠ deprecated:  %d days until Gemini CLI sunset on %s. Migrate to Antigravity:\n", days, dateStr)
		fmt.Fprintln(out, "                   curl -fsSL https://antigravity.google/cli/install.sh | bash  (then `agy` to log in)")
		return
	}
	if force {
		fmt.Fprintf(out, "    ⚠ sunset:      Gemini CLI sunset %s — force_after_sunset is set, running anyway.\n", dateStr)
		fmt.Fprintln(out, "                   Expect 401 / model-unavailable failures if Google has removed your tier.")
		return
	}
	fmt.Fprintf(out, "    ✗ sunset:      Gemini CLI sunset %s — auto-disabled in the review fan-out.\n", dateStr)
	fmt.Fprintln(out, "                   Migrate to Antigravity (`agy`). To run gemini anyway: `--only gemini`,")
	fmt.Fprintln(out, "                   or set llms.gemini.force_after_sunset: true for every run.")
}

// printSunsetCaveat scopes whatever advice the row prints next, and
// reports whether it fired.
//
// Pre-fix, an expired Gemini printed "fix: export GEMINI_API_KEY=...
// (free at ...)" directly above "✗ sunset: ... auto-disabled in the
// review fan-out" — two contradictory instructions in a row, the first
// sending the user after a free key for a CLI the second declares dead.
//
// Deleting the advice is the wrong correction: it is still reachable.
// `--only gemini` treats its allow-list as an implicit force (see
// agentselect.selectOnly), so a user on that path really does need the
// credential and the install steps, and naming only force_after_sunset
// would hide a supported path. The advice stays — demoted behind a line
// that names both paths and says the advice applies only to them.
//
// Self-contained on purpose: the sunset banner below repeats the same
// two overrides in full, but that banner is gemini-specific, so a
// second sunset agent (AgentSunsetDate calls itself a one-line edit)
// would get this caveat with no banner under it.
func printSunsetCaveat(out io.Writer, llm cli.LLM, forceAfterSunset bool, now time.Time) bool {
	if !cli.AgentExcludedBySunset(llm, forceAfterSunset, now) {
		return false
	}
	fmt.Fprintln(out, "    excluded:  past its sunset — not in the default fan-out (see below). What")
	fmt.Fprintf(out, "               follows applies only under `--only %s` / force_after_sunset.\n", llm.Name)
	return true
}

// printReadyRow renders the "ready" row. A sunset agent stays out of
// the fan-out however well it is installed and authenticated, so it
// does not get the ✓ glyph: "✓ ready" sitting above "✗ sunset:
// auto-disabled" contradicted both the banner and the summary count,
// which already excludes it. The model-pin line goes too — pinning a
// model on an agent that will not run is advice with no payoff.
func printReadyRow(out io.Writer, llm cli.LLM, displayName string, auth authStatus, configuredModel string, forceAfterSunset bool, now time.Time) {
	if cli.AgentExcludedBySunset(llm, forceAfterSunset, now) {
		fmt.Fprintf(out, "⊘ %-15s v%-10s authenticated, but excluded (past sunset)\n", displayName, llm.Version)
		fmt.Fprintf(out, "    installed:     %s\n", llm.Path)
		fmt.Fprintf(out, "    authenticated: %s\n", auth.detail)
		return
	}
	fmt.Fprintf(out, "✓ %-15s v%-10s ready\n", displayName, llm.Version)
	fmt.Fprintf(out, "    installed:     %s\n", llm.Path)
	fmt.Fprintf(out, "    authenticated: %s\n", auth.detail)
	if configuredModel != "" {
		fmt.Fprintf(out, "    model:         %s\n", configuredModel)
		return
	}
	// No pinned model — the invoker doesn't pass --model and the vendor
	// CLI picks its own default. Surfaced with a pin-instruction so
	// users debugging "why did claude run model X" know how to take
	// control. Pre-fix said "(CLI default)", reported as a non-answer.
	fmt.Fprintf(out, "    model:         vendor's default — pin via `llms.%s.model:` to override\n", llm.Name)
}

// printNotAuthedRow renders the "not authenticated" row.
func printNotAuthedRow(out io.Writer, llm cli.LLM, displayName string, auth authStatus, configuredModel string, forceAfterSunset bool, now time.Time) {
	fmt.Fprintf(out, "⚠ %-15s v%-10s not authenticated\n", displayName, llm.Version)
	fmt.Fprintf(out, "    installed: %s\n", llm.Path)
	printSunsetCaveat(out, llm, forceAfterSunset, now)
	fmt.Fprintf(out, "    fix:       %s\n", auth.hint)
	if configuredModel != "" {
		fmt.Fprintf(out, "    model:     %s\n", configuredModel)
	}
}

// printBrokenInstallRow renders the "install broken" row.
func printBrokenInstallRow(out io.Writer, llm cli.LLM, displayName string, forceAfterSunset bool, now time.Time) {
	fmt.Fprintf(out, "⚠ %-15s install broken\n", displayName)
	fmt.Fprintf(out, "    found at:  %s\n", llm.Path)
	printSunsetCaveat(out, llm, forceAfterSunset, now)
	fmt.Fprintln(out, "    note:      version probe failed; reinstall the CLI")
	printInstallInstructions(out, llm.Name)
}

// printNotInstalledRow renders the "not installed" row.
func printNotInstalledRow(out io.Writer, llm cli.LLM, displayName string, forceAfterSunset bool, now time.Time) {
	fmt.Fprintf(out, "✗ %-15s not installed\n", displayName)
	printSunsetCaveat(out, llm, forceAfterSunset, now)
	printInstallInstructions(out, llm.Name)
}

func getDisplayName(name string) string {
	switch name {
	case "claude":
		return "Claude CLI"
	case "gemini":
		return "Gemini CLI"
	case "codex":
		return "Codex CLI"
	case "antigravity":
		return "Antigravity CLI"
	case "copilot":
		return "Copilot CLI"
	default:
		return name
	}
}

func printInstallInstructions(out io.Writer, name string) {
	switch name {
	case "claude":
		fmt.Fprintln(out, "    install:   npm install -g @anthropic-ai/claude-code")
		fmt.Fprintln(out, "    then:      claude login   (free tier — uses your claude.ai account)")
	case "gemini":
		fmt.Fprintln(out, "    install:   npm install -g @google/gemini-cli  (requires Node.js 20+)")
		fmt.Fprintln(out, "    then:      export GEMINI_API_KEY=...   (free at https://aistudio.google.com/apikey)")
		fmt.Fprintln(out, "    or:        gemini /auth   (Google OAuth, free tier)")
	case "codex":
		fmt.Fprintln(out, "    install:   npm install -g @openai/codex")
		fmt.Fprintln(out, "    then:      codex login   (ChatGPT Plus subscription, $20/mo)")
		fmt.Fprintln(out, "    or:        export OPENAI_API_KEY=...   (pay-per-token; usually cheaper for occasional use)")
	case "antigravity":
		fmt.Fprintln(out, "    install:   curl -fsSL https://antigravity.google/cli/install.sh | bash")
		fmt.Fprintln(out, "    then:      agy   (Google OAuth login — successor to the Gemini CLI, which stopped serving 2026-06-18)")
	case "copilot":
		fmt.Fprintln(out, "    install:   npm install -g @github/copilot")
		fmt.Fprintln(out, "    then:      copilot login   (requires a GitHub Copilot subscription)")
		fmt.Fprintln(out, "    or:        export COPILOT_GITHUB_TOKEN=...   (headless / CI — a bare GH_TOKEN won't auto-enable this paid reviewer)")
	}
}

// authStatus describes how an LLM CLI is authenticated, or what the
// user needs to do if it isn't.
type authStatus struct {
	authenticated bool
	detail        string // user-facing description, e.g. "logged in (claude login)"
	hint          string // shown when not authenticated, e.g. "run: claude login"
}

// checkAuth returns the authentication state for a given LLM.
//
// Uniform precedence rule across all three providers: **env-var auth
// is checked first**, then file-based auth. The reasoning:
//   - An exported env var represents the user's *current shell intent*
//     ("use this key right now"), which should win over a persisted
//     OAuth login they may have forgotten about.
//   - Most CLIs themselves apply the same rule when picking credentials.
//   - Without this, doctor would lie when a user with a stale OAuth
//     login exports a fresh API key for testing.
func checkAuth(name, customEnvVar string) authStatus {
	switch name {
	case "claude":
		return checkClaudeAuth(customEnvVar)
	case "gemini":
		return checkGeminiAuth(customEnvVar)
	case "codex":
		return checkCodexAuth(customEnvVar)
	case "copilot":
		return checkCopilotAuth(customEnvVar)
	default:
		// antigravity has no auth case: classify() short-circuits it to
		// statusExperimental before reaching checkAuth (it never joins
		// the fan-out, and agy authenticates via Google OAuth with no
		// API-key env var to probe).
		return authStatus{}
	}
}

// resolveEnvVar returns customEnvVar when non-empty, otherwise the
// canonical default for the named LLM. Centralised so the three
// per-LLM check functions don't each repeat the fallback logic.
func resolveEnvVar(name, customEnvVar string) string {
	if customEnvVar != "" {
		return customEnvVar
	}
	return cli.CanonicalAPIKeyEnv[name]
}

// authHomeDir returns the directory where each CLI stores its auth.
// Production: $HOME. Tests: set LOCAL_REVIEW_AUTH_HOME to a t.TempDir()
// so the auth checks read fixture files instead of the developer's
// real auth state.
func authHomeDir() string {
	if h := os.Getenv("LOCAL_REVIEW_AUTH_HOME"); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}

func checkClaudeAuth(customEnvVar string) authStatus {
	envVar := resolveEnvVar("claude", customEnvVar)
	if os.Getenv(envVar) != "" {
		return authStatus{
			authenticated: true,
			detail:        envVar + envVarSetSuffix,
		}
	}
	// Claude Code stores tokens in macOS Keychain (or equivalent on
	// other OSes), so there's no credentials file we can read directly.
	// Heuristic: any file under ~/.claude/sessions/ modified within
	// claudeSessionFreshness implies a recent successful authentication.
	// Old-only files (after explicit logout, after a token rotation,
	// etc.) don't count.
	if home := authHomeDir(); home != "" {
		if hasRecentClaudeSession(filepath.Join(home, ".claude", "sessions")) {
			return authStatus{
				authenticated: true,
				detail:        "logged in via 'claude login'",
			}
		}
	}
	return authStatus{
		authenticated: false,
		hint:          fmt.Sprintf("run 'claude login' (free, uses your claude.ai account) — or export %s=...", envVar),
	}
}

// hasRecentClaudeSession returns true when sessionsDir contains any
// regular file modified within claudeSessionFreshness. Used as a proxy
// for "the user has a working Claude login," since the actual token is
// stored in the OS keychain and isn't readable from a file.
func hasRecentClaudeSession(sessionsDir string) bool {
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return false
	}
	cutoff := time.Now().Add(-claudeSessionFreshness)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.Mode().IsRegular() && info.ModTime().After(cutoff) {
			return true
		}
	}
	return false
}

func checkGeminiAuth(customEnvVar string) authStatus {
	envVar := resolveEnvVar("gemini", customEnvVar)
	if os.Getenv(envVar) != "" {
		return authStatus{
			authenticated: true,
			detail:        envVar + envVarSetSuffix,
		}
	}
	// Gemini CLI stores OAuth state in ~/.gemini/google_accounts.json
	// with an "active" field that's null until the user logs in.
	if home := authHomeDir(); home != "" {
		b, err := os.ReadFile(filepath.Join(home, ".gemini", "google_accounts.json"))
		if err == nil {
			var ga struct {
				Active any `json:"active"`
			}
			if err := json.Unmarshal(b, &ga); err == nil && ga.Active != nil {
				return authStatus{
					authenticated: true,
					detail:        "logged in via Google OAuth",
				}
			}
		}
	}
	return authStatus{
		authenticated: false,
		hint:          fmt.Sprintf("export %s=... (free at https://aistudio.google.com/apikey) — or run 'gemini /auth' for Google OAuth", envVar),
	}
}

func checkCodexAuth(customEnvVar string) authStatus {
	envVar := resolveEnvVar("codex", customEnvVar)
	if os.Getenv(envVar) != "" {
		return authStatus{
			authenticated: true,
			detail:        envVar + envVarSetSuffix,
		}
	}
	if home := authHomeDir(); home != "" {
		if status, ok := codexAuthFromFile(home); ok {
			return status
		}
	}
	return authStatus{
		authenticated: false,
		hint:          fmt.Sprintf("run 'codex login' (ChatGPT Plus, $20/mo) — or export %s=... (pay-per-token, usually cheaper)", envVar),
	}
}

// codexAuthFromFile reads ~/.codex/auth.json, which stores an explicit
// auth_mode field. Newer versions write "chatgpt" or "api_key"; older
// versions or hand-edited files may have an empty auth_mode but a non-null
// OPENAI_API_KEY field — also treated as authenticated. Returns ok=false
// when the file is missing/unreadable/unparseable or doesn't establish
// authentication.
func codexAuthFromFile(home string) (authStatus, bool) {
	b, err := os.ReadFile(filepath.Join(home, ".codex", "auth.json"))
	if err != nil {
		return authStatus{}, false
	}
	var a struct {
		AuthMode     string  `json:"auth_mode"`
		OpenAIAPIKey *string `json:"OPENAI_API_KEY"`
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return authStatus{}, false
	}
	switch a.AuthMode {
	case "chatgpt":
		return authStatus{
			authenticated: true,
			detail:        "logged in via 'codex login' (ChatGPT subscription)",
		}, true
	case "api_key":
		// auth_mode: "api_key" only counts when the stored key is
		// actually non-empty. A partial / corrupted auth.json with
		// the mode set but the key cleared must not produce a false
		// "authenticated" result.
		if a.OpenAIAPIKey != nil && *a.OpenAIAPIKey != "" {
			return authStatus{
				authenticated: true,
				detail:        "API key configured via 'codex login --api-key'",
			}, true
		}
	default:
		// Older / hand-edited auth.json files may lack auth_mode but
		// have a stored key. Honor that.
		if a.OpenAIAPIKey != nil && *a.OpenAIAPIKey != "" {
			return authStatus{
				authenticated: true,
				detail:        "API key stored in ~/.codex/auth.json",
			}, true
		}
	}
	return authStatus{}, false
}

// copilotConfigDir returns Copilot CLI's config/login home — $COPILOT_HOME
// when set, else ~/.copilot (honoring LOCAL_REVIEW_AUTH_HOME in tests via
// authHomeDir). Empty when no home can be resolved.
func copilotConfigDir() string {
	if d := strings.TrimSpace(os.Getenv("COPILOT_HOME")); d != "" {
		return d
	}
	home := authHomeDir()
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".copilot")
}

// checkCopilotAuth reports the Copilot CLI's auth state. Copilot has no
// readable token file we can validate directly (login credentials live
// in its own store), so — like the Claude keychain case — doctor uses a
// proxy and the pre-flight probe is the real gate at review time.
//
// Precedence:
//  1. The Copilot-specific token env var — COPILOT_GITHUB_TOKEN by
//     default, or a user-configured api_key_env. Generic GH_TOKEN /
//     GITHUB_TOKEN are deliberately NOT honored (see below).
//  2. A populated `copilot login` session under ~/.copilot ($COPILOT_HOME):
//     reported authenticated, with the detail noting probe-time verification.
//  3. Otherwise not authenticated, with a login/token hint that names
//     the resolved env var.
func checkCopilotAuth(customEnvVar string) authStatus {
	// ONLY the Copilot-specific token (COPILOT_GITHUB_TOKEN by default,
	// or a user-configured api_key_env) auto-enables Copilot. We
	// deliberately do NOT honor the generic GH_TOKEN / GITHUB_TOKEN
	// here: those are routinely set for `gh` and CI for unrelated
	// reasons, and treating them as Copilot auth would silently pull a
	// PAID reviewer (one Premium request per run) into the fan-out —
	// a surprise-cost footgun flagged by the multi-LLM self-review.
	// The copilot CLI itself still reads GH_TOKEN/GITHUB_TOKEN at run
	// time; we just won't auto-activate on them. To opt in, set
	// COPILOT_GITHUB_TOKEN or run `copilot login`.
	envVar := resolveEnvVar("copilot", customEnvVar)
	if envVar == "" {
		envVar = "COPILOT_GITHUB_TOKEN" // defensive: resolveEnvVar always returns this for copilot
	}
	if strings.TrimSpace(os.Getenv(envVar)) != "" {
		return authStatus{
			authenticated: true,
			detail:        envVar + envVarSetSuffix,
		}
	}
	// Stored `copilot login` session. A NON-EMPTY config dir is the
	// proxy (we don't read the credentials themselves); the pre-flight
	// probe confirms it's actually live. We require non-empty rather
	// than mere existence so a bare/stale `~/.copilot` (created but
	// never logged in) doesn't read as a false "authenticated."
	if dir := copilotConfigDir(); dir != "" {
		if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
			return authStatus{
				authenticated: true,
				detail:        "login detected in " + dir + " (verified at review time by the pre-flight probe)",
			}
		}
	}
	return authStatus{
		authenticated: false,
		hint:          fmt.Sprintf("run 'copilot login' (GitHub Copilot subscription) — or export %s=... (a bare GH_TOKEN won't auto-enable a paid reviewer)", envVar),
	}
}
