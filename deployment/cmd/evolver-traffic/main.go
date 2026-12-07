package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"agent-evolver/deployment"
	"github.com/jackc/pgx/v5/pgxpool"
)

type routes struct {
	InitialStable string                              `json:"initial_stable"`
	Releases      map[string]deployment.StagedRelease `json:"releases"`
}

func readRoutes(path string) (routes, error) {
	var out routes
	file, err := os.Open(path)
	if err != nil {
		return out, err
	}
	defer file.Close()
	const maxSize = 1 << 20
	data, err := io.ReadAll(io.LimitReader(file, maxSize+1))
	if err != nil || len(data) > maxSize {
		return out, errors.New("traffic configuration exceeds read limit")
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, err
	}
	return out, nil
}

func env(key, fallback string) string {
	value := os.Getenv(key)
	if value != "" {
		return value
	}
	return fallback
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && net.ParseIP(host).IsLoopback()
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dsn := os.Getenv("EVOLVER_TRAFFIC_DATABASE_URL")
	if dsn == "" {
		return errors.New("EVOLVER_TRAFFIC_DATABASE_URL is required")
	}
	config, err := readRoutes(os.Getenv("EVOLVER_TRAFFIC_ROUTES"))
	if err != nil {
		return err
	}
	seed, err := base64.StdEncoding.DecodeString(os.Getenv("EVOLVER_TRAFFIC_STICKY_SEED"))
	if err != nil || len(seed) < 32 {
		return errors.New("EVOLVER_TRAFFIC_STICKY_SEED requires at least 32 base64-encoded bytes")
	}
	var buildKey ed25519.PublicKey
	if encoded := os.Getenv("EVOLVER_TRAFFIC_BUILD_PUBLIC_KEY"); encoded != "" {
		buildKey, err = base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || len(buildKey) != ed25519.PublicKeySize {
			return errors.New("EVOLVER_TRAFFIC_BUILD_PUBLIC_KEY requires a Base64 Ed25519 public key")
		}
	}
	controlAddr := env("EVOLVER_TRAFFIC_CONTROL_LISTEN", "127.0.0.1:8093")
	if !loopback(controlAddr) {
		return errors.New("traffic control listener must use a loopback IP")
	}
	publicAddr := env("EVOLVER_TRAFFIC_LISTEN", "127.0.0.1:8094")
	cert, key := os.Getenv("EVOLVER_TRAFFIC_TLS_CERT"), os.Getenv("EVOLVER_TRAFFIC_TLS_KEY")
	if (cert == "") != (key == "") || (cert == "" && !loopback(publicAddr)) {
		return errors.New("traffic listener requires TLS certificate and key unless bound to a loopback IP")
	}
	boot, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	pool, err := pgxpool.New(boot, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	traffic, err := deployment.NewTrafficWithBuildKey(pool, os.Getenv("EVOLVER_PROVIDER_DRIVER_TOKEN"), os.Getenv("EVOLVER_TRAFFIC_PROBE_TOKEN"), seed, config.Releases, buildKey)
	if err != nil {
		return err
	}
	if err := traffic.Init(boot, config.InitialStable); err != nil {
		return err
	}
	probesDone := make(chan struct{})
	go func() {
		defer close(probesDone)
		traffic.RunProbes(ctx)
	}()
	control := &http.Server{
		Addr: controlAddr, Handler: traffic.ControlHandler(), ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 8 * time.Second, WriteTimeout: 8 * time.Second, IdleTimeout: 30 * time.Second,
	}
	public := &http.Server{
		Addr: publicAddr, Handler: traffic.PublicHandler(), ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout: 2 * time.Minute, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}
	failed := make(chan error, 2)
	go func() { failed <- control.ListenAndServe() }()
	go func() {
		if cert != "" {
			failed <- public.ListenAndServeTLS(cert, key)
		} else {
			failed <- public.ListenAndServe()
		}
	}()
	var serveErr error
	select {
	case serveErr = <-failed:
		stop()
	case <-ctx.Done():
	}
	shutdown, finish := context.WithTimeout(context.Background(), 5*time.Second)
	defer finish()
	for _, server := range []*http.Server{control, public} {
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			serveErr = errors.Join(serveErr, err)
		}
	}
	<-probesDone
	return serveErr
}
