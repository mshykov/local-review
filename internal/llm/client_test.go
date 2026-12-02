package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNew_DefaultTimeout(t *testing.T) {
	c := New("https://api.example.com", "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", 0)
	if c.HTTP.Timeout != 60*time.Second {
		t.Errorf("default timeout: want 60s, got %v", c.HTTP.Timeout)
	}

	c = New("https://api.example.com", "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", -5)
	if c.HTTP.Timeout != 60*time.Second {
		t.Errorf("negative timeout should fall back to 60s, got %v", c.HTTP.Timeout)
	}
}

func TestNew_CustomTimeout(t *testing.T) {
	c := New("https://api.example.com", "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", 30)
	if c.HTTP.Timeout != 30*time.Second {
		t.Errorf("custom timeout: want 30s, got %v", c.HTTP.Timeout)
	}
}

func TestNew_StripsTrailingSlashFromBaseURL(t *testing.T) {
	c := New("https://api.example.com/v1/", "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", 0)
	if c.BaseURL != "https://api.example.com/v1" {
		t.Errorf("trailing slash not stripped: got %q", c.BaseURL)
	}
	c = New("https://api.example.com/v1", "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", 0)
	if c.BaseURL != "https://api.example.com/v1" {
		t.Errorf("clean URL altered: got %q", c.BaseURL)
	}
}

func TestComplete_NoAPIKeyReturnsError(t *testing.T) {
	// The error must (a) name the configured env var so users see the
	// right knob to set, and (b) point at `multi` mode as an alternative
	// for users who only have CLI auth.
	c := New("https://api.example.com", "", "OPENAI_API_KEY", "gpt-4", 0)
	_, _, err := c.Complete(context.Background(), nil, false)
	if err == nil {
		t.Fatal("expected error for missing API key, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "no API key") {
		t.Errorf("missing 'no API key' phrase: %v", err)
	}
	if !strings.Contains(msg, "OPENAI_API_KEY") {
		t.Errorf("error should name the configured env var, got: %v", err)
	}
	if !strings.Contains(msg, "local-review init") {
		t.Errorf("error should suggest `local-review init`, got: %v", err)
	}
	if !strings.Contains(msg, "local-review doctor") {
		t.Errorf("error should point CLI-auth users at `local-review doctor` as alternative, got: %v", err)
	}
}

func TestComplete_NoAPIKeyEnv_PointsAtConfigFieldNotRemovedVar(t *testing.T) {
	// When APIKeyEnv is empty (no api_key_env wired for the provider),
	// the error must point at the live config knob (llms.<name>.api_key_env)
	// and must NOT name the LOCAL_REVIEW_API_KEY variable, which was
	// removed in v0.15 — the old fallback sent users to set a var the tool
	// no longer reads.
	c := New("https://api.example.com", "", "", "gpt-4", 0)
	_, _, err := c.Complete(context.Background(), nil, false)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	msg := err.Error()
	if strings.Contains(msg, "LOCAL_REVIEW_API_KEY") {
		t.Errorf("error must not name the removed LOCAL_REVIEW_API_KEY var, got: %v", err)
	}
	if !strings.Contains(msg, "api_key_env") {
		t.Errorf("error should point at the llms.<name>.api_key_env config field, got: %v", err)
	}
}

// mockServer captures the last request received by the test server so
// tests can inspect headers/body. Single-request use only — the
// last* fields aren't synchronized for concurrent reads.
type mockServer struct {
	server      *httptest.Server
	lastRequest *http.Request
	lastBody    []byte
}

func newMockServer(t *testing.T, handler http.HandlerFunc) *mockServer {
	t.Helper()
	m := &mockServer{}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			t.Errorf("failed to read request body: %v", err)
		}
		m.lastBody = body
		m.lastRequest = r
		handler(w, r)
	}))
	t.Cleanup(m.server.Close)
	return m
}

// Standard happy-path response handler. Encodes content via %q so
// callers can pass arbitrary strings (quotes, backslashes, newlines).
func okResponse(content string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, content)
	}
}

// Complete now returns the provider's `usage` object alongside the
// text — pin that contract directly at the HTTP-client layer so a
// regression in the response struct's `json:"usage"` mapping (or in
// surfacing it through Complete's return) fails this test, not a
// downstream provider-invoker test where the cause is one step
// removed. Self-review (3-LLM consensus) on PR 1 of the agents
// series flagged the gap.
func TestComplete_ReturnsUsageFromResponse(t *testing.T) {
	m := newMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"choices":[{"message":{"role":"assistant","content":"hi"}}],
			"usage":{"prompt_tokens":1234,"completion_tokens":56,"total_tokens":1290}
		}`))
	})
	c := New(m.server.URL, "sk-test", "LOCAL_REVIEW_API_KEY", "gpt-4o-mini", 5)
	text, u, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, false)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if text != "hi" {
		t.Errorf("text: want hi, got %q", text)
	}
	if u.PromptTokens != 1234 || u.CompletionTokens != 56 || u.TotalTokens != 1290 {
		t.Errorf("usage mismatch: got %+v, want {Prompt:1234, Completion:56, Total:1290}", u)
	}
}

// A response that omits `usage` (older / partial OpenAI-compat
// providers) must yield a zero Usage, NOT an error — the rest of the
// stack treats zero as "unknown."
func TestComplete_MissingUsageYieldsZero(t *testing.T) {
	m := newMockServer(t, okResponse("hello"))
	c := New(m.server.URL, "sk-test", "LOCAL_REVIEW_API_KEY", "gpt-4o-mini", 5)
	_, u, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, false)
	if err != nil {
		t.Fatalf("missing usage should not error: %v", err)
	}
	if u != (Usage{}) {
		t.Errorf("missing usage should map to zero Usage, got %+v", u)
	}
}

func TestComplete_SendsExpectedRequestShape(t *testing.T) {
	m := newMockServer(t, okResponse("hello"))
	c := New(m.server.URL, "sk-test", "LOCAL_REVIEW_API_KEY", "gpt-4o-mini", 5)

	got, _, err := c.Complete(context.Background(), []Message{
		{Role: "system", Content: "you are a reviewer"},
		{Role: "user", Content: "review this"},
	}, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "hello" {
		t.Errorf("content: want %q, got %q", "hello", got)
	}

	// URL: should append /chat/completions
	if !strings.HasSuffix(m.lastRequest.URL.Path, "/chat/completions") {
		t.Errorf("path: want suffix /chat/completions, got %q", m.lastRequest.URL.Path)
	}

	// Headers
	if m.lastRequest.Header.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type: %q", m.lastRequest.Header.Get("Content-Type"))
	}
	if got, want := m.lastRequest.Header.Get("Authorization"), "Bearer sk-test"; got != want {
		t.Errorf("Authorization: want %q, got %q", want, got)
	}

	// Body shape
	var body map[string]any
	if err := json.Unmarshal(m.lastBody, &body); err != nil {
		t.Fatalf("body not valid JSON: %v", err)
	}
	if body["model"] != "gpt-4o-mini" {
		t.Errorf("model: %v", body["model"])
	}
	// float32 → JSON → float64 round-trip can drift in low bits; compare
	// with tolerance instead of exact equality.
	if temp, ok := body["temperature"].(float64); !ok || math.Abs(temp-0.2) > 1e-6 {
		t.Errorf("temperature: want ~0.2 for review consistency, got %v", body["temperature"])
	}
	if _, present := body["response_format"]; present {
		t.Error("response_format should be omitted when jsonMode=false")
	}
	msgs, ok := body["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("messages: want 2, got %v", body["messages"])
	}
}

func TestComplete_JSONModeIncludesResponseFormat(t *testing.T) {
	m := newMockServer(t, okResponse("{}"))
	c := New(m.server.URL, "sk-test", "LOCAL_REVIEW_API_KEY", "gpt-4o-mini", 5)

	_, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var body map[string]any
	if err := json.Unmarshal(m.lastBody, &body); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	rf, ok := body["response_format"].(map[string]any)
	if !ok {
		t.Fatalf("response_format missing/wrong type: %v", body["response_format"])
	}
	if rf["type"] != "json_object" {
		t.Errorf("response_format.type: want json_object, got %v", rf["type"])
	}
}

func TestComplete_4xxWithJSONErrorEnvelope(t *testing.T) {
	m := newMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"auth_error"}}`))
	})
	c := New(m.server.URL, "sk-bad", "LOCAL_REVIEW_API_KEY", "gpt-4", 5)

	_, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, false)
	if err == nil {
		t.Fatal("expected error for 401, got nil")
	}
	if !strings.Contains(err.Error(), "invalid api key") {
		t.Errorf("error should surface server message, got: %v", err)
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("error should include status, got: %v", err)
	}
}

func TestComplete_4xxWithNonJSONBody(t *testing.T) {
	m := newMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("upstream timeout"))
	})
	c := New(m.server.URL, "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", 5)

	_, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, false)
	if err == nil {
		t.Fatal("expected error for 502, got nil")
	}
	// Should fall back to raw body when no JSON envelope
	if !strings.Contains(err.Error(), "upstream timeout") {
		t.Errorf("error should include raw body, got: %v", err)
	}
}

func TestComplete_EmptyChoicesReturnsError(t *testing.T) {
	m := newMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[]}`))
	})
	c := New(m.server.URL, "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", 5)

	_, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, false)
	if err == nil {
		t.Fatal("expected error for empty choices, got nil")
	}
	if !strings.Contains(err.Error(), "no choices") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestComplete_LocalURLOmitsAuthorizationHeaderOnEmptyKey(t *testing.T) {
	// Pre-fix: even with an empty key (the local-URL bypass), we
	// still set `Authorization: Bearer ` on the outgoing request.
	// Some local OpenAI-compat servers (Ollama, vLLM) reject or
	// log-spam on an empty bearer token; the absent-header form is
	// what they expect for unauthenticated mode.
	m := newMockServer(t, okResponse("ok"))
	c := New(m.server.URL, "", "LOCAL_REVIEW_API_KEY", "ollama-model", 5)
	if _, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := m.lastRequest.Header.Get("Authorization"); got != "" {
		t.Errorf("Authorization header should be absent on empty key, got %q", got)
	}
}

func TestComplete_NonEmptyKeyStillSetsAuthorizationHeader(t *testing.T) {
	// Sanity: the header conditional must not regress the normal path.
	m := newMockServer(t, okResponse("ok"))
	c := New(m.server.URL, "sk-real", "LOCAL_REVIEW_API_KEY", "gpt-4", 5)
	if _, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := m.lastRequest.Header.Get("Authorization"), "Bearer sk-real"; got != want {
		t.Errorf("Authorization: want %q, got %q", want, got)
	}
}

func TestComplete_LocalURLSkipsKeyRequirement(t *testing.T) {
	// Ollama / vLLM at localhost don't authenticate; the init wizard's
	// Ollama preset deliberately omits api_key_env. Pre-fix we still
	// rejected with "no API key" for those URLs. Now: localhost-shaped
	// base_url + empty key proceeds to the actual call (which the test
	// mock satisfies).
	m := newMockServer(t, okResponse("ok-local"))
	// Replace the mock URL's host with 127.0.0.1 explicitly to exercise
	// the local-host detector. httptest already binds there.
	c := New(m.server.URL, "", "LOCAL_REVIEW_API_KEY", "ollama-model", 5)
	got, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, false)
	if err != nil {
		t.Fatalf("local URL with empty key should succeed, got %v", err)
	}
	if got != "ok-local" {
		t.Errorf("response: got %q, want ok-local", got)
	}
}

func TestIsLocalURL(t *testing.T) {
	// v0.10.4 widened the bypass to RFC1918 LAN ranges so users
	// running Ollama on a LAN server (e.g. `provider.base_url:
	// http://192.168.1.50:11434/v1`) don't have to set a dummy
	// api_key. The auth bypass itself is controlled by Complete's
	// `if c.APIKey == "" && !isLocalURL(c.BaseURL)` check — when
	// the user HAS configured an api_key explicitly, it's sent as
	// the Authorization header regardless of locality. This helper
	// only gates the "no key set + non-local URL → error" path
	// for the OPENAI_API_KEY-less Ollama case. (Copilot clarified
	// this comment on PR #86 — the prior wording cited
	// `c.APIKey != ""` which controls the header-set step, not
	// the bypass; corrected.)
	cases := []struct {
		in   string
		want bool
		why  string
	}{
		// Loopback + named-local — pre-v0.10.4 baseline.
		{"http://localhost:11434/v1", true, "named-localhost"},
		{"http://127.0.0.1:8080/v1", true, "ipv4-loopback"},
		{"http://127.99.0.1/v1", true, "ipv4-loopback-alias-127.0.0.0_8"},
		{"http://[::1]:8000/v1", true, "ipv6-loopback"},
		{"http://0.0.0.0:11434/v1", true, "ipv4-wildcard-documented-local"},

		// Private LAN — RFC1918, the v0.10.4 widening.
		{"http://10.0.0.5:8080/v1", true, "rfc1918-10_8"},
		{"http://10.255.255.254/v1", true, "rfc1918-10_8-upper-edge"},
		{"http://172.16.0.1/v1", true, "rfc1918-172.16_12-lower-edge"},
		{"http://172.31.255.254/v1", true, "rfc1918-172.16_12-upper-edge"},
		{"http://192.168.1.10/v1", true, "rfc1918-192.168_16"},
		{"http://192.168.1.50:11434/v1", true, "ollama-on-lan-canonical"},

		// Edges of 172.16/12 — must NOT match outside the /12 window.
		{"http://172.15.255.254/v1", false, "172.15-outside-12"},
		{"http://172.32.0.1/v1", false, "172.32-outside-12"},

		// CGNAT / Tailscale — RFC 6598 (100.64.0.0/10), the v0.12.1
		// widening. Tailscale tailnet IPs live here; Ollama-over-
		// Tailscale is a common remote-Ollama setup.
		{"http://100.64.0.1:11434/v1", true, "cgnat-lower-edge"},
		{"http://100.96.0.1:11434/v1", true, "cgnat-tailscale-ollama"},
		{"http://100.127.255.254/v1", true, "cgnat-upper-edge-100.127"},
		// Edges of 100.64/10 — must NOT match outside the /10 window.
		{"http://100.63.255.254/v1", false, "100.63-just-below-cgnat"},
		{"http://100.128.0.1/v1", false, "100.128-just-above-cgnat"},

		// Link-local APIPA + IPv6 unique-local + link-local.
		{"http://169.254.1.1/v1", true, "ipv4-link-local-169.254_16"},
		{"http://[fd00::1]:11434/v1", true, "ipv6-unique-local-fc00_7"},
		{"http://[fe80::1]:11434/v1", true, "ipv6-link-local-fe80_10"},
		{"http://[fe80::1%25en0]:11434/v1", true, "ipv6-link-local-with-zone-rfc6874"},
		{"http://[fe80::abcd%25eth0]/v1", true, "ipv6-link-local-with-zone-no-port"},

		// Public — must require auth.
		{"https://api.openai.com/v1", false, "public-fqdn-openai"},
		{"https://api.anthropic.com/v1", false, "public-fqdn-anthropic"},
		{"http://8.8.8.8/v1", false, "public-ipv4"},
		{"http://[2001:db8::1]/v1", false, "ipv6-documentation-block-treated-remote"},

		// Empty / malformed / mDNS — fail closed (require auth).
		{"", false, "empty"},
		{"::not a url::", false, "garbage"},
		{"http://corp.local/v1", false, "mDNS-.local-can-resolve-anywhere-require-auth"},
	}
	for _, tc := range cases {
		t.Run(tc.why, func(t *testing.T) {
			if got := isLocalURL(tc.in); got != tc.want {
				t.Errorf("isLocalURL(%q) = %v, want %v (%s)", tc.in, got, tc.want, tc.why)
			}
		})
	}
}

func TestComplete_RejectsOversizedResponse(t *testing.T) {
	// A spoofed/runaway provider must not OOM the CLI by streaming
	// unbounded bytes. The cap is 10 MB; write 12 MB and confirm we
	// get a clear error instead of silently buffering 12 MB of garbage.
	m := newMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// 12 MB of `x` — well past the 10 MB cap.
		// errcheck/linter cleanliness: the write may short-circuit when
		// the client side detects the cap and closes mid-stream, which
		// is the whole point of this test. Discard the return.
		_, _ = w.Write(make([]byte, 12*1024*1024))
	})
	c := New(m.server.URL, "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", 30)

	_, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, false)
	if err == nil {
		t.Fatal("expected oversize error, got nil")
	}
	if !strings.Contains(err.Error(), "exceeded") {
		t.Errorf("error should mention size cap, got: %v", err)
	}
}

func TestComplete_MalformedJSONResponse(t *testing.T) {
	m := newMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`not-json`))
	})
	c := New(m.server.URL, "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", 5)

	_, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, false)
	if err == nil {
		t.Fatal("expected parse error, got nil")
	}
	if !strings.Contains(err.Error(), "parse response") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestComplete_RespectsContextCancellation(t *testing.T) {
	// Server intentionally slow so the context fires first.
	m := newMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			_, _ = w.Write([]byte(`{}`))
		}
	})
	c := New(m.server.URL, "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", 30)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, _, err := c.Complete(ctx, []Message{{Role: "user", Content: "x"}}, false)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected context cancellation error")
	}
	// Tight enough to catch real cancellation regressions, loose enough
	// to not flake on slow CI runners.
	if elapsed > 300*time.Millisecond {
		t.Errorf("Complete didn't honor ctx cancellation promptly; took %v", elapsed)
	}
}

// errRoundTripper is a stub transport that always returns a fixed error,
// giving tests a deterministic network failure without depending on any
// particular port being unbound.
type errRoundTripper struct{ err error }

func (e *errRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, e.err
}

func TestComplete_NetworkErrorIncludesURL(t *testing.T) {
	c := New("http://127.0.0.1:9999", "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", 5)
	// Inject a stub transport so the failure is deterministic and does not
	// depend on whether port 9999 happens to be unbound in the test environment.
	c.HTTP.Transport = &errRoundTripper{err: errors.New("connection refused")}

	_, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}, false)
	if err == nil {
		t.Fatal("expected network error, got nil")
	}
	if !strings.Contains(err.Error(), "127.0.0.1:9999") {
		t.Errorf("error should include base URL for debugging, got: %v", err)
	}
}

func TestComplete_BodyContainsMessages(t *testing.T) {
	m := newMockServer(t, okResponse("ok"))
	c := New(m.server.URL, "sk-x", "LOCAL_REVIEW_API_KEY", "gpt-4", 5)

	msgs := []Message{
		{Role: "system", Content: "be terse"},
		{Role: "user", Content: "hello"},
	}
	_, _, err := c.Complete(context.Background(), msgs, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var body struct {
		Messages []Message `json:"messages"`
	}
	if err := json.Unmarshal(m.lastBody, &body); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if len(body.Messages) != 2 {
		t.Fatalf("messages: want 2, got %d", len(body.Messages))
	}
	if body.Messages[0].Role != "system" || body.Messages[0].Content != "be terse" {
		t.Errorf("system message wrong: %+v", body.Messages[0])
	}
	if body.Messages[1].Role != "user" || body.Messages[1].Content != "hello" {
		t.Errorf("user message wrong: %+v", body.Messages[1])
	}
}

// Custom headers (llms.<name>.headers / headers_env) must reach the
// chat-completions request, applied AFTER the built-ins: a custom
// Authorization replaces the api_key bearer (gateways with a non-Bearer
// scheme), while Content-Type stays the client's JSON.
func TestComplete_SendsCustomHeadersAndCustomAuthorizationWins(t *testing.T) {
	m := newMockServer(t, okResponse("ok"))
	c := New(m.server.URL, "sk-test", "LOCAL_REVIEW_API_KEY", "gpt-4o-mini", 5)
	c.Headers = map[string]string{
		"X-Example-Header": "test-value",
		"Authorization":    "Basic dGVzdDp0ZXN0",
	}
	if _, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "hi"}}, false); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	h := m.lastRequest.Header
	if got := h.Get("X-Example-Header"); got != "test-value" {
		t.Errorf("custom header not sent: X-Example-Header = %q", got)
	}
	if got := h.Get("Authorization"); got != "Basic dGVzdDp0ZXN0" {
		t.Errorf("custom Authorization must replace the bearer, got %q", got)
	}
	if got := h.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
}

// SetRequestHeaders is the one place the probe and the review call get
// their auth + custom headers from; pin each branch of its contract.
func TestSetRequestHeaders_BearerOnlyWithKeyAndCustomHeadersWin(t *testing.T) {
	cases := []struct {
		name     string
		apiKey   string
		custom   map[string]string
		wantAuth string
	}{
		{name: "no key, no headers: no Authorization at all", wantAuth: ""},
		{name: "key only: bearer", apiKey: "sk-test", wantAuth: "Bearer sk-test"},
		{name: "custom Authorization replaces the bearer", apiKey: "sk-test",
			custom: map[string]string{"Authorization": "Token test-value"}, wantAuth: "Token test-value"},
		{name: "custom headers without key leave Authorization unset",
			custom: map[string]string{"X-Api-Key": "test-value"}, wantAuth: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			SetRequestHeaders(h, tc.apiKey, tc.custom)
			if got := h.Get("Authorization"); got != tc.wantAuth {
				t.Errorf("Authorization = %q, want %q", got, tc.wantAuth)
			}
			if _, present := h["Authorization"]; tc.wantAuth == "" && present {
				t.Error("Authorization must be absent (an empty bearer breaks Ollama/vLLM)")
			}
			for k, v := range tc.custom {
				if got := h.Get(k); got != v {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
		})
	}
}

// A remote endpoint normally needs an API key before the diff is POSTed,
// but a gateway may authenticate with its own header (`api-key`,
// `x-api-key`), so configured custom headers defer that call to the
// endpoint's own 401. Uses a non-local URL: an httptest server is
// loopback and would pass via the isLocalURL bypass instead.
func TestValidateCompleteRequest_CustomHeadersSkipKeyPrecheck(t *testing.T) {
	c := New("https://api.example.com/v1", "", "", "gpt-4", 0)
	if err := validateCompleteRequest(c); err == nil {
		t.Fatal("precondition: a remote URL with no key and no headers must be refused")
	}
	c.Headers = map[string]string{"X-Api-Key": "test-value"}
	if err := validateCompleteRequest(c); err != nil {
		t.Errorf("custom headers configured: the key pre-check must defer to the endpoint, got %v", err)
	}
	c.BaseURL = "file:///etc/passwd"
	if err := validateCompleteRequest(c); err == nil {
		t.Error("custom headers must not bypass the http(s) scheme check")
	}
}

// With custom headers the key pre-check defers to the endpoint, so a
// forgotten `export` of the configured api_key_env reaches the endpoint
// without a bearer. Its 401/403 must then name the empty variable — the
// likely fix — next to the endpoint's own message; other failures, or a
// request that did carry a key, get no such hint.
func TestComplete_AuthRejectionNamesEmptyAPIKeyEnvWhenHeadersBypassedPrecheck(t *testing.T) {
	m := newMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"No auth credentials found"}}`))
	})
	headers := map[string]string{"X-Title": "local-review"}
	msgs := []Message{{Role: "user", Content: "hi"}}

	c := New(m.server.URL, "", "EXAMPLE_API_KEY", "m", 5)
	c.Headers = headers
	_, _, err := c.Complete(context.Background(), msgs, false)
	if err == nil {
		t.Fatal("expected the 401 to surface as an error")
	}
	for _, want := range []string{"No auth credentials found", "$EXAMPLE_API_KEY is unset or empty"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should contain %q", err, want)
		}
	}

	withKey := New(m.server.URL, "sk-test", "EXAMPLE_API_KEY", "m", 5)
	withKey.Headers = headers
	if _, _, err := withKey.Complete(context.Background(), msgs, false); err == nil || strings.Contains(err.Error(), "no bearer token") {
		t.Errorf("a request that carried a key must not blame the env var, got %v", err)
	}
}

func TestMissingKeyHint_OnlyForAuthRejectionsWithHeadersAndEmptyKeyEnv(t *testing.T) {
	base := func() *Client {
		c := New("https://api.example.com/v1", "", "EXAMPLE_API_KEY", "m", 0)
		c.Headers = map[string]string{"X-Title": "local-review"}
		return c
	}
	if got := missingKeyHint(base(), http.StatusForbidden); !strings.Contains(got, "$EXAMPLE_API_KEY") {
		t.Errorf("403 with headers + empty key env should name the variable, got %q", got)
	}
	if got := missingKeyHint(base(), http.StatusInternalServerError); got != "" {
		t.Errorf("a 500 is not an auth problem, got %q", got)
	}
	noEnv := base()
	noEnv.APIKeyEnv = ""
	if got := missingKeyHint(noEnv, http.StatusUnauthorized); got != "" {
		t.Errorf("no api_key_env configured: nothing to name, got %q", got)
	}
	noHeaders := base()
	noHeaders.Headers = nil
	if got := missingKeyHint(noHeaders, http.StatusUnauthorized); got != "" {
		t.Errorf("without custom headers the pre-check already refused; no hint expected, got %q", got)
	}
	// A custom Authorization replaces the bearer anyway, so the empty
	// variable isn't the cause — e.g. a CLI-named provider that inherits
	// ANTHROPIC_API_KEY but authenticates with its own token.
	customAuth := base()
	customAuth.Headers = map[string]string{"authorization": "Token test-value"}
	if got := missingKeyHint(customAuth, http.StatusUnauthorized); got != "" {
		t.Errorf("a custom Authorization header must suppress the hint, got %q", got)
	}
}

// RedirectPolicy keeps custom headers on the configured endpoint: same
// hostname AND port with the scheme unchanged, or an http→https upgrade
// between the default ports — always judged against the ORIGINAL request
// (via[0]), whatever hops came between. Anything else is refused once
// custom headers are set; without them it is Go's default policy (only
// the hop cap). A refusal names its target as scheme://host — never the
// path, query, or a header value.
func TestRedirectPolicy_KeepsCustomHeadersOnTheConfiguredEndpoint(t *testing.T) {
	headers := map[string]string{"X-Api-Key": "test-secret"}
	cases := []struct {
		name    string
		custom  map[string]string
		from    string
		prior   []string // hops already followed after from, oldest first
		to      string
		wantErr bool
	}{
		{name: "no custom headers: cross-host followed as before", from: "https://api.example.com/v1/models", to: "https://other.example.com/v1/models"},
		{name: "same endpoint, other path", custom: headers, from: "https://api.example.com/v1/models", to: "https://api.example.com/v2/models"},
		{name: "explicit default port is the same endpoint", custom: headers, from: "https://api.example.com/v1/models", to: "https://API.example.com:443/v1/models"},
		{name: "http to https upgrade on default ports", custom: headers, from: "http://api.example.com/v1/models", to: "https://api.example.com/v1/models"},
		{name: "same IPv6 endpoint (hex digits fold)", custom: headers, from: "http://[fd00::1]:11434/v1/models", to: "http://[FD00::1]:11434/v2/models"},
		{name: "judged against the original, not the previous hop", custom: headers, from: "http://api.example.com/v1/models",
			prior: []string{"https://api.example.com/v1/models"}, to: "http://api.example.com/v1/models2"},
		{name: "other host", custom: headers, from: "https://api.example.com/v1/models", to: "https://other.example.com/v1/models", wantErr: true},
		{name: "off-endpoint hop after a same-endpoint one", custom: headers, from: "https://api.example.com/v1/models",
			prior: []string{"https://api.example.com/v1/models/"}, to: "https://other.example.com/v1/models", wantErr: true},
		{name: "subdomain is another host here", custom: headers, from: "https://example.com/v1/models", to: "https://api.example.com/v1/models", wantErr: true},
		{name: "same hostname, other port", custom: headers, from: "http://127.0.0.1:8080/v1/models", to: "http://127.0.0.1:9090/v1/models", wantErr: true},
		{name: "other IPv6 host", custom: headers, from: "http://[fd00::1]:11434/v1/models", to: "http://[fd00::2]:11434/v1/models", wantErr: true},
		{name: "upgrade from a non-default port", custom: headers, from: "http://api.example.com:8080/v1/models", to: "https://api.example.com/v1/models", wantErr: true},
		{name: "upgrade onto a non-default https port", custom: headers, from: "http://api.example.com/v1/models", to: "https://api.example.com:8443/v1/models", wantErr: true},
		{name: "https to http downgrade", custom: headers, from: "https://api.example.com/v1/models", to: "http://api.example.com/v1/models", wantErr: true},
		// Unicode case folding is not DNS equality: net/http dials the
		// IDNA form, where these are different, separately registrable
		// names (ẞ → "ss", ß and ς kept distinct).
		{name: "IDN: ß vs ẞ are different DNS names", custom: headers, from: "http://straße.example:8080/v1/models", to: "http://STRAẞE.example:8080/v1/models", wantErr: true},
		{name: "IDN: σ vs ς are different DNS names", custom: headers, from: "http://σ.example/v1/models", to: "http://ς.example/v1/models", wantErr: true},
		{name: "IDN: punycode vs Unicode spelling refused (fail closed)", custom: headers, from: "http://xn--strae-oqa.example/v1/models", to: "http://straße.example/v1/models", wantErr: true},
		{name: "refusal names only scheme://host", custom: headers, from: "https://api.example.com/v1/models", to: "https://other.example.com:8443/v1/models?token=test-secret", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var via []*http.Request
			for _, u := range append([]string{tc.from}, tc.prior...) {
				r, err := http.NewRequest("GET", u, nil)
				if err != nil {
					t.Fatalf("bad test URL %q: %v", u, err)
				}
				via = append(via, r)
			}
			to, err := http.NewRequest("GET", tc.to, nil)
			if err != nil {
				t.Fatalf("bad test URL %q: %v", tc.to, err)
			}
			err = RedirectPolicy(tc.custom)(to, via)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if err == nil {
				return
			}
			if target := fmt.Sprintf("%q", to.URL.Scheme+"://"+to.URL.Host); !strings.Contains(err.Error(), target) {
				t.Errorf("the refusal should name its target %s: %v", target, err)
			}
			for _, leak := range []string{"test-secret", "token=", "/v1/models"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("the refusal must name only scheme://host, but contains %q: %v", leak, err)
				}
			}
		})
	}

	// Go's default cap: the 10th redirect is refused, the 9th followed —
	// with or without custom headers (a literal, so the cap can't drift
	// along with the constant).
	chain := func(n int) []*http.Request {
		via := make([]*http.Request, n)
		for i := range via {
			via[i], _ = http.NewRequest("GET", "https://api.example.com/v1/models", nil)
		}
		return via
	}
	next, _ := http.NewRequest("GET", "https://api.example.com/v1/models", nil)
	for _, custom := range []map[string]string{nil, headers} {
		if err := RedirectPolicy(custom)(next, chain(10)); err == nil {
			t.Errorf("the 10th redirect must be refused (custom headers: %v)", custom != nil)
		}
		if err := RedirectPolicy(custom)(next, chain(9)); err != nil {
			t.Errorf("the 9th redirect must be followed (custom headers: %v): %v", custom != nil, err)
		}
	}
}

// countingServer answers every request with a canned chat completion and
// counts how many it received.
func countingServer(t *testing.T) (*httptest.Server, *int32) {
	t.Helper()
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		okResponse("ok")(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// redirectingServer 307-redirects every request to target + the same path
// (a 307 re-sends the POST body — the diff — to the new location).
func redirectingServer(t *testing.T, target string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// With custom headers, a redirect to another endpoint (here: another
// port) is refused before anything is sent there — neither the headers
// nor the re-sent diff reach it. Without custom headers the redirect is
// followed exactly as before.
func TestComplete_CrossEndpointRedirectRefusedOnlyWithCustomHeaders(t *testing.T) {
	target, hits := countingServer(t)
	origin := redirectingServer(t, target.URL)
	msgs := []Message{{Role: "user", Content: "diff"}}

	c := New(origin.URL+"/v1", "", "", "m", 5)
	c.Headers = map[string]string{"X-Api-Key": "test-secret"}
	_, _, err := c.Complete(context.Background(), msgs, false)
	if err == nil || !strings.Contains(err.Error(), "refusing redirect") {
		t.Fatalf("want a refused redirect, got %v", err)
	}
	if strings.Contains(err.Error(), "test-secret") {
		t.Errorf("the error must not print the header value: %v", err)
	}
	if got := atomic.LoadInt32(hits); got != 0 {
		t.Errorf("the redirect target must never be contacted, got %d request(s)", got)
	}

	plain := New(origin.URL+"/v1", "", "", "m", 5)
	if _, _, err := plain.Complete(context.Background(), msgs, false); err != nil {
		t.Fatalf("without custom headers the redirect must still be followed: %v", err)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Errorf("the unchanged path should reach the target once, got %d", got)
	}
}

// A redirect that stays on the configured endpoint is still followed, and
// the custom header still arrives.
func TestComplete_SameEndpointRedirectKeepsCustomHeaders(t *testing.T) {
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			http.Redirect(w, r, "/v2/chat/completions", http.StatusTemporaryRedirect)
			return
		}
		gotHeader = r.Header.Get("X-Api-Key")
		okResponse("ok")(w, r)
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL+"/v1", "", "", "m", 5)
	c.Headers = map[string]string{"X-Api-Key": "test-secret"}
	if _, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "hi"}}, false); err != nil {
		t.Fatalf("a same-endpoint redirect must be followed: %v", err)
	}
	if gotHeader != "test-secret" {
		t.Errorf("custom header lost on a same-endpoint redirect: %q", gotHeader)
	}
}

// Every hop is checked, not just the first: a same-endpoint redirect
// followed by a cross-endpoint one is refused before the target is
// contacted.
func TestComplete_MultiHopRedirectOffEndpointRefused(t *testing.T) {
	target, hits := countingServer(t)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			http.Redirect(w, r, "/v1/chat/completions/", http.StatusTemporaryRedirect)
			return
		}
		http.Redirect(w, r, target.URL+"/v1/chat/completions", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(origin.Close)

	c := New(origin.URL+"/v1", "", "", "m", 5)
	c.Headers = map[string]string{"X-Api-Key": "test-secret"}
	_, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "diff"}}, false)
	if err == nil || !strings.Contains(err.Error(), "refusing redirect") {
		t.Fatalf("the second, off-endpoint hop must be refused, got %v", err)
	}
	if got := atomic.LoadInt32(hits); got != 0 {
		t.Errorf("the redirect target must never be contacted, got %d request(s)", got)
	}
}

// A refused redirect's error must not carry the redirect target's path or
// query: net/http puts the full Location on the *url.Error it returns, and
// a Location can hold a presigned token. Only scheme://host may show.
func TestComplete_RefusedRedirectErrorShowsOnlySchemeAndHost(t *testing.T) {
	target, hits := countingServer(t)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/chat/completions?token=test-secret", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(origin.Close)

	c := New(origin.URL+"/v1", "", "", "m", 5)
	c.Headers = map[string]string{"X-Api-Key": "test-value"}
	_, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "diff"}}, false)
	if err == nil || !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("want a refused redirect, got %v", err)
	}
	for _, leak := range []string{"token=", "test-secret", "/v1/chat/completions?"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the error must name only scheme://host, but contains %q: %v", leak, err)
		}
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%q", target.URL)) {
		t.Errorf("the error should still name the refused target %q: %v", target.URL, err)
	}
	if got := atomic.LoadInt32(hits); got != 0 {
		t.Errorf("the redirect target must never be contacted, got %d request(s)", got)
	}
}

func TestRedactRefusedRedirect(t *testing.T) {
	refused := fmt.Errorf("%w to %q: …", ErrRedirectRefused, "https://other.example.com")
	ue := &url.Error{Op: "Post", URL: "https://other.example.com:8443/x?token=test-secret", Err: refused}

	got := RedactRefusedRedirect(ue)
	if strings.Contains(got.Error(), "token") || strings.Contains(got.Error(), "/x") {
		t.Errorf("path and query must be dropped: %v", got)
	}
	if !strings.Contains(got.Error(), `"https://other.example.com:8443"`) {
		t.Errorf("scheme://host should remain: %v", got)
	}
	if !errors.Is(got, ErrRedirectRefused) {
		t.Error("the redacted error must still unwrap to ErrRedirectRefused")
	}
	if ue.URL != "https://other.example.com:8443/x?token=test-secret" {
		t.Error("the original error must not be mutated")
	}

	unparsable := &url.Error{Op: "Post", URL: "://bad?token=test-secret", Err: refused}
	if got := RedactRefusedRedirect(unparsable); strings.Contains(got.Error(), "token") {
		t.Errorf("an unparsable Location must not leak either: %v", got)
	}

	other := &url.Error{Op: "Post", URL: "https://api.example.com/v1/chat/completions", Err: errors.New("connection refused")}
	if got := RedactRefusedRedirect(other); got != error(other) {
		t.Errorf("errors other than a refused redirect must pass through unchanged, got %v", got)
	}

	// A protocol-relative Location keeps a well-formed //host, and
	// userinfo in a Location never shows (u.Host excludes it). The want
	// strings are the *url.Error's own `Op "URL": ` part — the policy's
	// message also names a host, so checking the host alone would pass
	// even if the redaction did nothing.
	cases := map[string]string{
		"//other.example.com/x?token=test-secret":           `Post "//other.example.com": `,
		"https://user:pass@other.example.com/x?token=t":     `Post "https://other.example.com": `,
		"http://other.example.com:8080/a/b?session=test-id": `Post "http://other.example.com:8080": `,
	}
	for loc, want := range cases {
		got := RedactRefusedRedirect(&url.Error{Op: "Post", URL: loc, Err: refused})
		if !strings.Contains(got.Error(), want) {
			t.Errorf("%q: want %s in %v", loc, want, got)
		}
		for _, leak := range []string{"user", "pass", "token", "session", "/x", "/a/b"} {
			if strings.Contains(got.Error(), leak) {
				t.Errorf("%q: redacted error leaks %q: %v", loc, leak, got)
			}
		}
	}

	// The hop cap is a policy stop too: its Location is redacted the same way.
	capped := &url.Error{Op: "Get", URL: "/v1/models?token=test-secret", Err: fmt.Errorf("%w after %d redirects", ErrTooManyRedirects, maxRedirects)}
	if got := RedactRefusedRedirect(capped); strings.Contains(got.Error(), "token") || !errors.Is(got, ErrTooManyRedirects) {
		t.Errorf("a capped redirect must be redacted and still unwrap to ErrTooManyRedirects, got %v", got)
	}
}

// The hop cap's error goes through the same redaction, with or without
// custom headers: a redirect loop that adds a token to every Location
// must not print it. The message itself stays Go's own wording.
func TestComplete_RedirectCapErrorOmitsTheLocationQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/v1/chat/completions?token=test-secret", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)

	for _, headers := range []map[string]string{nil, {"X-Api-Key": "test-value"}} {
		c := New(srv.URL+"/v1", "", "", "m", 5)
		c.Headers = headers
		_, _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "diff"}}, false)
		if err == nil || !errors.Is(err, ErrTooManyRedirects) || !strings.Contains(err.Error(), "stopped after 10 redirects") {
			t.Fatalf("headers=%v: want the hop-cap error, got %v", headers, err)
		}
		if strings.Contains(err.Error(), "token=") || strings.Contains(err.Error(), "test-secret") {
			t.Errorf("headers=%v: the cap error must not show the Location query: %v", headers, err)
		}
	}
}
