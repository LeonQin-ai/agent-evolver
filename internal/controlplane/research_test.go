package controlplane

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestResearchProviderEndpoints(t *testing.T) {
	for _, test := range []struct {
		protocol string
		endpoint string
		valid    bool
	}{
		{"", "https://example.com/research", true},
		{"custom", "https://example.com/research", true},
		{"openai", "https://api.deepseek.com/chat/completions", true},
		{"openai", "http://127.0.0.1:1234/v1/chat/completions", true},
		{"openai", "http://example.com/v1/chat/completions", false},
		{"openai", "https://example.com/v1", false},
		{"openai", "https://example.com/v1/chat/completions?key=no", false},
		{"openai", "https://user:password@example.com/chat/completions", false},
		{"other", "https://example.com/research", false},
	} {
		cfg := researchConfig{Endpoint: test.endpoint, Protocol: test.protocol, Model: "deepseek-flash"}
		if err := cfg.validate(); (err == nil) != test.valid {
			t.Errorf("%s %s validation: %v", test.protocol, test.endpoint, err)
		}
	}
}

func TestOpenAIResearchChatContent(t *testing.T) {
	const good = `{"finish_reason":"stop","message":{"role":"assistant","content":"{}","reasoning_content":"ignored","tool_calls":null}}`
	for _, test := range []struct {
		name string
		body string
		ok   bool
	}{
		{"chat completion", `{"id":"chat-1","choices":[` + good + `]}`, true},
		{"multiple choices", `{"choices":[` + good + `,` + good + `]}`, false},
		{"truncated", `{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"{}"}}]}`, false},
		{"empty", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":" "}}]}`, false},
		{"tool", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{}","tool_calls":[{}]}}]}`, false},
		{"server tool", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{}","server_tool_calls":[{}]}}]}`, false},
		{"function", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{}","function_call":{}}}]}`, false},
		{"refusal", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{}","refusal":"rejected"}}]}`, false},
		{"provider error", `{"error":{"message":"fixture-provider-secret"},"choices":[` + good + `]}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := researchChatContent([]byte(test.body))
			if test.ok && (err != nil || string(body) != "{}") {
				t.Fatalf("expected assistant content, found %q (%v)", body, err)
			}
			if !test.ok && (err == nil || strings.Contains(err.Error(), "fixture-provider-secret")) {
				t.Fatalf("invalid response was accepted or exposed provider details: %v", err)
			}
		})
	}
}

func TestOpenAIResearchPlanKeepsPinnedInputs(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	ctx := t.Context()
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo, "-c", "core.autocrlf=false",
			"-c", "user.name=Research Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
		cmd.Env = restrictedEnvironment()
		data, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git: %v %s", err, data)
		}
		return strings.TrimSpace(string(data))
	}
	const source = "int queue_size(void) { return 1; }\n"
	const updated = "int queue_size(void) { return 2; }\n"
	const filename = "queue.c"
	const objective = "Measure the configured queue size"
	const fixtureToken = "fixture-provider-secret"
	if err := os.WriteFile(filepath.Join(repo, filename), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	git("init", "--quiet")
	git("add", filename)
	git("commit", "--quiet", "-m", "Pinned source")
	commit := git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, filename), []byte("uncommitted change"), 0600); err != nil {
		t.Fatal(err)
	}
	var mode atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/v1/chat/completions" ||
			req.Header.Get("Authorization") != "Bearer "+fixtureToken {
			http.Error(w, "wrong request", http.StatusBadRequest)
			return
		}
		data, err := io.ReadAll(req.Body)
		var request researchChatRequest
		if err != nil || strictJSON(data, &request) != nil || request.Model != "deepseek-flash" ||
			request.Messages[0].Role != "system" || !strings.Contains(request.Messages[0].Content, "JSON object") ||
			request.Messages[1].Role != "user" || request.ResponseFormat.Type != "json_object" ||
			strings.Contains(string(data), fixtureToken) {
			http.Error(w, "wrong Chat Completions envelope", http.StatusBadRequest)
			return
		}
		var input researchRequest
		if err := strictJSON([]byte(request.Messages[1].Content), &input); err != nil || input.Commit != commit ||
			input.Objective != objective || len(input.EditableFiles) != 1 || input.EditableFiles[0] !=
			(researchSource{filename, sourceDigest([]byte(source)), source}) || input.Repository == nil ||
			input.Repository.Commit != commit || !strings.HasPrefix(request.Messages[0].Content, input.Instructions) {
			http.Error(w, "wrong pinned research context", http.StatusBadRequest)
			return
		}
		if mode.Load() == 2 {
			http.Error(w, fixtureToken, http.StatusUnauthorized)
			return
		}
		plan := researchPlan{Schema: 1, Commit: commit, Objective: objective, References: input.ReferencePins,
			Alternatives: []sourceProposal{{ID: "queue", Rationale: "Bounded queue example",
				Edits: []sourceEdit{{Path: filename, BaseSHA256: input.EditableFiles[0].SHA256, Content: updated}}}}}
		if mode.Load() == 1 {
			plan.Alternatives[0].Edits[0].Path = fixtureToken + ".go"
		}
		content, err := json.Marshal(plan)
		if err != nil {
			http.Error(w, "fixture error", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{
			map[string]any{"finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": string(content)}},
		}})
	}))
	defer server.Close()
	planner := researchConfig{Endpoint: server.URL + "/v1/chat/completions", Protocol: "openai", Model: "deepseek-flash"}
	cfg := trialConfig{GitRepository: repo, EditablePaths: []string{filename}}
	plan, err := planner.plan(ctx, cfg, objective, fixtureToken)
	if err != nil || plan.Commit != commit || len(plan.Alternatives) != 1 || plan.Alternatives[0].Edits[0].Content != updated {
		t.Fatalf("native plan did not validate: %+v (%v)", plan, err)
	}
	for _, scenario := range []struct {
		mode int32
		want string
	}{{1, "failed local validation"}, {2, "HTTP 401"}} {
		mode.Store(scenario.mode)
		if _, err := planner.plan(ctx, cfg, objective, fixtureToken); err == nil ||
			!strings.Contains(err.Error(), scenario.want) || strings.Contains(err.Error(), fixtureToken) {
			t.Fatalf("unsafe error for mode %d: %v", scenario.mode, err)
		}
	}
}
