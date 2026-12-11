package controlplane

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const maxArchiveBytes = 64 << 20

var commitID = regexp.MustCompile("^[a-f0-9]{40}([a-f0-9]{24})?$")
var sha256ID = regexp.MustCompile("^[a-f0-9]{64}$")

type sourceEdit struct {
	Path       string `json:"path"`
	BaseSHA256 string `json:"base_sha256"`
	Content    string `json:"content"`
}

type sourceProposal struct {
	ID        string       `json:"id"`
	Rationale string       `json:"rationale,omitempty"`
	Edits     []sourceEdit `json:"edits"`
}

type researchPlan struct {
	Schema        int               `json:"schema"`
	Commit        string            `json:"commit"`
	Objective     string            `json:"objective"`
	References    []string          `json:"references"`
	Alternatives  []sourceProposal  `json:"alternatives"`
	PriorFindings []researchFinding `json:"prior_findings,omitempty"`
}

type trialConfig struct {
	GitRepository   string   `json:"git_repository"`
	EditablePaths   []string `json:"editable_paths"`
	ArchivePaths    []string `json:"archive_paths"`
	SandboxBinary   string   `json:"sandbox_binary"`
	SandboxConfig   string   `json:"sandbox_config"`
	SandboxInputDir string   `json:"sandbox_input_dir"`
	SandboxURL      string   `json:"sandbox_url"`
	PythonBinary    string   `json:"python_binary"`
	Evaluator       string   `json:"evaluator"`
	Suite           string   `json:"suite"`
}

func (c trialConfig) validate() error {
	for _, name := range []string{c.GitRepository, c.PythonBinary, c.Evaluator, c.Suite} {
		if !filepath.IsAbs(name) {
			return errors.New("trial repository and trusted tool configuration paths must be absolute")
		}
	}
	if c.SandboxURL == "" {
		for _, name := range []string{c.SandboxBinary, c.SandboxConfig, c.SandboxInputDir} {
			if !filepath.IsAbs(name) {
				return errors.New("local sandbox paths must be absolute")
			}
		}
	} else {
		if c.SandboxBinary != "" || c.SandboxConfig != "" || c.SandboxInputDir != "" {
			return errors.New("sandbox_url and local sandbox paths are mutually exclusive")
		}
		if _, err := sandboxEndpoint(c.SandboxURL); err != nil {
			return err
		}
	}
	if len(c.EditablePaths) < 1 || len(c.EditablePaths) > 12 || len(c.ArchivePaths) < 1 || len(c.ArchivePaths) > 32 {
		return errors.New("invalid edit or archive allowlist size")
	}
	for _, p := range c.EditablePaths {
		if !cleanRepoPath(p) || isTrustPath(p) || !(strings.HasSuffix(p, ".c") || strings.HasSuffix(p, ".h") || strings.HasSuffix(p, ".go")) {
			return fmt.Errorf("editable path must be a repository C, header or Go file: %q", p)
		}
	}
	for _, p := range c.ArchivePaths {
		if !cleanRepoPath(p) && p != "." {
			return fmt.Errorf("invalid archive path %q", p)
		}
	}
	return nil
}

func isTrustPath(name string) bool {
	name = strings.ToLower(name)
	if strings.HasPrefix(name, "internal/workflow/") {
		return true
	}
	if moved, ok := strings.CutPrefix(name, "internal/controlplane/"); ok {
		if moved == "server.go" || moved == "schema.go" || strings.HasPrefix(moved, "schema/") {
			return true
		}
		name = moved
	}
	switch name {
	case "main.go", "release.go", "source_release.go", "approval.go", "trial.go", "experiment.go", "remote_sandbox.go",
		"research.go", "code.go", "capability.go", "strategy.go", "run_progress.go", "daily_archive.go", "evolution_overview.go",
		"local_retry_release.go", "observations.go", "task_execution.go", "experiment_checkpoint.go", "experiment_stages.go", "repo_index.go", "architecture.go",
		"run_budget.go", "engine.go", "automatic.go", "research_memory.go", "learned_workflow.go", "learned_workflow_registry.go",
		"github_dispatch.go", "github_release.go", "automatic_publication.go", "evaluator_approval.go":
		return true
	}
	return strings.HasPrefix(name, "sandbox/") || strings.HasPrefix(name, "deployment/") ||
		strings.HasPrefix(name, "evaluation/") || strings.Contains("/"+name, "/security/") ||
		strings.Contains("/"+name, "/auth/") || strings.Contains("/"+name, "/auth.") ||
		strings.Contains("/"+name, "/policy_engine.")
}

func cleanRepoPath(p string) bool {
	return p != "" && p != "." && p != ".." && !strings.HasPrefix(p, "../") && !path.IsAbs(p) &&
		path.Clean(p) == p && !strings.ContainsAny(p, "\\:\x00\r\n") &&
		!strings.HasPrefix(p, "-") && !strings.Contains("/"+strings.ToLower(p)+"/", "/.git/")
}

func readJSONFile(name string, limit int64, target any) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > limit {
		return errors.New("JSON file exceeds size limit")
	}
	return strictJSON(data, target)
}

func strictJSON(data []byte, target any) error {
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("unexpected JSON trailing data")
	}
	return nil
}

func restrictedEnvironment() []string {
	var result []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(name) {
		case "PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "TEMP", "TMP", "TMPDIR", "LANG", "LC_ALL", "USERPROFILE", "HOME":
			result = append(result, entry)
		}
	}
	return append(result, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "PYTHONDONTWRITEBYTECODE=1")
}

type workspace struct {
	repo, root, hooks string
}

func (w workspace) git(ctx context.Context, dir string, args ...string) *exec.Cmd {
	argv := append([]string{"-C", dir, "-c", "core.hooksPath=" + w.hooks, "-c", "core.fsmonitor=false", "--literal-pathspecs"}, args...)
	command := exec.CommandContext(ctx, "git", argv...)
	command.Env = restrictedEnvironment()
	return command
}

func gitResult(command *exec.Cmd) ([]byte, error) {
	data, err := command.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil, fmt.Errorf("git: %w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return data, err
}

func (w workspace) baselineSource(ctx context.Context, revision, name string) ([]byte, error) {
	listing, err := gitResult(w.git(ctx, w.repo, "ls-tree", revision, "--", name))
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(string(listing), "100644 blob ") && !strings.HasPrefix(string(listing), "100755 blob ") {
		return nil, fmt.Errorf("not a regular file at revision: %q", name)
	}
	size, err := gitResult(w.git(ctx, w.repo, "cat-file", "-s", revision+":"+name))
	if err != nil {
		return nil, err
	}
	var n int
	if _, err := fmt.Sscan(string(size), &n); err != nil || n > 1<<20 {
		return nil, fmt.Errorf("source exceeds 1 MiB: %q", name)
	}
	body, err := gitResult(w.git(ctx, w.repo, "cat-file", "blob", revision+":"+name))
	if err == nil && (!utf8.Valid(body) || strings.ContainsRune(string(body), 0)) {
		return nil, fmt.Errorf("source must be UTF-8 text: %q", name)
	}
	return body, err
}

func (w workspace) proposal(ctx context.Context, commit string, edits []sourceEdit) (_ string, finalErr error) {
	if _, err := gitResult(w.git(ctx, w.repo, "worktree", "add", "--detach", "--quiet", w.root, commit)); err != nil {
		return "", err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err := gitResult(w.git(ctx, w.repo, "worktree", "remove", "--force", w.root))
		finalErr = errors.Join(finalErr, err)
	}()
	files := make([]string, 0, len(edits))
	for _, edit := range edits {
		file := filepath.Join(w.root, filepath.FromSlash(edit.Path))
		stat, err := os.Lstat(file)
		if err != nil {
			return "", err
		}
		if !stat.Mode().IsRegular() {
			return "", fmt.Errorf("non-regular worktree file %q", edit.Path)
		}
		if err := os.WriteFile(file, []byte(edit.Content), stat.Mode().Perm()); err != nil {
			return "", err
		}
		files = append(files, edit.Path)
	}
	if _, err := gitResult(w.git(ctx, w.root, append([]string{"diff", "--no-ext-diff", "--no-textconv", "--check", "--"}, files...)...)); err != nil {
		return "", err
	}
	patch, err := gitResult(w.git(ctx, w.root, append([]string{"diff", "--no-ext-diff", "--no-textconv", "--"}, files...)...))
	if err == nil && len(patch) == 0 {
		return "", errors.New("proposal has no effective diff")
	}
	return string(patch), err
}

func (c trialConfig) startWorkspace(dir string) (workspace, error) {
	w := workspace{repo: c.GitRepository, root: filepath.Join(dir, "worktree"), hooks: filepath.Join(dir, "empty-hooks")}
	if err := os.Mkdir(w.hooks, 0700); err != nil {
		return workspace{}, err
	}
	return w, nil
}

func validatePlan(ctx context.Context, c trialConfig, w workspace, p researchPlan) error {
	if p.Schema != 1 || !commitID.MatchString(p.Commit) || len(p.Objective) < 5 || len(p.Objective) > 2000 ||
		len(p.Alternatives) < 1 || len(p.Alternatives) > 3 || !validResearchFindings(p.PriorFindings) {
		return errors.New("invalid research plan")
	}
	actual, err := gitResult(w.git(ctx, w.repo, "rev-parse", "--verify", p.Commit+"^{commit}"))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(actual)) != p.Commit {
		return errors.New("baseline must be a pinned commit")
	}
	allowed := make(map[string]bool, len(c.EditablePaths))
	for _, p := range c.EditablePaths {
		allowed[p] = true
	}
	seen := map[string]bool{}
	for _, proposal := range p.Alternatives {
		if !identifier.MatchString(proposal.ID) || seen[proposal.ID] || len(proposal.Edits) < 1 || len(proposal.Edits) > 4 {
			return errors.New("invalid or duplicate proposal")
		}
		seen[proposal.ID] = true
		paths := map[string]bool{}
		for _, edit := range proposal.Edits {
			if !allowed[edit.Path] || paths[edit.Path] || len(edit.Content) == 0 || len(edit.Content) > 1<<20 ||
				!utf8.ValidString(edit.Content) || strings.ContainsRune(edit.Content, 0) {
				return fmt.Errorf("invalid or unauthorized edit %q", edit.Path)
			}
			paths[edit.Path] = true
			prior, err := w.baselineSource(ctx, p.Commit, edit.Path)
			if err != nil {
				return err
			}
			digest := sha256.Sum256(prior)
			if hex.EncodeToString(digest[:]) != edit.BaseSHA256 {
				return fmt.Errorf("stale source digest for %q", edit.Path)
			}
		}
	}
	return nil
}

type limitedWriter struct {
	writer    io.Writer
	remaining int64
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errors.New("subprocess output size limit exceeded")
	}
	n, err := w.writer.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func writeSourceArchive(ctx context.Context, w workspace, commit string, paths []string, destination string) error {
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	cmd := w.git(ctx, w.repo, append([]string{"archive", "--format=tar", commit, "--"}, paths...)...)
	cmd.Stdout = &limitedWriter{out, maxArchiveBytes}
	err = cmd.Run()
	return errors.Join(err, out.Close())
}

func rewriteArchive(base, dest string, edits []sourceEdit) (digest string, finalErr error) {
	source, err := os.Open(base)
	if err != nil {
		return "", err
	}
	defer source.Close()
	target, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	defer func() { finalErr = errors.Join(finalErr, target.Close()) }()
	hash := sha256.New()
	writer := tar.NewWriter(&limitedWriter{io.MultiWriter(target, hash), maxArchiveBytes})
	reader := tar.NewReader(source)
	updates := map[string]string{}
	for _, edit := range edits {
		updates[edit.Path] = edit.Content
	}
	names := map[string]bool{}
	for {
		h, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !cleanRepoPath(name) || names[name] {
			return "", fmt.Errorf("unsafe or duplicate archive path %q", h.Name)
		}
		names[name] = true
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
			return "", fmt.Errorf("unsupported archive entry %q", name)
		}
		content, replace := updates[name]
		if replace {
			if h.Typeflag != tar.TypeReg {
				return "", fmt.Errorf("edit is not a file: %q", name)
			}
			delete(updates, name)
			h.Size = int64(len(content))
		}
		h.PAXRecords = nil
		h.Uid, h.Gid = 0, 0
		h.Uname, h.Gname = "", ""
		h.ModTime, h.AccessTime, h.ChangeTime = time.Unix(0, 0).UTC(), time.Time{}, time.Time{}
		h.Format = tar.FormatUnknown
		if h.Typeflag == tar.TypeDir || h.Mode&0111 != 0 {
			h.Mode = 0755
		} else {
			h.Mode = 0644
		}
		if err := writer.WriteHeader(h); err != nil {
			return "", err
		}
		if replace {
			if _, err := io.WriteString(writer, content); err != nil {
				return "", err
			}
		} else if _, err := io.Copy(writer, reader); err != nil {
			return "", err
		}
	}
	if len(updates) != 0 {
		return "", errors.New("at least one edit is absent from the trusted archive scope")
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
