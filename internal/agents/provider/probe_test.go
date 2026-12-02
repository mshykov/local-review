package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Happy path — a /v1/models endpoint returning the canonical
// OpenAI-style envelope. Probe should succeed and not consult auth.
func TestProbe_OK(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			t.Errorf("probe must hit /models, got %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"qwen2.5-coder:7b"}]}`))
	}))
	t.Cleanup(s.Close)
	if err := Probe(context.Background(), s.URL, "", nil, 2*time.Second); err != nil {
		t.Fatalf("Probe: %v", err)
	}
}

// Defense-in-depth: a non-http(s) base_url must be rejected before any
// request is built — never hand file:// / gopher:// to the HTTP client.
func TestProbe_RejectsNonHTTPScheme(t *testing.T) {
	for _, bad := range []string{"file:///etc/passwd", "gopher://host/1", "ftp://host", "/etc/passwd", "host:1234/v1"} {
		if err := Probe(context.Background(), bad, "", nil, time.Second); err == nil {
			t.Errorf("Probe(%q) = nil, want scheme-validation error", bad)
		}
	}
}

// isHTTPScheme is case-insensitive (RFC 3986): HTTPS:// must be accepted,
// non-http(s) schemes rejected.
func TestIsHTTPScheme(t *testing.T) {
	for _, ok := range []string{"http://x/v1", "https://x/v1", "HTTP://x", "HTTPS://x", "Http://localhost:11434/v1"} {
		if !isHTTPScheme(ok) {
			t.Errorf("isHTTPScheme(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"file:///etc/passwd", "gopher://x", "ftp://x", "/etc/passwd", "host:1234/v1", ""} {
		if isHTTPScheme(bad) {
			t.Errorf("isHTTPScheme(%q) = true, want false", bad)
		}
	}
}

// With an API key configured, the probe must send Authorization.
// Local Ollama doesn't care, but cloud providers reject without it.
func TestProbe_SendsAuthorizationWhenKeyProvided(t *testing.T) {
	var gotAuth string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	t.Cleanup(s.Close)
	if err := Probe(context.Background(), s.URL, "sk-test", nil, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("Authorization header: want %q, got %q", "Bearer sk-test", gotAuth)
	}
}

// Without an API key, the Authorization header must NOT be sent.
// Some local OpenAI-compat servers (older Ollama, vLLM) reject the
// bare `Bearer ` header — same reason llm.Client omits it when empty.
func TestProbe_OmitsAuthorizationWhenNoKey(t *testing.T) {
	var gotAuth string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(s.Close)
	if err := Probe(context.Background(), s.URL, "", nil, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "" {
		t.Errorf("Authorization must be absent when no key configured; got %q", gotAuth)
	}
}

// 4xx must surface a usable diagnostic (status + body tail) so the
// user sees WHY it failed — typical causes: wrong path (no /v1
// prefix), wrong key, model gating.
func TestProbe_Returns4xxWithBodyTail(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid_api_key"}}`))
	}))
	t.Cleanup(s.Close)
	err := Probe(context.Background(), s.URL, "sk-bad", nil, 2*time.Second)
	if err == nil {
		t.Fatal("expected error on 401")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("error must include the HTTP status: %v", err)
	}
	if !strings.Contains(err.Error(), "invalid_api_key") {
		t.Errorf("error must surface the body tail so the cause is diagnosable: %v", err)
	}
}

// A connection refused / unroutable host must fail clearly within the
// configured timeout, not hang the doctor.
func TestProbe_UnreachableHostErrors(t *testing.T) {
	// 127.0.0.1:1 is reliably refused (no listener); fast fail expected.
	start := time.Now()
	err := Probe(context.Background(), "http://127.0.0.1:1/v1", "", nil, 2*time.Second)
	if err == nil {
		t.Fatal("expected error on unreachable host")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("probe took %v; should fail fast on refused connection", elapsed)
	}
}

// 2xx with empty body is suspicious — flag it instead of reporting
// "ready" on a partial / spoofed endpoint.
func TestProbe_2xxWithEmptyBodyRejected(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Empty body
	}))
	t.Cleanup(s.Close)
	err := Probe(context.Background(), s.URL, "", nil, 2*time.Second)
	if err == nil {
		t.Fatal("2xx with empty body must NOT report ready — it's almost certainly a misconfigured proxy / WAF")
	}
}

// A gateway that requires a custom header on every request must see it on
// the readiness probe too — otherwise it 401s the probe and the provider
// is reported unreachable even though review calls would succeed.
func TestProbe_SendsCustomHeaders(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Example-Header") != "test-value" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"missing X-Example-Header"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m"}]}`))
	}))
	t.Cleanup(s.Close)

	headers := map[string]string{"X-Example-Header": "test-value"}
	if err := Probe(context.Background(), s.URL, "", headers, 2*time.Second); err != nil {
		t.Errorf("probe with the required header should succeed, got %v", err)
	}
	// Negative control: proves the server actually enforces the header.
	if err := Probe(context.Background(), s.URL, "", nil, 2*time.Second); err == nil {
		t.Error("probe without the required header should fail against an enforcing server")
	}
}

// The readiness probe has its own HTTP client, so it needs the same
// redirect policy: with custom headers, a /models redirect to another
// endpoint is refused before the target is contacted; without them the
// redirect is followed as before.
func TestProbe_CrossEndpointRedirectRefusedOnlyWithCustomHeaders(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	t.Cleanup(target.Close)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path+"?token=test-token", http.StatusFound)
	}))
	t.Cleanup(origin.Close)

	headers := map[string]string{"X-Api-Key": "test-secret"}
	err := Probe(context.Background(), origin.URL+"/v1", "", headers, 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "refusing redirect") {
		t.Fatalf("want a refused redirect, got %v", err)
	}
	// net/http puts the full Location on the error; only scheme://host may
	// reach the user (a Location can carry a presigned token).
	for _, leak := range []string{"token=", "test-token", "test-secret"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the probe error must name only scheme://host, but contains %q: %v", leak, err)
		}
	}
	// The *url.Error's own `Op "URL": ` part, not just the host: the
	// policy's message names the host too, so a bare host check would pass
	// even if the redaction dropped the target.
	if want := `Get "` + target.URL + `": `; !strings.Contains(err.Error(), want) {
		t.Errorf("the probe error should name the refused target as %q: %v", want, err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the redirect target must never be contacted, got %d request(s)", n)
	}

	if err := Probe(context.Background(), origin.URL+"/v1", "", nil, 2*time.Second); err != nil {
		t.Fatalf("without custom headers the redirect must still be followed: %v", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("the unchanged path should reach the target once, got %d", n)
	}
}
