package bench

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mshykov/local-review/internal/cli"
)

// The bench replays the review path, so a provider agent must be benched
// with the same output-format instruction it gets in a real review (and a
// CLI agent gets inside its own Review) — otherwise the treatment and the
// --uplift baseline measure a different prompt from what ships.
func TestRunLiveWithPrompt_ProviderGetsTheReviewFormatInstruction(t *testing.T) {
	var mu sync.Mutex
	var system string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string } `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		for _, m := range req.Messages {
			if m.Role == "system" {
				system = m.Content
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"## Critical Issues\n\nNone."}}]}`))
	}))
	t.Cleanup(srv.Close)

	llm := cli.LLM{Name: "gateway", BaseURL: srv.URL, Model: "m", TimeoutSec: 30}
	if _, _, err := runLiveWithPrompt(context.Background(), Case{ID: "c", Diff: "diff"}, llm, 10*time.Second, "## Pack\n"); err != nil {
		t.Fatalf("runLiveWithPrompt: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(system, "Output format for this review") || !strings.HasPrefix(system, "## Pack\n") {
		t.Errorf("the benched provider's system prompt must be the pack plus the review output format, got %q", system)
	}
}
