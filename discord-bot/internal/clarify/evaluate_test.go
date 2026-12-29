package clarify_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/imdevinc/minions/discord-bot/internal/clarify"
)

// TestOpenAIClientEvaluateOutputBudget verifies that the clarification request has room for an answer.
func TestOpenAIClientEvaluateOutputBudget(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			MaxTokens int             `json:"max_tokens"`
			Reasoning json.RawMessage `json:"reasoning"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode clarification request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.MaxTokens != 1024 || len(request.Reasoning) != 0 {
			t.Errorf("unexpected clarification settings: %+v", request)
		}
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"READY"}}]}`)
	}))
	defer server.Close()

	client := clarify.NewOpenAIClient(server.URL, "test-key", "deepseek/deepseek-v4.1-flash")
	result, err := client.Evaluate(context.Background(), "owner/repo", "Fix the login redirect")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Ready || result.Question != "" {
		t.Errorf("unexpected clarification result: %+v", result)
	}
}
