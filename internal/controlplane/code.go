package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
)

type codeCandidate struct {
	BaseCommit string   `json:"base_commit"`
	Path       string   `json:"path"`
	Patch      string   `json:"patch"`
	Checks     []string `json:"checks"`
}

func runCodeCommand(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("format-patch", flag.ContinueOnError)
	repo := flags.String("repo", "", "local Light Agent checkout")
	source := flags.String("path", "", "tracked C11 source or header under backend/src or backend/include")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *repo == "" || *source == "" || flags.NArg() != 0 {
		return errors.New("usage: agent-evolver format-patch -repo PATH -path backend/src/FILE.c")
	}
	work, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	candidate, err := formatCandidate(work, *repo, *source)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(candidate)
}

func formatCandidate(ctx context.Context, repo, currentPath string) (_ codeCandidate, finalErr error) {
	proposal := codeCandidate{Path: currentPath}
	if path.Clean(currentPath) != currentPath || strings.ContainsAny(currentPath, "\\:\x00") ||
		!(strings.HasPrefix(currentPath, "backend/src/") || strings.HasPrefix(currentPath, "backend/include/")) ||
		!(path.Ext(currentPath) == ".c" || path.Ext(currentPath) == ".h") {
		return proposal, errors.New("path must be a C source or header under backend/src or backend/include")
	}
	repo, err := filepath.Abs(repo)
	if err != nil {
		return proposal, err
	}
	dir, err := os.MkdirTemp("", "evolver-worktree-")
	if err != nil {
		return proposal, err
	}
	defer os.RemoveAll(dir)
	var childEnv []string
	for _, variable := range os.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		switch strings.ToUpper(name) {
		case "DATABASE_URL", "LIGHT_AGENT_TOKEN", "LIGHT_AGENT_LESSON_TOKEN", "EVOLVER_RELEASE_SEED",
			"EVOLVER_RELEASE_TOKEN", "EVOLVER_EVIDENCE_TOKEN", "EVOLVER_RESEARCH_TOKEN", "EVOLVER_PLATFORM_TOKEN",
			"EVOLVER_SANDBOX_TOKEN":
			continue
		}
		childEnv = append(childEnv, variable)
	}
	childEnv = append(childEnv, "GIT_TERMINAL_PROMPT=0")
	hooks := filepath.Join(dir, "empty-hooks")
	if err := os.Mkdir(hooks, 0700); err != nil {
		return proposal, err
	}
	worktree := filepath.Join(dir, "checkout")
	git := func(call context.Context, dir string, args ...string) ([]byte, error) {
		arguments := append([]string{"-C", dir, "-c", "core.hooksPath=" + hooks, "-c", "core.fsmonitor=false", "--literal-pathspecs"}, args...)
		cmd := exec.CommandContext(call, "git", arguments...)
		cmd.Env = childEnv
		output, err := cmd.Output()
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(exit.Stderr)))
			}
			return nil, fmt.Errorf("git %s: %w", args[0], err)
		}
		return output, nil
	}
	commit, err := git(ctx, repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return proposal, err
	}
	proposal.BaseCommit = strings.TrimSpace(string(commit))
	listing, err := git(ctx, repo, "ls-tree", proposal.BaseCommit, "--", currentPath)
	if err != nil {
		return proposal, err
	}
	if !strings.HasPrefix(string(listing), "100644 blob ") && !strings.HasPrefix(string(listing), "100755 blob ") {
		return proposal, errors.New("path is not a regular file in the baseline commit")
	}
	if _, err := git(ctx, repo, "worktree", "add", "--detach", "--quiet", worktree, proposal.BaseCommit); err != nil {
		return proposal, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, err := git(cleanup, repo, "worktree", "remove", "--force", worktree)
		finalErr = errors.Join(finalErr, err)
	}()
	file := filepath.Join(worktree, filepath.FromSlash(currentPath))
	info, err := os.Lstat(file)
	if err != nil {
		return proposal, err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return proposal, errors.New("source file must be regular and at most 1 MiB")
	}
	style := filepath.Join(worktree, "backend", ".clang-format")
	config, err := os.Lstat(style)
	if err != nil {
		return proposal, err
	}
	if !config.Mode().IsRegular() || config.Size() > 1<<16 {
		return proposal, errors.New("baseline formatter configuration must be regular and at most 64 KiB")
	}

	formatter := exec.CommandContext(ctx, "clang-format", "--style=file:"+style, "-i", file)
	formatter.Dir = worktree
	formatter.Env = childEnv
	if output, err := formatter.CombinedOutput(); err != nil {
		return proposal, fmt.Errorf("clang-format: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if _, err := git(ctx, worktree, "diff", "--no-ext-diff", "--check", "--", currentPath); err != nil {
		return proposal, err
	}
	diff, err := git(ctx, worktree, "diff", "--no-ext-diff", "--no-textconv", "--", currentPath)
	if err != nil {
		return proposal, err
	}
	if len(diff) == 0 {
		return proposal, errors.New("formatter produced no changes")
	}
	proposal.Patch = string(diff)
	proposal.Checks = []string{"clang-format", "git diff --check"}
	return proposal, nil
}
