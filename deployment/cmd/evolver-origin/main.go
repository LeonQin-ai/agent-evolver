package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"agent-evolver/deployment"
)

type runtimeOrigin struct {
	backend       *url.URL
	health        *url.URL
	shutdown      *url.URL
	backendAuth   string
	probeAuth     string
	artifact      string
	executableSHA string
	build         *deployment.BuildAttestation
	alive         func() bool
	client        *http.Client
}

func (o runtimeOrigin) handler(transport *http.Transport) http.Handler {
	reverse := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(o.backend)
			p.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "origin runtime unavailable", http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := path.Clean(r.URL.Path)
		if o.shutdown != nil && clean == o.shutdown.Path {
			http.NotFound(w, r)
			return
		}
		if clean == "/ready" {
			o.readiness(w, r)
			return
		}
		if !o.alive() {
			http.Error(w, "origin runtime is stopped", http.StatusServiceUnavailable)
			return
		}
		reverse.ServeHTTP(w, r)
	})
}

func (o runtimeOrigin) readiness(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "unsupported method", http.StatusMethodNotAllowed)
		return
	}
	if o.probeAuth != "" {
		expected := sha256.Sum256([]byte("Bearer " + o.probeAuth))
		supplied := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(expected[:], supplied[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "readiness authorization required", http.StatusUnauthorized)
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	if !o.alive() || !o.requestOK(r.Context(), http.MethodGet, o.health) || !o.alive() {
		http.Error(w, "origin runtime is not ready", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	result := map[string]any{"ready": true, "artifact_sha256": o.artifact, "executable_sha256": o.executableSHA}
	if o.build != nil {
		result["build_attestation"] = o.build
	}
	_ = json.NewEncoder(w).Encode(result)
}

func (o runtimeOrigin) requestOK(ctx context.Context, method string, endpoint *url.URL) bool {
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), nil)
	if err != nil {
		return false
	}
	if o.backendAuth != "" {
		req.Header.Set("Authorization", "Bearer "+o.backendAuth)
	}
	res, err := o.client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode >= 200 && res.StatusCode < 300
}

func checkBackendPort(addr string) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("backend address must be free before launching the origin: %w", err)
	}
	return listener.Close()
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := readConfig(os.Getenv("EVOLVER_ORIGIN_CONFIG"))
	if err == nil {
		err = run(ctx, cfg, os.Getenv("EVOLVER_ORIGIN_PROBE_TOKEN"), os.Getenv("EVOLVER_ORIGIN_BACKEND_HEALTH_TOKEN"))
	}
	if err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, cfg config, probeAuth, backendAuth string) error {
	backend, health, shutdown, err := cfg.backendSettings()
	if err != nil {
		return err
	}
	if shutdown != nil && backendAuth == "" {
		return errors.New("a private backend token is required for an HTTP shutdown endpoint")
	}
	build, err := cfg.verifyBuildAttestation(os.Getenv("EVOLVER_ORIGIN_BUILD_PUBLIC_KEY"))
	if err != nil {
		return err
	}
	cfg.Executable, err = filepath.Abs(cfg.Executable)
	if err != nil {
		return err
	}
	env, err := childEnvironment(cfg)
	if err != nil {
		return err
	}
	staged, cleanup, err := verifiedCopy(cfg.Executable, cfg.ExecutableSHA256)
	if err != nil {
		return err
	}
	defer cleanup()
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := checkBackendPort(backend.Host); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	c, err := startChild(staged, cfg, env)
	if err != nil {
		return err
	}
	var serving atomic.Bool
	serving.Store(true)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 30 * time.Second
	defer transport.CloseIdleConnections()
	origin := runtimeOrigin{
		backend: backend, health: health, shutdown: shutdown, backendAuth: backendAuth, probeAuth: probeAuth,
		artifact: cfg.SourceArtifactSHA256, executableSHA: cfg.ExecutableSHA256,
		build: build,
		alive: func() bool { return serving.Load() && c.alive() },
		client: &http.Client{
			Transport: transport, Timeout: 2 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	server := &http.Server{
		Handler: origin.handler(transport), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	var problem error
	select {
	case problem = <-served:
	case <-c.done:
		problem = errors.New("origin runtime exited")
		if c.err != nil {
			problem = errors.Join(problem, c.err)
		}
	case <-ctx.Done():
	}
	serving.Store(false)
	drain, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutdownErr := server.Shutdown(drain)
	if shutdownErr != nil {
		_ = server.Close()
	}
	var byHTTP bool
	if shutdown != nil && c.alive() {
		byHTTP = origin.requestOK(context.Background(), http.MethodPost, shutdown)
	}
	return errors.Join(problem, shutdownErr, c.stop(byHTTP, 8*time.Second))
}
