package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestLocalRecovery(t *testing.T) {
	dir := t.TempDir()
	if err := measurePair(dir); err != nil {
		t.Fatal(err)
	}
	env, r, err := prepareRetry(dir, false, nil)
	if r != nil || err != nil || len(env) != 0 {
		t.Fatal("unexpected opt-in")
	}
	env, r, err = prepareRetry(dir, true, nil)
	if err != nil || r == nil || r.operator == r.evidence {
		t.Fatal("provision", err)
	}
	next, n, err := prepareRetry(dir, false, nil)
	if err != nil || n == nil || env[1] != next[1] || r.operator == n.operator {
		t.Fatal("credential lifecycle", err)
	}
	if strings.Contains(strings.Join(next, ","), r.evidence) {
		t.Fatal("reused evidence token")
	}
}
func TestReleaseRoundTrip(t *testing.T) {
	dsn, exe := os.Getenv("EVOLVER_TEST_DATABASE_URL"), os.Getenv("CHECK_RETRY_DAEMON")
	if dsn == "" || exe == "" {
		t.Skip("requires disposable database and built daemon")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	dir := t.TempDir()
	env, r, err := prepareRetry(dir, true, managedEnv(os.Environ(), "EVOLVER_", "LIGHT_AGENT_", "DATABASE_URL", "EVOLUTION_"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(env, "DATABASE_URL="+dsn, "EVOLVER_LISTEN="+addr, "EVOLUTION_DAILY_AT=23:59")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	origin := "http://" + addr
	if err = waitHealthy(origin + "/health"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := r.verify(ctx, origin, dir); err != nil {
		t.Fatal(err)
	}
	if err := r.verify(ctx, origin, dir); err == nil {
		t.Fatal("unexpected second activation")
	}
	fmt.Println("verified measured pairs, activation and repeat protection")
}
