// Package llm is a minimal HTTP client for the OpenAI chat-completions
// API. We deliberately avoid pulling in any vendor SDK — every major
// provider (OpenAI, Anthropic via /v1/chat/completions, Together,
// Groq, OpenRouter, Ollama, vLLM) speaks this dialect.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// cgnatRange is RFC 6598 Shared Address Space (100.64.0.0/10), the
// carrier-grade-NAT block Tailscale draws tailnet IPs from. Parsed
// once at init; isLocalURL uses it to treat Ollama-over-Tailscale as
// local.
var cgnatRange = mustCIDR("100.64.0.0/10")

// mustCIDR parses a CIDR literal at init, panicking with a clear
// message if it's malformed. Fail-loud: the only caller passes a
// compile-time constant, so a panic here means a typo introduced
// during maintenance — far better caught at startup than as a nil
// *net.IPNet dereference deep inside isLocalURL on the first request.
func mustCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(fmt.Sprintf("llm: invalid CIDR literal %q: %v", s, err))
	}
	return n
}

// isLocalURL returns true when raw is a URL whose host points at the
// local machine OR a private LAN range. Used to skip the API-key
// requirement for Ollama / vLLM-style setups where the provider
// doesn't authenticate.
//
// Recognised host shapes:
//   - localhost / ::1 / 0.0.0.0
//   - loopback: 127.0.0.0/8
//   - IPv4 private RFC1918: 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16
//   - IPv4 RFC6598 CGNAT (Tailscale): 100.64.0.0/10
//   - IPv4 link-local APIPA: 169.254.0.0/16 (rare but legitimate)
//   - IPv6 unique-local: fc00::/7
//   - IPv6 link-local: fe80::/10
//
// Why RFC1918 was added (v0.10.4): users running Ollama on a LAN
// server and pointing local-review at it via `provider.base_url:
// http://192.168.1.50:11434/v1` hit a confusing "no API key" error,
// even though Ollama doesn't authenticate. The pre-v0.10.4 narrow
// scope (loopback only) was a deliberate choice — "corporate API
// gateway at 10.0.0.5 still authenticates and shouldn't bypass the
// check" — but in practice it shadowed the more common Ollama-on-
// LAN use case. The fix preserves the gateway-must-authenticate
// invariant: if the user has explicitly set `provider.api_key` or
// `provider.api_key_env`, the client uses it (the bypass only fires
// when api_key is unset). A corporate gateway operator who needs
// auth-enforcement on RFC1918 hosts therefore just sets api_key as
// they would have for any non-local URL.
//
// Any non-local URL (public IP, FQDN) still requires a key.
// IsLocalEndpoint reports whether this client's base_url points at a
// local / LAN / Tailscale host — the same classification isLocalURL
// uses for the api-key bypass. Callers use it to tailor diagnostics
// (a 20-minute run is expected of a local 7B model and alarming from
// a cloud endpoint).
func (c *Client) IsLocalEndpoint() bool { return isLocalURL(c.BaseURL) }

func isLocalURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	// Named-host fast path; also catches 0.0.0.0 (which parses as
	// IP below but is documented as a "local" placeholder).
	switch host {
	case "localhost", "0.0.0.0":
		return true
	}
	// Strip any IPv6 zone/interface suffix (RFC 6874) before
	// net.ParseIP, which doesn't accept the `%zone` form. Without
	// this strip, `[fe80::1%en0]` would fall through to "remote"
	// and incorrectly require an API key. (Copilot caught this on
	// PR #86.)
	if i := strings.Index(host, "%"); i > 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// Non-IP host (FQDN, mDNS .local, etc) that isn't "localhost":
		// treat as remote, require auth. Falls through.
		return false
	}
	// IPv4 loopback (127.0.0.0/8): includes 127.0.0.1 and any
	// 127.x.x.x alias for a local listener.
	if ip4 := ip.To4(); ip4 != nil && ip4[0] == 127 {
		return true
	}
	if ip.IsLoopback() { // catches ::1
		return true
	}
	if ip.IsPrivate() { // RFC1918 + RFC4193 unique-local
		return true
	}
	if ip.IsLinkLocalUnicast() { // 169.254/16 + fe80::/10
		return true
	}
	// RFC 6598 Shared Address Space (100.64.0.0/10) — the CGNAT range,
	// and notably what Tailscale assigns to tailnet nodes. Running
	// Ollama on another box reachable over Tailscale (a `100.x` IP) is
	// one of the most common remote-Ollama setups; Go's IsPrivate()
	// doesn't cover it, so without this an Ollama-over-Tailscale URL
	// was treated as remote and hard-errored "no API key". A tailnet
	// link is already encrypted + ACL'd, and the c.APIKey == "" guard
	// still lets a gateway operator force auth by setting a key.
	if cgnatRange.Contains(ip) {
		return true
	}
	// Belt-and-braces fallback for 127.* in case the upstream parse
	// changes shape: stays consistent with pre-v0.10.4 behaviour.
	return strings.HasPrefix(host, "127.")
}

// maxResponseBytes caps how much we'll read from a chat-completions
// response. A typical review response is well under 100 KB; 10 MB is
// generous headroom for an unusually verbose model and small enough
// to crash the CLI with a clear error rather than exhaust RAM if a
// provider streams unbounded data, hangs mid-transmission, or is
// spoofed by a man-in-the-middle on the configured base URL.
const maxResponseBytes = 10 * 1024 * 1024

// Client wraps a base URL + API key. Construct once, reuse.
type Client struct {
	BaseURL string
	APIKey  string
	// APIKeyEnv is the env var the key was sourced from; used in the empty-key error.
	APIKeyEnv string
	Model     string
	// Headers are the provider's custom HTTP headers (llms.<name>.headers
	// plus headers_env, already resolved to values), sent on every request
	// via SetRequestHeaders. Values may be credentials — never log them.
	Headers map[string]string
	// HTTP is built by New with CheckRedirect = c.checkRedirect. Keep that
	// hook if you replace the client: without it RedirectPolicy is gone
	// and Go's default would follow a redirect off the endpoint with the
	// custom headers (and re-send the diff on a 307/308).
	HTTP *http.Client
}

// New returns a Client with a sensible default timeout.
func New(baseURL, apiKey, apiKeyEnv, model string, timeoutSec int) *Client {
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	c := &Client{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		APIKey:    apiKey,
		APIKeyEnv: apiKeyEnv,
		Model:     model,
	}
	// A method value, not RedirectPolicy(c.Headers): Headers is assigned
	// after New (provider.New sets it), and the policy must see that map.
	c.HTTP = &http.Client{Timeout: time.Duration(timeoutSec) * time.Second, CheckRedirect: c.checkRedirect}
	return c
}

// checkRedirect applies RedirectPolicy to the headers this client sends.
func (c *Client) checkRedirect(req *http.Request, via []*http.Request) error {
	return RedirectPolicy(c.Headers)(req, via)
}

// maxRedirects is Go's default redirect cap, kept by RedirectPolicy.
const maxRedirects = 10

// RedirectPolicy is the CheckRedirect for provider requests (review calls
// and the readiness probe). Go's client drops only Authorization, cookies
// and proxy credentials when a redirect leaves the original host — it
// forwards every other header, and a 307/308 re-sends the body. So with
// custom headers configured (which may carry a credential, e.g.
// x-api-key), a redirect off the configured endpoint, or from https to
// http, is refused with an error instead of followed: neither the headers
// nor the diff reach a host the user didn't configure. Without custom
// headers this is Go's default policy, unchanged.
func RedirectPolicy(custom map[string]string) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("%w after %d redirects", ErrTooManyRedirects, maxRedirects)
		}
		if len(custom) == 0 || redirectStaysOnEndpoint(via[0].URL, req.URL) {
			return nil
		}
		return fmt.Errorf("%w to %q: custom headers are only sent to the configured endpoint (they may carry a credential) — point base_url at the final URL",
			ErrRedirectRefused, req.URL.Scheme+"://"+req.URL.Host)
	}
}

// ErrRedirectRefused marks a redirect RedirectPolicy refused.
var ErrRedirectRefused = errors.New("refusing redirect")

// ErrTooManyRedirects marks RedirectPolicy's hop cap (Go's default, 10).
// Only ever returned wrapped as "%w after %d redirects", so the message
// reads "stopped after 10 redirects", as Go's own does.
var ErrTooManyRedirects = errors.New("stopped")

// RedactRefusedRedirect trims the URL net/http attaches to a redirect
// RedirectPolicy stopped — refused off-endpoint, or past the hop cap. When
// CheckRedirect fails, Client.Do returns a *url.Error whose URL is the
// raw Location — path and query included, which can carry a presigned
// token or session id, and userinfo — and that error ends up in the
// terminal, CI logs and the readiness block. Cut it to scheme://host
// (//host for a protocol-relative Location; a placeholder if it doesn't
// parse); any other error is returned unchanged.
func RedactRefusedRedirect(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) || !(errors.Is(ue.Err, ErrRedirectRefused) || errors.Is(ue.Err, ErrTooManyRedirects)) {
		return err
	}
	redacted := *ue
	switch u, perr := url.Parse(ue.URL); {
	case perr != nil || u.Host == "":
		redacted.URL = "<redirect target>"
	case u.Scheme == "":
		redacted.URL = "//" + u.Host
	default:
		redacted.URL = u.Scheme + "://" + u.Host
	}
	return &redacted
}

// redirectStaysOnEndpoint reports whether dest is still the endpoint the
// user configured (orig): same hostname and port with the scheme
// unchanged, or the one safe change — an http→https upgrade between the
// default ports. Stricter than Go's own rule, which ignores ports and
// admits subdomains.
func redirectStaysOnEndpoint(orig, dest *url.URL) bool {
	if !asciiEqualFold(orig.Hostname(), dest.Hostname()) {
		return false
	}
	from, to := strings.ToLower(orig.Scheme), strings.ToLower(dest.Scheme)
	switch {
	case from == to:
		return effectivePort(orig) == effectivePort(dest)
	case from == "http" && to == "https":
		return effectivePort(orig) == "80" && effectivePort(dest) == "443"
	default:
		return false // https→http would send the headers unencrypted
	}
}

// asciiEqualFold compares hostnames case-insensitively for ASCII letters
// only; every other byte must match exactly. Not strings.EqualFold: its
// Unicode folding treats ß/ẞ and σ/ς as equal, but net/http dials the
// IDNA form, where they are different, separately registrable names — so
// a Unicode base_url could be redirected to another DNS name with the
// headers. Any non-ASCII spelling difference is refused instead (fail
// closed); hex digits in IPv6 literals still fold.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// effectivePort is u's port, or its scheme's default when none is given.
func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

// Message is one turn in the chat.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Request body for /v1/chat/completions.
type request struct {
	Model          string       `json:"model"`
	Messages       []Message    `json:"messages"`
	ResponseFormat *responseFmt `json:"response_format,omitempty"`
	Temperature    float32      `json:"temperature,omitempty"`
}

type responseFmt struct {
	Type string `json:"type"` // "json_object"
}

type response struct {
	Choices []struct {
		Message Message `json:"message"`
	} `json:"choices"`
	// Usage is the prompt/completion token count every OpenAI-compatible
	// provider populates on a successful response. Surfaced to callers
	// via Complete's return so internal/agents/provider.Invoker can map
	// it to agents.TokenUsage and per-call counts show up in the roster
	// line. Missing or zero on partial/older implementations; treat as
	// unknown (the provider invoker folds total_tokens-only responses
	// into InputTokens with TotalOnly=true so they're not lost).
	Usage Usage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// Complete sends a chat completion and returns the assistant's text
// plus token usage from the provider's `usage` object (zero values
// when the provider omitted it).
//
// jsonMode requests structured JSON output via response_format. Most
// providers respect this; for those that don't, the system prompt
// should still steer the model to JSON.
func (c *Client) Complete(ctx context.Context, msgs []Message, jsonMode bool) (string, Usage, error) {
	if err := validateCompleteRequest(c); err != nil {
		return "", Usage{}, err
	}

	req := request{
		Model:       c.Model,
		Messages:    msgs,
		Temperature: 0.2, // low temp for review consistency
	}
	if jsonMode {
		req.ResponseFormat = &responseFmt{Type: "json_object"}
	}

	body, err := json.Marshal(req)
	if err != nil {
		return "", Usage{}, fmt.Errorf("marshal: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", Usage{}, fmt.Errorf("new request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	SetRequestHeaders(httpReq.Header, c.APIKey, c.Headers)

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return "", Usage{}, fmt.Errorf("call %s: %w", c.BaseURL, RedactRefusedRedirect(err))
	}
	defer resp.Body.Close()

	// LimitReader at maxResponseBytes+1 so we can distinguish "exactly
	// at the cap" from "ran past the cap" — if we read >max bytes the
	// provider returned more than we'll trust.
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return "", Usage{}, fmt.Errorf("read response: %w", err)
	}
	if int64(len(respBody)) > maxResponseBytes {
		return "", Usage{}, fmt.Errorf("llm %s: response exceeded %d-byte cap (possible runaway provider or spoofed endpoint)", c.BaseURL, maxResponseBytes)
	}

	if resp.StatusCode >= 400 {
		err := completeErrorFromBody(resp.Status, respBody)
		if hint := missingKeyHint(c, resp.StatusCode); hint != "" {
			err = fmt.Errorf("%w (%s)", err, hint)
		}
		return "", Usage{}, err
	}
	return parseCompleteBody(respBody)
}

// missingKeyHint explains an auth rejection the custom-header bypass in
// validateCompleteRequest let through: the request went out with the
// configured headers but no bearer, because the configured api_key_env is
// empty. Naming that variable points at the likely fix instead of leaving
// only the endpoint's generic 401. The bypass itself has to stay: a
// provider under a CLI name (`llms.claude.base_url` aimed at a proxy that
// authenticates by header) inherits a default api_key_env that an empty
// YAML value can't clear, so refusing whenever that variable is empty
// would block a working configuration.
func missingKeyHint(c *Client, status int) string {
	if status != http.StatusUnauthorized && status != http.StatusForbidden {
		return ""
	}
	envName := strings.TrimSpace(c.APIKeyEnv)
	if c.APIKey != "" || envName == "" || len(c.Headers) == 0 {
		return ""
	}
	// A custom Authorization replaces the bearer anyway (SetRequestHeaders
	// applies custom headers last), so the empty variable isn't the cause:
	// don't send the user after it.
	for name := range c.Headers {
		if strings.EqualFold(name, "Authorization") {
			return ""
		}
	}
	// Hedged on purpose: a provider under a CLI name inherits a default
	// api_key_env even when it really authenticates with another custom
	// header (x-api-key, …), so the empty variable may not be the cause.
	return fmt.Sprintf("no bearer token was sent: $%s is unset or empty — if this endpoint authenticates with one of your custom headers instead, check that header's value", envName)
}

// SetRequestHeaders applies a provider request's auth and custom headers:
// the bearer token when apiKey is non-empty, then the configured custom
// headers. Custom headers go last so an explicit one wins — a custom
// Authorization replaces the bearer, which is how a gateway with a
// non-Bearer scheme is configured. Shared by Complete and the provider
// readiness probe so both requests carry the same headers: a header the
// probe omitted would get a gateway that requires it marked unreachable.
func SetRequestHeaders(h http.Header, apiKey string, custom map[string]string) {
	if apiKey != "" {
		// Only set Authorization when we actually have a key. Sending
		// `Authorization: Bearer ` with an empty token breaks some
		// local OpenAI-compatible servers (Ollama, vLLM) that expect
		// the header to be absent in unauthenticated mode. The empty-
		// key case is reachable via validateCompleteRequest's local-URL
		// and custom-header bypasses.
		h.Set("Authorization", "Bearer "+apiKey)
	}
	for name, value := range custom {
		h.Set(name, value)
	}
}

// validateCompleteRequest checks c is safe/ready to POST to: BaseURL must
// be an http(s) scheme (Complete POSTs the diff, or under audit the
// source, to BaseURL — the pre-flight probe checks this too, but
// --no-preflight skips the probe, so validate here as well), and an API
// key must be configured unless BaseURL is local-or-LAN (see isLocalURL —
// loopback + RFC1918 + CGNAT/Tailscale + IPv6 unique/link-local; Ollama
// and similar don't authenticate, so local-review init's "Ollama" preset
// writes no api_key_env line) or custom headers are configured. A gateway
// may authenticate with its own header (`api-key`, `x-api-key`, a custom
// Authorization scheme) that can't be recognised generically, so with
// headers set the endpoint's own 401 — surfaced verbatim by
// completeErrorFromBody, plus missingKeyHint naming an empty api_key_env
// — is the arbiter instead of this pre-check.
func validateCompleteRequest(c *Client) error {
	if u, err := url.Parse(c.BaseURL); err != nil || (strings.ToLower(u.Scheme) != "http" && strings.ToLower(u.Scheme) != "https") {
		return fmt.Errorf("invalid base_url %q: must be an http:// or https:// URL", c.BaseURL)
	}
	if c.APIKey != "" || isLocalURL(c.BaseURL) || len(c.Headers) > 0 {
		return nil
	}
	// Name the env var the user actually configured
	// (llms.<name>.api_key_env), threaded through from the provider
	// spec. When it's empty the key was never wired to a var name, so
	// point at the config field rather than the removed-in-v0.15
	// LOCAL_REVIEW_API_KEY default the old fallback named.
	if envName := strings.TrimSpace(c.APIKeyEnv); envName != "" {
		return fmt.Errorf("no API key: $%s is unset or empty\n         export %s=... (or run `local-review init`), or use an LLM CLI instead (see `local-review doctor`)", envName, envName)
	}
	return fmt.Errorf("no API key configured for this provider\n         set llms.<name>.api_key_env to an env var name and export the key, or run `local-review init`\n         (local/LAN endpoints need no key — see `local-review doctor`)")
}

// completeErrorFromBody builds the error for an HTTP >=400 response,
// preferring the provider's JSON error envelope message when present.
func completeErrorFromBody(status string, respBody []byte) error {
	var parsed response
	_ = json.Unmarshal(respBody, &parsed)
	if parsed.Error != nil {
		return fmt.Errorf("llm %s: %s", status, parsed.Error.Message)
	}
	return fmt.Errorf("llm %s: %s", status, string(respBody))
}

// parseCompleteBody parses a successful (< 400) response body into the
// assistant's text + usage.
func parseCompleteBody(respBody []byte) (string, Usage, error) {
	var out response
	if err := json.Unmarshal(respBody, &out); err != nil {
		return "", Usage{}, fmt.Errorf("parse response: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", Usage{}, fmt.Errorf("no choices returned")
	}
	return out.Choices[0].Message.Content, out.Usage, nil
}
