package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

func verifiedCopy(source, expected string) (string, func(), error) {
	info, err := os.Lstat(source)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, errors.New("origin executable must be a regular file")
	}
	input, err := os.Open(source)
	if err != nil {
		return "", nil, err
	}
	defer input.Close()

	dir, err := os.MkdirTemp("", "evolver-origin-")
	if err != nil {
		return "", nil, err
	}
	staged := filepath.Join(dir, filepath.Base(source))
	cleanup := func() {
		_ = os.Chmod(staged, 0700)
		_ = os.RemoveAll(dir)
	}
	target, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	digest := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(target, digest), input)
	if err := errors.Join(copyErr, target.Close()); err != nil {
		cleanup()
		return "", nil, err
	}
	if hex.EncodeToString(digest.Sum(nil)) != expected {
		cleanup()
		return "", nil, errors.New("origin executable SHA-256 mismatch")
	}
	if err := os.Chmod(staged, 0500); err != nil {
		cleanup()
		return "", nil, err
	}
	return staged, cleanup, nil
}

type child struct {
	process *os.Process
	done    chan struct{}
	err     error
}

func startChild(binary string, cfg config, env []string) (*child, error) {
	cmd := exec.Command(binary, cfg.Args...)
	cmd.Dir = cfg.WorkingDirectory
	if cmd.Dir == "" {
		cmd.Dir = filepath.Dir(cfg.Executable)
	}
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	configureGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &child{process: cmd.Process, done: make(chan struct{})}
	go func() {
		c.err = cmd.Wait()
		close(c.done)
	}()
	return c, nil
}

func (c *child) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *child) stop(byHTTP bool, grace time.Duration) error {
	if !c.alive() {
		return nil
	}
	if byHTTP || terminateGroup(c.process) == nil {
		wait := time.NewTimer(grace)
		defer wait.Stop()
		select {
		case <-c.done:
			return nil
		case <-wait.C:
		}
	}
	if !c.alive() {
		return nil
	}
	if err := killGroup(c.process); err != nil && !errors.Is(err, os.ErrProcessDone) {
		if c.alive() {
			return err
		}
	}
	select {
	case <-c.done:
		return nil
	case <-time.After(2 * time.Second):
		return errors.New("origin process did not stop")
	}
}
