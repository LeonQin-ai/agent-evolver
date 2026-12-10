package controlplane

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const (
	maxCheckpointBytes = 2 << 20
	maxTrialToolBytes  = 128 << 20
)

type experimentArtifact struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type experimentCheckpoint struct {
	Schema    int                  `json:"schema"`
	Sequence  int                  `json:"sequence"`
	Stage     string               `json:"stage"`
	Subject   string               `json:"subject"`
	Previous  string               `json:"previous_sha256"`
	Artifacts []experimentArtifact `json:"artifacts"`
	Payload   json.RawMessage      `json:"payload"`
}

type checkpointEnvelope struct {
	Checkpoint experimentCheckpoint `json:"checkpoint"`
	SHA256     string               `json:"sha256"`
}

// The journal lives in the operator-owned experiment directory. Digests link
// immutable boundaries and detect incomplete or changed files, but the local
// journal is separate from the independent approval signature for publication.
type experimentJournal struct {
	root, directory string
	sequence        int
	existing        int
	previous        string
}

func openExperimentJournal(root string, resume bool) (*experimentJournal, error) {
	j := &experimentJournal{root: root, directory: filepath.Join(root, "checkpoints")}
	if !resume {
		if err := os.Mkdir(root, 0700); err != nil {
			return nil, err
		}
		return j, os.Mkdir(j.directory, 0700)
	}
	for _, dir := range []string{root, j.directory} {
		if err := experimentDirectory(dir, false); err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(j.directory)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".experiment-") && strings.HasSuffix(entry.Name(), ".tmp") && entry.Type().IsRegular() {
			continue // interrupted writes are never read as checkpoints
		}
		j.existing++
		if j.existing > 11 || entry.Name() != checkpointFilename(j.existing) || !entry.Type().IsRegular() {
			return nil, errors.New("experiment checkpoint sequence has an unexpected entry or gap")
		}
	}
	if j.existing == 0 {
		return nil, errors.New("experiment has no committed checkpoints to resume")
	}
	return j, nil
}

func checkpointFilename(sequence int) string { return fmt.Sprintf("%02d.json", sequence) }

func experimentDirectory(name string, create bool) error {
	if create {
		if err := os.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("experiment directory must be a real directory")
	}
	return nil
}

func experimentJSON(value any) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func (j *experimentJournal) restore(stage, subject string) (*experimentCheckpoint, error) {
	if j.sequence >= j.existing {
		return nil, nil
	}
	n := j.sequence + 1
	name := filepath.Join(j.directory, checkpointFilename(n))
	f, err := readExperimentFile(name, maxCheckpointBytes, false)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxCheckpointBytes+1))
	if err != nil || len(data) > maxCheckpointBytes {
		return nil, errors.New("cannot read bounded experiment checkpoint")
	}
	var stored checkpointEnvelope
	if err := strictJSON(data, &stored); err != nil {
		return nil, fmt.Errorf("invalid experiment checkpoint %d: %w", n, err)
	}
	cp := &stored.Checkpoint
	canonical, err := json.Marshal(cp)
	if err != nil || stored.SHA256 != sourceDigest(canonical) || cp.Previous != j.previous ||
		cp.Schema != 1 || cp.Sequence != n || cp.Stage != stage || cp.Subject != subject {
		return nil, fmt.Errorf("experiment checkpoint %d does not match its digest, preceding stage or expected subject", n)
	}
	j.sequence, j.previous = n, stored.SHA256
	return cp, nil
}

func (j *experimentJournal) commit(stage, subject string, payload any, paths ...string) error {
	n := j.sequence + 1
	authored, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	cp := experimentCheckpoint{Schema: 1, Sequence: n, Stage: stage, Subject: subject, Previous: j.previous, Payload: authored}
	cp.Artifacts, err = j.artifacts(paths)
	if err != nil {
		return err
	}
	canonical, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	digest := sourceDigest(canonical)
	data, err := experimentJSON(checkpointEnvelope{Checkpoint: cp, SHA256: digest})
	if err != nil {
		return err
	}
	if len(data) > maxCheckpointBytes {
		return errors.New("experiment checkpoint exceeds the size limit")
	}
	if err := writeExperimentBytes(filepath.Join(j.directory, checkpointFilename(n)), data); err != nil {
		return err
	}
	j.sequence, j.previous = n, digest
	return nil
}

func (j *experimentJournal) artifacts(paths []string) ([]experimentArtifact, error) {
	result := make([]experimentArtifact, 0, len(paths))
	for _, relative := range paths {
		if !cleanRepoPath(relative) {
			return nil, errors.New("unexpected experiment artifact path")
		}
		digest, err := experimentFileDigest(filepath.Join(j.root, filepath.FromSlash(relative)), maxArchiveBytes, false)
		if err != nil {
			return nil, err
		}
		result = append(result, experimentArtifact{Path: relative, SHA256: digest})
	}
	sort.Slice(result, func(i, k int) bool { return result[i].Path < result[k].Path })
	return result, nil
}

func (j *experimentJournal) verify(cp *experimentCheckpoint, paths ...string) error {
	artifacts, err := j.artifacts(paths)
	if err != nil {
		return err
	}
	if len(cp.Artifacts) != len(artifacts) {
		return fmt.Errorf("experiment checkpoint %d has unexpected artifacts", cp.Sequence)
	}
	for i := range artifacts {
		if cp.Artifacts[i] != artifacts[i] {
			return fmt.Errorf("experiment checkpoint %d artifact %s changed", cp.Sequence, artifacts[i].Path)
		}
	}
	return nil
}

func readExperimentFile(name string, maximum int64, follow bool) (*os.File, error) {
	stat := os.Lstat
	if follow {
		stat = os.Stat
	}
	info, err := stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maximum {
		return nil, errors.New("experiment file must be regular and within the size limit")
	}
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) {
		_ = file.Close()
		return nil, errors.New("experiment file changed while opening")
	}
	return file, nil
}

func experimentFileDigest(name string, maximum int64, follow bool) (string, error) {
	file, err := readExperimentFile(name, maximum, follow)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	written, err := io.Copy(hash, io.LimitReader(file, maximum+1))
	if err != nil || written > maximum {
		return "", errors.New("cannot hash bounded experiment file")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func writeExperimentBytes(name string, data []byte) error {
	return publishExperimentFile(name, sourceDigest(data), bytes.NewReader(data))
}

func publishExperimentFile(name, digest string, data io.Reader) error {
	compare := func() error {
		found, err := experimentFileDigest(name, maxArchiveBytes, false)
		if err == nil && found != digest {
			return fmt.Errorf("unexpected existing experiment file %s", filepath.Base(name))
		}
		return err
	}
	if err := compare(); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	directory := filepath.Dir(name)
	temp, err := os.CreateTemp(directory, ".experiment-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	hash := sha256.New()
	count, err := io.Copy(io.MultiWriter(temp, hash), io.LimitReader(data, maxArchiveBytes+1))
	if err != nil || count > maxArchiveBytes || hex.EncodeToString(hash.Sum(nil)) != digest {
		_ = temp.Close()
		return errors.New("experiment staging file does not match its digest or size limit")
	}
	if err := errors.Join(temp.Sync(), temp.Close()); err != nil {
		return err
	}
	if err := os.Link(temp.Name(), name); errors.Is(err, os.ErrExist) {
		return compare()
	} else if err != nil {
		return fmt.Errorf("publish experiment file without replacing: %w", err)
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	parent, err := os.Open(directory)
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}
