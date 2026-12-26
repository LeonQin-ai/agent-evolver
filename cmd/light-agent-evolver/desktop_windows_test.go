package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDesktopSelection(t *testing.T) {
	dir := t.TempDir()
	for _, file := range []string{"light-agent.exe", "light-agent-desktop.exe"} {
		if err := os.WriteFile(filepath.Join(dir, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range []string{"3.7.0", "invalid", "2.9.9"} {
		if _, err := sharedDesktop(dir, v); err == nil {
			t.Fatal(v)
		}
	}
	target, err := sharedDesktop(dir, "3.8.1")
	if err != nil || !target.shared || target.address != "127.0.0.1:18300" || target.dir != dir {
		t.Fatal(target, err)
	}
	for _, custom := range []bool{true, false} {
		var args []string
		if !custom {
			args = []string{"--isolated"}
		}
		target, err = resolveDesktop(dir, custom, args)
		if err != nil || target.shared || target.address != bundledAddress {
			t.Fatal(target, err)
		}
	}
}

func TestInstalledRuntime(t *testing.T) {
	if os.Getenv("CHECK_LIGHT_AGENT_INSTALL") != "1" {
		t.Skip("requires installed Windows desktop")
	}
	target, err := resolveDesktop(t.TempDir(), false, nil)
	if err != nil || !target.shared {
		t.Fatal(target, err)
	}
	t.Logf("using %s on %s", target.dir, target.address)
}
