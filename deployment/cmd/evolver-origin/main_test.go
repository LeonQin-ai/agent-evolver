package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOriginVerifiesLaunchAndChecksRealHealth(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	t.Setenv("EVOLVER_ORIGIN_TEST_SECRET", "secret set by parent only")
	t.Setenv("EVOLVER_ORIGIN_TEST_ALLOW", "inherited")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	artifact := strings.Repeat("a", 64)
	if _, _, err := verifiedCopy(executable, strings.Repeat("0", 64)); err == nil {
		t.Fatal("expected rejection for a mismatched executable digest")
	}
	addr := func() string {
		t.Helper()
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		resolved := listener.Addr().String()
		if err := listener.Close(); err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	backend, adapter := addr(), addr()
	temp := t.TempDir()
	marker := filepath.Join(temp, "ready")
	cleanupMarker := filepath.Join(temp, "stopped")
	cfg := config{
		Executable: executable, ExecutableSHA256: digest, SourceArtifactSHA256: artifact,
		Args: []string{"-test.run=^TestOriginHelperProcess$"}, Listen: adapter,
		BackendURL: "http://" + backend, BackendHealthPath: "/health", BackendShutdownPath: "/private/stop",
		Environment: map[string]string{
			"EVOLVER_ORIGIN_TEST_HELPER":        "1",
			"EVOLVER_ORIGIN_TEST_ADDR":          backend,
			"EVOLVER_ORIGIN_TEST_READY_PATH":    marker,
			"EVOLVER_ORIGIN_TEST_STOP_PATH":     cleanupMarker,
			"EVOLVER_ORIGIN_TEST_BACKEND_TOKEN": "private-backend",
		},
		InheritEnvironment: []string{"EVOLVER_ORIGIN_TEST_ALLOW"},
	}
	exited := make(chan error, 1)
	go func() { exited <- run(ctx, cfg, "ingress-token", "private-backend") }()
	client := &http.Client{Timeout: 2 * time.Second}
	get := func(route, token string) (int, string, error) {
		req, err := http.NewRequest(http.MethodGet, "http://"+adapter+route, nil)
		if err != nil {
			return 0, "", err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		return res.StatusCode, string(body), err
	}
	wait := func(route, token string, want int) string {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case err := <-exited:
				t.Fatalf("origin exited before readiness: %v", err)
			default:
			}
			status, body, err := get(route, token)
			if err == nil && status == want {
				return body
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("wanted HTTP %d from %s", want, route)
		return ""
	}
	wait("/ready", "", http.StatusUnauthorized)
	if got := wait("/application", "", http.StatusOK); got != "inherited\n" {
		t.Fatalf("application response should include only the allowlisted value, got %q", got)
	}
	wait("/ready", "ingress-token", http.StatusServiceUnavailable)
	if err := os.WriteFile(marker, []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	ready := wait("/ready", "ingress-token", http.StatusOK)
	var proof map[string]any
	if err := json.Unmarshal([]byte(ready), &proof); err != nil ||
		proof["artifact_sha256"] != artifact || proof["executable_sha256"] != digest {
		t.Fatalf("unexpected proof %s: %v", ready, err)
	}
	wait("/private/stop", "private-backend", http.StatusNotFound)
	stop()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(12 * time.Second):
		t.Fatal("origin daemon did not shut down")
	}
	if _, err := os.Stat(cleanupMarker); err != nil {
		t.Fatalf("backend did not finish graceful shutdown: %v", err)
	}
}

func TestOriginHelperProcess(t *testing.T) {
	if os.Getenv("EVOLVER_ORIGIN_TEST_HELPER") != "1" {
		return
	}
	authenticate := func(r *http.Request) bool {
		return r.Header.Get("Authorization") == "Bearer "+os.Getenv("EVOLVER_ORIGIN_TEST_BACKEND_TOKEN")
	}
	mux := http.NewServeMux()
	server := &http.Server{Addr: os.Getenv("EVOLVER_ORIGIN_TEST_ADDR"), Handler: mux}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if !authenticate(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if _, err := os.Stat(os.Getenv("EVOLVER_ORIGIN_TEST_READY_PATH")); err != nil {
			http.Redirect(w, r, "/application", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /application", func(w http.ResponseWriter, _ *http.Request) {
		if _, present := os.LookupEnv("EVOLVER_ORIGIN_TEST_SECRET"); present {
			http.Error(w, "unexpected inherited variable", http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintln(w, os.Getenv("EVOLVER_ORIGIN_TEST_ALLOW"))
	})
	stopped := make(chan error, 1)
	mux.HandleFunc("POST /private/stop", func(w http.ResponseWriter, r *http.Request) {
		if !authenticate(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			stopped <- server.Shutdown(ctx)
		}()
	})
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("EVOLVER_ORIGIN_TEST_STOP_PATH"), []byte("stopped"), 0600); err != nil {
		t.Fatal(err)
	}
}
