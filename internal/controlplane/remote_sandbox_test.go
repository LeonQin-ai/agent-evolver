package controlplane

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemoteSandbox(t *testing.T) {
	token := strings.Repeat("s", 32)
	const capsule = "known test archive"
	input := filepath.Join(t.TempDir(), "source.tar")
	if err := os.WriteFile(input, []byte(capsule), 0600); err != nil {
		t.Fatal(err)
	}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != capsule || r.ContentLength != int64(len(capsule)) ||
			r.Method != http.MethodPost || r.URL.Path != "/v1/sandbox/run" ||
			r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Content-Type") != "application/x-tar" {
			http.Error(w, "invalid upload", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"passed","exit_code":0,"output":"guest stdout","output_truncated":false}`)
	}))
	defer gateway.Close()
	t.Setenv("EVOLVER_SANDBOX_TOKEN", token)
	vm, err := (trialConfig{SandboxURL: gateway.URL}).measure(context.Background(), input)
	if err != nil || vm.Status != "passed" || vm.Output != "guest stdout" {
		t.Fatalf("unexpected sandbox response: %+v, %v", vm, err)
	}
	if _, err := remoteSandbox(context.Background(), "http://sandbox.example.org", token, input); err == nil {
		t.Fatal("unencrypted remote gateway accepted")
	}
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, gateway.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	if _, err := remoteSandbox(context.Background(), redirect.URL, token, input); err == nil {
		t.Fatal("redirected archive submission accepted")
	}
}
