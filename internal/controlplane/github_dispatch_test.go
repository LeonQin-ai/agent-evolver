package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

type githubTestTransport func(*http.Request) (*http.Response, error)

func (transport githubTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestGitHubReleaseDispatch(t *testing.T) {
	const (
		token      = "github_pat_test_token_kept_out_of_errors"
		repository = "test-owner/test-repository"
		path       = "/repos/" + repository + "/actions/workflows/evolved-release.yml/dispatches"
	)
	sourceID := strings.Repeat("c", 64)
	var response atomic.Int32
	var calls atomic.Int32
	stub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.URL.Path != path || req.Method != http.MethodPost {
			t.Errorf("unexpected dispatch request %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Header.Get("Authorization") != "Bearer "+token || req.Header.Get("X-GitHub-Api-Version") != "2022-11-28" ||
			req.Header.Get("Content-Type") != "application/json" || req.Header.Get("Accept") != "application/vnd.github+json" {
			t.Error("incorrect GitHub dispatch headers")
		}
		var body struct {
			Ref              string            `json:"ref"`
			Inputs           map[string]string `json:"inputs"`
			ReturnRunDetails *bool             `json:"return_run_details"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Ref != "main" || len(body.Inputs) != 2 ||
			body.Inputs["source_id"] != sourceID || body.Inputs["publish"] != "true" || body.ReturnRunDetails == nil || *body.ReturnRunDetails {
			t.Error("incorrect GitHub dispatch body")
		}
		status := int(response.Load())
		if status == http.StatusTemporaryRedirect {
			w.Header().Set("Location", "https://api.github.com/unexpected")
		}
		w.WriteHeader(status)
		if status != http.StatusNoContent {
			_, _ = w.Write([]byte("upstream response " + token))
		}
	}))
	defer stub.Close()
	target, err := url.Parse(stub.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := githubTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.URL.Host != "api.github.com" || req.URL.RawQuery != "" {
			t.Errorf("invalid GitHub destination %s", req.URL)
		}
		local := req.Clone(req.Context())
		local.URL.Scheme, local.URL.Host = target.Scheme, target.Host
		return stub.Client().Transport.RoundTrip(local)
	})
	for _, status := range []int{http.StatusNoContent, http.StatusForbidden, http.StatusTemporaryRedirect, http.StatusOK} {
		before := calls.Load()
		response.Store(int32(status))
		err := sendGitHubReleaseDispatch(t.Context(), transport, repository, token, sourceID)
		if status == http.StatusNoContent {
			if err != nil {
				t.Fatal(err)
			}
		} else if err == nil || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "upstream response") {
			t.Errorf("unexpected result for HTTP %d", status)
		}
		if calls.Load() != before+1 {
			t.Errorf("dispatch issued %d requests for HTTP %d", calls.Load()-before, status)
		}
	}
	offline := githubTestTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.Join(context.DeadlineExceeded, errors.New(token))
	})
	if err := sendGitHubReleaseDispatch(t.Context(), offline, repository, token, sourceID); err == nil ||
		err.Error() != "GitHub workflow dispatch timed out" {
		t.Error("transport timeout did not return a sanitized diagnostic")
	}
}

func TestGitHubReleaseDispatchConfiguration(t *testing.T) {
	t.Setenv(githubReleaseRepositoryEnv, "")
	t.Setenv(githubReleaseTokenEnv, "")
	if dispatched, err := dispatchGitHubRelease(t.Context(), strings.Repeat("c", 64)); err != nil || dispatched {
		t.Fatalf("unconfigured dispatch = %t, %v", dispatched, err)
	}
	check := githubTestTransport(func(*http.Request) (*http.Response, error) {
		t.Error("invalid dispatch configuration reached the network")
		return nil, errors.New("invalid test request")
	})
	for _, input := range []struct{ repository, token, id string }{
		{"", "valid-token", strings.Repeat("c", 64)},
		{"owner/repository", "", strings.Repeat("c", 64)},
		{"owner/..", "valid-token", strings.Repeat("c", 64)},
		{"owner/repo%2F..", "valid-token", strings.Repeat("c", 64)},
		{"https://example.org/owner/repo", "valid-token", strings.Repeat("c", 64)},
		{"owner/repository", "token\r\n", strings.Repeat("c", 64)},
		{"owner/repository", "valid-token", "malformed"},
	} {
		if err := sendGitHubReleaseDispatch(t.Context(), check, input.repository, input.token, input.id); err == nil {
			t.Error("accepted invalid dispatch configuration")
		}
	}
}
