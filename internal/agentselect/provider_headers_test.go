package agentselect

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mshykov/local-review/internal/cli"
	"github.com/mshykov/local-review/internal/config"
)

// captureStderr redirects os.Stderr for the duration of fn and returns
// what was written. These tests aren't parallel, so the swap is safe.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = old }()
	defer func() { _ = r.Close() }()
	fn()
	_ = w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

func TestProviderSpecsFromConfig_ResolvesHeadersEnv(t *testing.T) {
	t.Setenv("LR_TEST_GATEWAY_KEY", "test-secret")
	cfg := config.Config{LLMs: map[string]config.LLMConfig{
		"gateway": {
			BaseURL:    "https://gateway.example.com/v1",
			Headers:    map[string]string{"X-Example-Header": "test-value"},
			HeadersEnv: map[string]string{"X-Example-Key": "LR_TEST_GATEWAY_KEY"},
		},
	}}
	specs := ProviderSpecsFromConfig(cfg)
	want := map[string]string{"X-Example-Header": "test-value", "X-Example-Key": "test-secret"}
	if len(specs) != 1 || !reflect.DeepEqual(specs[0].Headers, want) {
		t.Fatalf("spec headers = %+v, want literal + env-resolved %v", specs, want)
	}
}

// The shared constructor can't tell who is asking (doctor, a default run,
// --only), so for a provider whose headers_env variable is unset it
// reports instead of deciding: the spec stays, carrying HeaderProblems
// and NO headers (a partial header set must never be sent), and nothing
// is printed — Select and doctor own the messaging.
func TestProviderSpecsFromConfig_UnresolvableHeaderEnvCarriesProblemsNotHeaders(t *testing.T) {
	t.Setenv("LR_TEST_UNSET_KEY", "")
	cfg := config.Config{LLMs: map[string]config.LLMConfig{
		"gateway": {
			BaseURL:    "https://gateway.example.com/v1",
			Headers:    map[string]string{"X-Example-Header": "test-value"},
			HeadersEnv: map[string]string{"X-Example-Key": "LR_TEST_UNSET_KEY"},
		},
		"ollama": {BaseURL: "http://localhost:11434/v1"},
	}}

	var specs []cli.ProviderSpec
	stderr := captureStderr(t, func() { specs = ProviderSpecsFromConfig(cfg) })
	if len(specs) != 2 || specs[0].Name != "gateway" || specs[1].Name != "ollama" {
		t.Fatalf("both entries must keep a spec, got %+v", specs)
	}
	gw := specs[0]
	if gw.Headers != nil {
		t.Errorf("a spec with header problems must carry no headers, got %v", gw.Headers)
	}
	problems := strings.Join(gw.HeaderProblems, "; ")
	for _, want := range []string{"$LR_TEST_UNSET_KEY", "X-Example-Key", "is unset or empty"} {
		if !strings.Contains(problems, want) {
			t.Errorf("HeaderProblems missing %q, got %q", want, problems)
		}
	}
	if strings.Contains(problems, "test-value") {
		t.Errorf("HeaderProblems must never contain a header value, got %q", problems)
	}
	if len(specs[1].HeaderProblems) != 0 {
		t.Errorf("an entry without headers has no problems, got %v", specs[1].HeaderProblems)
	}
	if stderr != "" {
		t.Errorf("the constructor must not print (callers decide), got:\n%s", stderr)
	}
}

// Select warns about a provider skipped for unresolvable headers only
// when the user would have run it: enabled on a default run, or named by
// --only (which overrides enabled: false). A disabled entry on a default
// run, or one --only leaves out, stays quiet.
func TestSelect_WarnsAboutHeaderProblemsOnlyWhenTheProviderWouldRun(t *testing.T) {
	disabled := false
	broken := cli.LLM{Name: "gateway", BaseURL: "https://gateway.example.com/v1",
		HeaderProblems: []string{"$LR_TEST_UNSET_KEY (header X-Example-Key) is unset or empty"}}
	cases := []struct {
		name     string
		enabled  *bool
		only     string
		wantWarn bool
	}{
		{name: "enabled, default run", wantWarn: true},
		{name: "disabled, default run", enabled: &disabled, wantWarn: false},
		{name: "disabled but named by --only", enabled: &disabled, only: "gateway", wantWarn: true},
		{name: "left out by --only", only: "claude", wantWarn: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{LLMs: map[string]config.LLMConfig{
				"gateway": {BaseURL: broken.BaseURL, Enabled: tc.enabled},
			}}
			var active []cli.LLM
			stderr := captureStderr(t, func() {
				active, _, _ = Select([]cli.LLM{broken}, map[string]bool{"gateway": false}, cfg, tc.only, time.Now().UTC())
			})
			if len(active) != 0 {
				t.Fatalf("a provider with header problems must never be active, got %+v", active)
			}
			warned := strings.Contains(stderr, `skipping provider "gateway"`) && strings.Contains(stderr, "$LR_TEST_UNSET_KEY")
			if warned != tc.wantWarn {
				t.Errorf("warned = %v, want %v; stderr:\n%s", warned, tc.wantWarn, stderr)
			}
		})
	}
}

// Fail closed end to end: with a headers_env variable unset, the gateway
// must receive ZERO requests through every path that could reach it —
// detection, the light and strict pre-flights, and NewInvoker (the
// backstop for any path that builds an invoker from the detected set).
func TestProviderHeaders_UnresolvableHeaderNeverReachesEndpoint(t *testing.T) {
	t.Setenv("LR_TEST_UNSET_KEY", "")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	t.Cleanup(srv.Close)
	cfg := config.Config{LLMs: map[string]config.LLMConfig{
		"gateway": {
			BaseURL:    srv.URL,
			Model:      "m",
			Headers:    map[string]string{"X-Example-Header": "test-value"},
			HeadersEnv: map[string]string{"X-Example-Key": "LR_TEST_UNSET_KEY"},
		},
	}}

	ctx := context.Background()
	detected := cli.DetectProviders(ctx, ProviderSpecsFromConfig(cfg))
	if len(detected) != 1 || detected[0].Available || len(detected[0].HeaderProblems) == 0 {
		t.Fatalf("detection must report the provider unavailable with its problems: %+v", detected)
	}
	for _, strict := range []bool{false, true} {
		if r := cli.ProbeAll(ctx, detected, 2*time.Second, strict); r[0].IsReady() {
			t.Errorf("pre-flight (strict=%v) must refuse a provider with header problems", strict)
		}
	}
	if inv := cli.NewInvoker(detected[0]); inv != nil {
		t.Error("NewInvoker must refuse a provider with header problems")
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("the endpoint must never be contacted without a declared header, got %d request(s)", n)
	}
}

// TestProviderHeaders_ReachProbeAndChatEndToEnd drives a header-gated
// endpoint through every hop a provider's headers cross — config →
// ProviderSpecsFromConfig → cli.DetectProviders (the /models probe) →
// Select (applyConfig) → the light pre-flight → NewInvoker's chat call.
// The headers ride five struct boundaries; a hop that dropped them would
// make the provider vanish as "unreachable" with no error, so each hop is
// asserted against a server that refuses requests without them.
func TestProviderHeaders_ReachProbeAndChatEndToEnd(t *testing.T) {
	t.Setenv("LR_TEST_GATEWAY_KEY", "test-secret")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Example-Header") != "test-value" || r.Header.Get("X-Example-Key") != "test-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"missing gateway headers"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	gateway := func(withHeaders bool) config.Config {
		c := config.LLMConfig{BaseURL: srv.URL, Model: "m"}
		if withHeaders {
			c.Headers = map[string]string{"X-Example-Header": "test-value"}
			c.HeadersEnv = map[string]string{"X-Example-Key": "LR_TEST_GATEWAY_KEY"}
		}
		return config.Config{LLMs: map[string]config.LLMConfig{"gateway": c}}
	}

	ctx := context.Background()
	cfg := gateway(true)
	detected := cli.DetectProviders(ctx, ProviderSpecsFromConfig(cfg))
	if len(detected) != 1 || !detected[0].Available {
		t.Fatalf("detection must probe /models with the headers: %+v", detected)
	}
	active, _, _ := Select(detected, map[string]bool{"gateway": true}, cfg, "", time.Now().UTC())
	if len(active) != 1 {
		t.Fatalf("gateway should be selected, got %+v", active)
	}
	if r := cli.ProbeAll(ctx, active, 2*time.Second, false); !r[0].IsReady() {
		t.Fatalf("light pre-flight must send the headers: %s (%v)", r[0].Status, r[0].Err)
	}
	out, _, err := cli.NewInvoker(active[0]).RunPrompt(ctx, "Reply OK")
	if err != nil || out != "OK" {
		t.Fatalf("the chat call must send the headers: out=%q err=%v", out, err)
	}

	// Negative control: the same endpoint without the headers is refused,
	// so the passes above prove the headers arrived, not a lax server.
	if bare := cli.DetectProviders(ctx, ProviderSpecsFromConfig(gateway(false))); bare[0].Available {
		t.Error("the gated endpoint must be unavailable without the headers")
	}
}
