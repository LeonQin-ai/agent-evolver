package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"errors"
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

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dsn := os.Getenv("EVOLVER_PROVIDER_DATABASE_URL")
	if dsn == "" {
		return errors.New("EVOLVER_PROVIDER_DATABASE_URL is required")
	}
	rawKey, err := base64.StdEncoding.DecodeString(os.Getenv("EVOLVER_PROVIDER_RELEASE_PUBLIC_KEY"))
	if err != nil || len(rawKey) != ed25519.PublicKeySize {
		return errors.New("EVOLVER_PROVIDER_RELEASE_PUBLIC_KEY requires a base64 Ed25519 public key")
	}
	verify, err := deployment.NewRegistryVerifier(os.Getenv("EVOLVER_PROVIDER_REGISTRY_URL"), os.Getenv("EVOLVER_PROVIDER_REGISTRY_TOKEN"), rawKey)
	if err != nil {
		return err
	}
	driver, err := deployment.NewHTTPDriver(os.Getenv("EVOLVER_PROVIDER_DRIVER_URL"), os.Getenv("EVOLVER_PROVIDER_DRIVER_TOKEN"))
	if err != nil {
		return err
	}
	addr := os.Getenv("EVOLVER_PROVIDER_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:8092"
	}
	cert, privateKey := os.Getenv("EVOLVER_PROVIDER_TLS_CERT"), os.Getenv("EVOLVER_PROVIDER_TLS_KEY")
	if (cert == "") != (privateKey == "") {
		return errors.New("provider requires both TLS certificate and key")
	}
	if cert == "" {
		host, _, err := net.SplitHostPort(addr)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return errors.New("provider without TLS requires a loopback IP listen address")
		}
	}
	boot, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	pool, err := pgxpool.New(boot, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	provider, err := deployment.NewProvider(pool, os.Getenv("EVOLVER_PLATFORM_TOKEN"), driver, verify)
	if err != nil {
		return err
	}
	if err := provider.Init(boot, os.Getenv("EVOLVER_PROVIDER_INITIAL_STABLE")); err != nil {
		return err
	}

	server := &http.Server{
		Addr: addr, Handler: provider.Handler(),
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       8 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}
	served := make(chan error, 1)
	go func() {
		if cert != "" {
			served <- server.ListenAndServeTLS(cert, privateKey)
		} else {
			served <- server.ListenAndServe()
		}
	}()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}
