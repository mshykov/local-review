package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// DetectProviders runs the HTTP probe per spec and returns one LLM per
// spec with Available set according to the outcome. Pin the basic
// contract: shape preserved, name/baseURL/model carried through,
// reachable → Available=true, unreachable → Available=false.
func TestDetectProviders_ReachableMarksAvailable(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen2.5-coder:7b"}]}`))
	}))
	t.Cleanup(good.Close)

	specs := []ProviderSpec{
		{Name: "qwen", BaseURL: good.URL, Model: "qwen2.5-coder:7b"},
		// 127.0.0.1:1 is reliably refused (no listener) — fast-fail.
		{Name: "unreachable", BaseURL: "http://127.0.0.1:1/v1", Model: "x"},
	}
	got := DetectProviders(context.Background(), specs)
	if len(got) != 2 {
		t.Fatalf("len: want 2, got %d", len(got))
	}

	// Order preserved (parallel detection still slots results by input index).
	if got[0].Name != "qwen" || got[1].Name != "unreachable" {
		t.Errorf("order not preserved: %+v", got)
	}
	if !got[0].Available {
		t.Errorf("reachable endpoint must be Available=true; got %+v", got[0])
	}
	if got[1].Available {
		t.Errorf("unreachable endpoint must be Available=false; got %+v", got[1])
	}

	// BaseURL + Model carried through so cli.NewInvoker can build a
	// provider.Invoker without a second config lookup.
	if got[0].BaseURL != good.URL || got[0].Model != "qwen2.5-coder:7b" {
		t.Errorf("provider fields not carried through: %+v", got[0])
	}
}

func TestDetectProviders_EmptySliceReturnsEmptyNotNil(t *testing.T) {
	got := DetectProviders(context.Background(), nil)
	if got == nil {
		t.Error("DetectProviders(nil) should return empty slice, not nil — callers append without nil-check")
	}
	if len(got) != 0 {
		t.Errorf("len: want 0, got %d", len(got))
	}
}

// DetectProviders must probe WITH the spec's custom headers (a gateway
// that requires one would otherwise be marked unavailable) and carry them
// onto the LLM so NewInvoker's chat calls send them too.
func TestDetectProviders_ProbesWithAndCarriesHeaders(t *testing.T) {
	gated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Example-Header") != "test-value" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	t.Cleanup(gated.Close)

	headers := map[string]string{"X-Example-Header": "test-value"}
	got := DetectProviders(context.Background(), []ProviderSpec{
		{Name: "with-header", BaseURL: gated.URL, Model: "m", Headers: headers},
		{Name: "without-header", BaseURL: gated.URL, Model: "m"},
	})
	if !got[0].Available {
		t.Errorf("probe sent with the required header must mark the provider available: %+v", got[0])
	}
	if got[0].Headers["X-Example-Header"] != "test-value" {
		t.Errorf("headers not carried onto the LLM: %v", got[0].Headers)
	}
	// Negative control: proves the server enforces the header.
	if got[1].Available {
		t.Error("without the required header the gated endpoint must be unavailable")
	}
}

// A spec whose declared headers couldn't be resolved is reported
// unavailable WITHOUT a probe — the probe would go out missing a declared
// header — and keeps its problems for doctor's row.
func TestDetectProviders_HeaderProblemsSkipTheProbe(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	t.Cleanup(srv.Close)

	problems := []string{"$EXAMPLE_KEY (header X-Example-Key) is unset or empty"}
	got := DetectProviders(context.Background(), []ProviderSpec{
		{Name: "gateway", BaseURL: srv.URL, Model: "m", HeaderProblems: problems},
	})
	if got[0].Available {
		t.Error("a provider with header problems must be unavailable")
	}
	if len(got[0].HeaderProblems) != 1 {
		t.Errorf("problems not carried onto the LLM: %+v", got[0])
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("no probe may be sent without the declared header, got %d request(s)", n)
	}
}

// NewInvoker is the backstop for any path that builds an invoker from the
// detected set: a provider with header problems gets none.
func TestNewInvoker_RefusesProviderWithHeaderProblems(t *testing.T) {
	llm := LLM{Name: "gateway", BaseURL: "https://gateway.example.com/v1"}
	if NewInvoker(llm) == nil {
		t.Fatal("precondition: a provider without problems gets an invoker")
	}
	llm.HeaderProblems = []string{"$EXAMPLE_KEY (header X-Example-Key) is unset or empty"}
	if inv := NewInvoker(llm); inv != nil {
		t.Errorf("a provider with header problems must get no invoker, got %T", inv)
	}
}
