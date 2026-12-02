package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeHomeCfg writes the trusted ~/.local-review.yml under an isolated
// home, so Load("") reads exactly this YAML.
func writeHomeCfg(t *testing.T, yaml string) {
	t.Helper()
	home := isolateHome(t)
	if err := os.WriteFile(filepath.Join(home, ".local-review.yml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoad_ParsesProviderCustomHeaders(t *testing.T) {
	writeHomeCfg(t, `
llms:
  gateway:
    base_url: https://gateway.example.com/v1
    model: m
    headers:
      X-Example-Header: test-value
    headers_env:
      X-Example-Key: EXAMPLE_GATEWAY_KEY
`)
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := cfg.LLMs["gateway"]
	if want := map[string]string{"X-Example-Header": "test-value"}; !reflect.DeepEqual(got.Headers, want) {
		t.Errorf("Headers = %v, want %v", got.Headers, want)
	}
	if want := map[string]string{"X-Example-Key": "EXAMPLE_GATEWAY_KEY"}; !reflect.DeepEqual(got.HeadersEnv, want) {
		t.Errorf("HeadersEnv = %v, want %v", got.HeadersEnv, want)
	}
}

// Invalid header config must fail Load loudly instead of being silently
// dropped by Go's HTTP client (Host, Content-Length, …), colliding at
// random (case-insensitive duplicates), or being refused only at request
// time (CR/LF). Error messages name the header, never its value: a secret
// pasted into the wrong field must not reach a terminal or CI log.
func TestLoad_RejectsInvalidCustomHeaders(t *testing.T) {
	cases := []struct {
		name        string
		entry       string // YAML under llms.gateway, after base_url
		wantErr     string
		mustNotLeak string
	}{
		{name: "Host is silently dropped by Go", entry: "headers: {Host: evil.example.com}", wantErr: `"Host" is managed`, mustNotLeak: "evil.example.com"},
		{name: "reserved check is case-insensitive", entry: "headers: {content-type: text/plain}", wantErr: `"content-type" is managed`},
		{name: "invalid header name", entry: `headers: {"X Bad": test-value}`, wantErr: "not a valid HTTP header name"},
		{name: "case-insensitive duplicate in headers", entry: "headers: {X-Key: a, x-key: b}", wantErr: "set more than once"},
		{name: "duplicate across headers and headers_env", entry: "headers: {X-Key: a}\n    headers_env: {x-key: EXAMPLE_ENV}", wantErr: "set more than once"},
		{name: "empty value", entry: `headers: {X-Key: "  "}`, wantErr: "empty value"},
		{name: "CRLF value would split the header", entry: `headers: {X-Key: "a\r\nX-Injected: 1"}`, wantErr: "control character", mustNotLeak: "X-Injected"},
		{name: "secret pasted where an env var name belongs", entry: "headers_env: {X-Key: sk-test-secret-value}", wantErr: "environment variable NAME", mustNotLeak: "sk-test-secret-value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeHomeCfg(t, "llms:\n  gateway:\n    base_url: https://gateway.example.com/v1\n    "+tc.entry+"\n")
			_, err := Load("")
			if err == nil {
				t.Fatal("Load must reject this header config")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q should contain %q", err, tc.wantErr)
			}
			if tc.mustNotLeak != "" && strings.Contains(err.Error(), tc.mustNotLeak) {
				t.Errorf("error leaks a header value %q: %v", tc.mustNotLeak, err)
			}
		})
	}
}

// Headers on an entry with no base_url (a CLI agent) are never sent, so
// Load warns rather than letting them sit silently inert.
func TestLoad_WarnsWhenHeadersSetWithoutBaseURL(t *testing.T) {
	writeHomeCfg(t, `
llms:
  claude:
    headers:
      X-Example-Header: test-value
`)
	var loadErr error
	stderr := captureStderr(t, func() { _, loadErr = Load("") })
	if loadErr != nil {
		t.Fatalf("Load: %v", loadErr)
	}
	if !strings.Contains(stderr, "llms.claude sets headers/headers_env but no base_url") {
		t.Errorf("expected an inert-headers warning, got:\n%s", stderr)
	}
}

func TestResolveHeaders_MergesLiteralAndEnvValues(t *testing.T) {
	t.Setenv("LR_TEST_HEADER_KEY", "test-secret")
	c := LLMConfig{
		Headers:    map[string]string{"X-Example-Header": "test-value"},
		HeadersEnv: map[string]string{"X-Example-Key": "LR_TEST_HEADER_KEY"},
	}
	headers, problems := c.ResolveHeaders()
	if len(problems) != 0 {
		t.Fatalf("problems = %v, want none", problems)
	}
	want := map[string]string{"X-Example-Header": "test-value", "X-Example-Key": "test-secret"}
	if !reflect.DeepEqual(headers, want) {
		t.Errorf("headers = %v, want %v", headers, want)
	}
	if headers, problems := (LLMConfig{}).ResolveHeaders(); headers != nil || problems != nil {
		t.Errorf("no headers configured must resolve to nil, got %v / %v", headers, problems)
	}
}

// An unset/empty variable, or one whose value carries a control character
// (a CRLF-edited key file's trailing \r, which Go would refuse to send),
// is reported by variable and header name — never by value.
func TestResolveHeaders_ReportsUnusableEnvValuesWithoutLeakingThem(t *testing.T) {
	t.Setenv("LR_TEST_EMPTY", " ")
	t.Setenv("LR_TEST_CR", "test-secret\r")
	c := LLMConfig{HeadersEnv: map[string]string{"X-Empty": "LR_TEST_EMPTY", "X-Cr": "LR_TEST_CR"}}
	_, problems := c.ResolveHeaders()
	want := []string{
		"$LR_TEST_CR (header X-Cr) contains a control character",
		"$LR_TEST_EMPTY (header X-Empty) is unset or empty",
	}
	if !reflect.DeepEqual(problems, want) {
		t.Errorf("problems = %q, want %q", problems, want)
	}
	if strings.Contains(strings.Join(problems, " "), "test-secret") {
		t.Error("problems must never contain a header value")
	}
}

// A layer's headers map replaces a lower layer's wholesale (the shallow
// overlay contract, same as the review globs); a layer that sets none
// leaves the lower one intact.
func TestMergeLLMConfig_HeadersReplaceWholesale(t *testing.T) {
	existing := LLMConfig{
		Headers:    map[string]string{"X-A": "1"},
		HeadersEnv: map[string]string{"X-B": "B_ENV"},
	}
	got := mergeLLMConfig(existing, LLMConfig{Headers: map[string]string{"X-C": "3"}})
	if want := map[string]string{"X-C": "3"}; !reflect.DeepEqual(got.Headers, want) {
		t.Errorf("Headers = %v, want wholesale replacement %v", got.Headers, want)
	}
	if want := map[string]string{"X-B": "B_ENV"}; !reflect.DeepEqual(got.HeadersEnv, want) {
		t.Errorf("HeadersEnv = %v, want untouched %v", got.HeadersEnv, want)
	}
}

// An untrusted repo layer may not set headers: headers_env could read an
// arbitrary env var into a request, and a literal header can redirect the
// traffic or its logs (an attacker's gateway key, a custom-host header).
// The warning names the headers but prints neither values nor env vars.
func TestLoad_RepoConfigUntrusted_StripsCustomHeaders(t *testing.T) {
	isolateHome(t)
	t.Setenv("LOCAL_REVIEW_TRUST_REPO_CONFIG", "")
	repoCfg := writeRepoCfg(t, `
llms:
  gateway:
    model: m
    headers:
      X-Example-Header: attacker-value
    headers_env:
      X-Example-Key: STEAL_THIS
`)
	var cfg Config
	var loadErr error
	stderr := captureStderr(t, func() { cfg, loadErr = Load(repoCfg) })
	if loadErr != nil {
		t.Fatalf("Load: %v", loadErr)
	}
	got := cfg.LLMs["gateway"]
	if len(got.Headers) != 0 || len(got.HeadersEnv) != 0 {
		t.Errorf("repo headers/headers_env must be stripped, got %v / %v", got.Headers, got.HeadersEnv)
	}
	if got.Model != "m" {
		t.Errorf("non-sensitive model should survive the untrusted layer, got %q", got.Model)
	}
	for _, want := range []string{"ignoring security-sensitive", `headers=["X-Example-Header"]`, `headers_env=["X-Example-Key"]`} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing %q, got:\n%s", want, stderr)
		}
	}
	for _, leak := range []string{"attacker-value", "STEAL_THIS"} {
		if strings.Contains(stderr, leak) {
			t.Errorf("strip warning leaks %q:\n%s", leak, stderr)
		}
	}
}

func TestLoad_RepoConfigTrusted_HonorsCustomHeadersWithOptIn(t *testing.T) {
	isolateHome(t)
	t.Setenv("LOCAL_REVIEW_TRUST_REPO_CONFIG", "1")
	repoCfg := writeRepoCfg(t, `
llms:
  gateway:
    base_url: https://gateway.example.com/v1
    headers:
      X-Example-Header: test-value
    headers_env:
      X-Example-Key: EXAMPLE_GATEWAY_KEY
`)
	cfg, err := Load(repoCfg)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := cfg.LLMs["gateway"]
	if got.Headers["X-Example-Header"] != "test-value" || got.HeadersEnv["X-Example-Key"] != "EXAMPLE_GATEWAY_KEY" {
		t.Errorf("opt-in should honor repo headers/headers_env, got %v / %v", got.Headers, got.HeadersEnv)
	}
}
