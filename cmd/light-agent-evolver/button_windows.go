package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Keep a new installation inactive until the operator explicitly confirms.
// Never override externally managed credentials or opt-outs.
func armRetryButton(env []string) ([]string, *localRetry, error) {
	for _, k := range []string{"EVOLVER_RELEASE_SEED", "EVOLVER_AUTO_LOCAL_RETRY", "EVOLVER_RELEASE_TOKEN", "EVOLVER_EVIDENCE_TOKEN"} {
		if _, ok := os.LookupEnv(k); ok {
			return env, nil, nil
		}
	}
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		return nil, nil, err
	}
	r := &localRetry{operator: rand.Text() + rand.Text(), evidence: rand.Text() + rand.Text(), pending: seed}
	return append(env, "EVOLVER_AUTO_LOCAL_RETRY=0", "EVOLVER_RELEASE_SEED="+base64.StdEncoding.EncodeToString(seed), "EVOLVER_RELEASE_TOKEN="+r.operator, "EVOLVER_EVIDENCE_TOKEN="+r.evidence), r, nil
}

func (r *localRetry) persist(dir string) error {
	if r.pending == nil {
		return nil
	}
	encrypted, err := protectKey(r.pending, true)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".retry-key-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(encrypted)
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Link(tmp.Name(), filepath.Join(dir, "retry-signing-key.dpapi")); err != nil {
		return err
	}
	clear(r.pending)
	r.pending = nil
	return nil
}

// The shell and launcher communicate over inherited anonymous pipes. No
// browser-facing HTTP endpoint can authorize the operator's release.
func runWithRetryButton(desktop *exec.Cmd, r *localRetry, dir string) error {
	requests, err := desktop.StdoutPipe()
	if err != nil {
		return err
	}
	replies, err := desktop.StdinPipe()
	if err != nil {
		return err
	}
	desktop.Env = append(desktop.Env, "LIGHT_AGENT_RETRY_BUTTON=1")
	if err = desktop.Start(); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		var b [1]byte
		for {
			if _, err := io.ReadFull(requests, b[:]); err != nil {
				return
			}
			if b[0] != 'V' {
				continue
			}
			call, cancel := context.WithTimeout(ctx, 90*time.Second)
			err := r.verify(call, "http://"+evolverAddress, dir)
			cancel()
			status := byte('S')
			if errors.Is(err, errRetryHistory) {
				status = 'H'
			} else if err != nil {
				status = 'F'
			}
			if _, err = replies.Write([]byte{status}); err != nil {
				return
			}
		}
	}()
	err = desktop.Wait()
	stop()
	<-done
	return err
}
