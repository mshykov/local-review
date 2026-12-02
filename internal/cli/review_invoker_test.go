package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// chatMessage is one entry of a captured chat-completions request.
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// capturingEndpoint answers every chat call with a canned review and
// records the messages of the last request.
func capturingEndpoint(t *testing.T) (*httptest.Server, func() []chatMessage) {
	t.Helper()
	var mu sync.Mutex
	var last []chatMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []chatMessage `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		last = req.Messages
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"## Critical Issues\n\nNone."}}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []chatMessage {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
}

// On the review path a provider agent must get the same system prompt a
// CLI agent builds for itself: the pack plus the markdown / severity-
// heading output format the merger and the exit gate read. Before this,
// the pack went out bare and a provider was never asked for
// "## Critical Issues" / "## Major Issues" sections.
func TestNewReviewInvoker_ProviderReviewCarriesTheFormatInstruction(t *testing.T) {
	srv, last := capturingEndpoint(t)
	inv := NewReviewInvoker(LLM{Name: "gateway", BaseURL: srv.URL, Model: "m"})
	if _, _, err := inv.Review(context.Background(), "## Pack\nLook for bugs.\n", "the diff"); err != nil {
		t.Fatalf("Review: %v", err)
	}
	msgs := last()
	if len(msgs) != 2 || msgs[0].Role != "system" || msgs[1].Role != "user" {
		t.Fatalf("want [system user] messages, got %+v", msgs)
	}
	if want := buildReviewPrompt("## Pack\nLook for bugs.\n"); msgs[0].Content != want {
		t.Errorf("system message must be exactly buildReviewPrompt(pack):\ngot  %q\nwant %q", msgs[0].Content, want)
	}
	if msgs[1].Content != "the diff" {
		t.Errorf("user message must be the diff unchanged, got %q", msgs[1].Content)
	}
}

// RunPrompt (the merge step, readiness probes) carries its own complete
// prompt and must not be touched.
func TestNewReviewInvoker_RunPromptUntouched(t *testing.T) {
	srv, last := capturingEndpoint(t)
	inv := NewReviewInvoker(LLM{Name: "gateway", BaseURL: srv.URL, Model: "m"})
	if _, _, err := inv.RunPrompt(context.Background(), "merge these reviews"); err != nil {
		t.Fatalf("RunPrompt: %v", err)
	}
	if msgs := last(); len(msgs) != 1 || msgs[0].Role != "user" || msgs[0].Content != "merge these reviews" {
		t.Errorf("RunPrompt must send the prompt as the only user message, got %+v", msgs)
	}
}

// Audit keeps NewInvoker: its packs prescribe their own "[severity]
// path:line" format, so a provider's audit pack must go out bare, exactly
// as before.
func TestNewInvoker_ProviderReviewStillSendsThePackBare(t *testing.T) {
	srv, last := capturingEndpoint(t)
	inv := NewInvoker(LLM{Name: "gateway", BaseURL: srv.URL, Model: "m"})
	if _, _, err := inv.Review(context.Background(), "## Audit pack\n[severity] path:line\n", "the chunk"); err != nil {
		t.Fatalf("Review: %v", err)
	}
	msgs := last()
	if len(msgs) != 2 || msgs[0].Content != "## Audit pack\n[severity] path:line\n" {
		t.Errorf("the audit path must send the pack unchanged, got %+v", msgs)
	}
	if strings.Contains(msgs[0].Content, "Output format for this review") {
		t.Error("the review output-format instruction must not reach the audit path")
	}
}

// CLI agents already append the instruction inside their own Review, so
// NewReviewInvoker returns them unwrapped (a second copy would repeat it).
func TestNewReviewInvoker_CLIAgentsUnwrapped(t *testing.T) {
	if _, ok := NewReviewInvoker(LLM{Name: "claude", Path: "/x/claude"}).(*ClaudeInvoker); !ok {
		t.Error("a CLI agent must come back as its own invoker type, unwrapped")
	}
	if inv := NewReviewInvoker(LLM{Name: "not-a-cli"}); inv != nil {
		t.Errorf("an unknown CLI name must still yield nil, got %T", inv)
	}
}
