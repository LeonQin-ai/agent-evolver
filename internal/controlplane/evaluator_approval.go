package controlplane

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type evaluatorReceipt struct {
	RunID     int64  `json:"run_id,omitempty"`
	Candidate string `json:"candidate_id"`
	Signature string `json:"signature_file"`
	PublicKey string `json:"public_key"`
}

func runEvaluatorApprovalCommand(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("approve-experiment", flag.ContinueOnError)
	configPath := flags.String("config", "", "trusted independent experiment settings")
	directory := flags.String("out", "", "completed experiment directory")
	signature := flags.String("signature", "", "base64 detached approval output")
	watchRoot := flags.String("watch-root", "", "research artifact root to scan once")
	inbox := flags.String("inbox", "", "directory for run-N.sig outputs")
	if err := flags.Parse(args); err != nil {
		return err
	}
	single := *directory != "" && *signature != "" && *watchRoot == "" && *inbox == ""
	watch := *watchRoot != "" && *inbox != "" && *directory == "" && *signature == ""
	if *configPath == "" || flags.NArg() != 0 || (!single && !watch) {
		return errors.New("usage: agent-evolver approve-experiment -config FILE (-out DIR -signature OUTPUT | -watch-root DIR -inbox DIR)")
	}
	var config trialConfig
	if err := readJSONFile(*configPath, 64<<10, &config); err != nil {
		return err
	}
	if err := config.validate(); err != nil {
		return err
	}
	seed, err := base64.StdEncoding.DecodeString(os.Getenv("EVOLVER_EVALUATOR_SIGNING_SEED"))
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("EVOLVER_EVALUATOR_SIGNING_SEED requires a base64 Ed25519 seed (32 bytes)")
	}
	key := ed25519.NewKeyFromSeed(seed)
	clear(seed)
	defer clear(key)
	if watch {
		results, err := approvePendingExperiments(ctx, config, *watchRoot, *inbox, key)
		return errors.Join(err, json.NewEncoder(out).Encode(results))
	}
	result, err := approveIndependentExperiment(ctx, config, *directory, *signature, key)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(result)
}

func openEvaluatorArtifact(root *os.Root, name string, limit int64) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > limit {
		return nil, errors.New("evaluator artifact must be a bounded regular file")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) {
		_ = file.Close()
		return nil, errors.New("evaluator artifact changed while opening")
	}
	return file, nil
}

func readEvaluatorArtifact(root *os.Root, name string, limit int64) ([]byte, error) {
	file, err := openEvaluatorArtifact(root, name, limit)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(data) == 0 || int64(len(data)) > limit {
		return nil, errors.New("could not read bounded evaluator artifact")
	}
	return data, nil
}

func evaluatorArchiveMatches(root *os.Root, name, want string) error {
	file, err := openEvaluatorArtifact(root, name, maxArchiveBytes)
	if err != nil {
		return err
	}
	defer file.Close()
	digest := sha256.New()
	count, err := io.Copy(digest, io.LimitReader(file, maxArchiveBytes+1))
	if err != nil || count == 0 || count > maxArchiveBytes || hex.EncodeToString(digest.Sum(nil)) != want {
		return errors.New("evaluator source archive does not match its approval digest")
	}
	return nil
}

func evaluatorJSON[T any](root *os.Root, name string, limit int64) (T, []byte, error) {
	var value T
	raw, err := readEvaluatorArtifact(root, name, limit)
	if err != nil {
		return value, nil, err
	}
	err = strictJSON(raw, &value)
	return value, raw, err
}

func approveIndependentExperiment(parent context.Context, config trialConfig, directory, signature string, key ed25519.PrivateKey) (evaluatorReceipt, error) {
	var receipt evaluatorReceipt
	ctx, cancel := context.WithTimeout(parent, 2*sandboxCallTimeout+10*time.Minute)
	defer cancel()
	if err := experimentDirectory(directory, false); err != nil {
		return receipt, err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return receipt, err
	}
	defer root.Close()
	approval, approvedBytes, err := evaluatorJSON[experimentApproval](root, "approval.json", 4096)
	if err != nil {
		return receipt, err
	}
	plan, _, err := evaluatorJSON[researchPlan](root, "plan.json", 16<<20)
	if err != nil {
		return receipt, err
	}
	if approval.Schema != 1 || !commitID.MatchString(approval.BaseCommit) || approval.BaseCommit != plan.Commit ||
		!sha256ID.MatchString(approval.SuiteSHA256) || !sha256ID.MatchString(approval.EvaluationSHA256) ||
		!sha256ID.MatchString(approval.BaselineSHA256) || !sha256ID.MatchString(approval.CandidateSHA256) ||
		!identifier.MatchString(approval.CandidateID) {
		return receipt, errors.New("invalid experiment approval identity")
	}
	slot := -1
	for i, candidate := range plan.Alternatives {
		if candidate.ID == approval.CandidateID {
			if slot != -1 {
				return receipt, errors.New("ambiguous candidate slot")
			}
			slot = i
		}
	}
	if slot == -1 || len(plan.Alternatives) > 3 {
		return receipt, errors.New("approved candidate is missing from a bounded plan")
	}
	if err := evaluatorArchiveMatches(root, "baseline.tar", approval.BaselineSHA256); err != nil {
		return receipt, err
	}
	if err := evaluatorArchiveMatches(root, fmt.Sprintf("candidate-%02d/source.tar", slot+1), approval.CandidateSHA256); err != nil {
		return receipt, err
	}

	samples, sampleBytes, err := evaluatorJSON[trialSamples](root, "samples.json", 16<<20)
	if err != nil {
		return receipt, err
	}
	scratch, err := os.MkdirTemp("", "evolver-independent-evaluation-")
	if err != nil {
		return receipt, err
	}
	defer os.RemoveAll(scratch)
	samplePath := filepath.Join(scratch, "original-samples.json")
	if err := os.WriteFile(samplePath, sampleBytes, 0600); err != nil {
		return receipt, err
	}
	result, err := trustedCommand(ctx, 16<<20, config.PythonBinary, config.Evaluator, "--suite", config.Suite, "--samples", samplePath)
	if err != nil {
		return receipt, err
	}
	reproduced, err := approvalFor(plan.Commit, samples, result)
	if err != nil {
		return receipt, err
	}
	if reproduced == nil || approval != *reproduced {
		return receipt, errors.New("approval does not match the reproduced original evaluation")
	}

	plan.Alternatives = []sourceProposal{plan.Alternatives[slot]}
	replayDirectory := filepath.Join(scratch, "fresh-replay")
	replay, err := config.runExperiment(ctx, plan, replayDirectory)
	if err != nil {
		return receipt, fmt.Errorf("independent sandbox replay: %w", err)
	}
	if replay.Selected == nil || *replay.Selected != approval.CandidateID {
		return receipt, errors.New("selected candidate did not qualify in the independent sandbox replay")
	}
	var fresh experimentApproval
	if err := readJSONFile(filepath.Join(replayDirectory, "approval.json"), 4096, &fresh); err != nil {
		return receipt, err
	}
	// Fresh observations may differ. Require the same source and suite and
	// require the independent evaluator to have selected that candidate again.
	if fresh.Schema != approval.Schema || fresh.BaseCommit != approval.BaseCommit ||
		fresh.SuiteSHA256 != approval.SuiteSHA256 || fresh.BaselineSHA256 != approval.BaselineSHA256 ||
		fresh.CandidateSHA256 != approval.CandidateSHA256 || fresh.CandidateID != approval.CandidateID {
		return receipt, errors.New("independent sandbox replay did not reproduce the approved source and suite digests")
	}
	if err := ctx.Err(); err != nil {
		return receipt, err
	}
	signed := base64.StdEncoding.EncodeToString(ed25519.Sign(key, approvedBytes)) + "\n"
	if err := writeExperimentBytes(signature, []byte(signed)); err != nil {
		return receipt, err
	}
	return evaluatorReceipt{Candidate: approval.CandidateID, Signature: signature,
		PublicKey: base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))}, nil
}

func evaluatorAttemptRun(name string) (int64, bool) {
	text, hasPrefix := strings.CutPrefix(name, "run-")
	id, attempt, hasAttempt := strings.Cut(text, "-attempt-")
	number, err := strconv.ParseInt(id, 10, 64)
	return number, hasPrefix && hasAttempt && err == nil && number > 0 && strconv.FormatInt(number, 10) == id &&
		(attempt == "1" || attempt == "2")
}

// The watch scan uses the final checkpoint to distinguish finished jobs from
// interrupted writes. Cryptographic approval depends on the independent replay.
func finalizedEvaluatorAttempt(root *os.Root) (bool, error) {
	for sequence := 11; sequence >= 1; sequence-- {
		entry, _, err := evaluatorJSON[checkpointEnvelope](root, "checkpoints/"+checkpointFilename(sequence), maxCheckpointBytes)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		checkpoint := entry.Checkpoint
		if checkpoint.Stage != "S5" || checkpoint.Subject != "final_report" {
			return false, nil
		}
		digestBytes, err := json.Marshal(&checkpoint)
		if err != nil || checkpoint.Schema != 1 || checkpoint.Sequence != sequence || entry.SHA256 != sourceDigest(digestBytes) {
			return false, errors.New("invalid final experiment checkpoint")
		}
		for _, file := range checkpoint.Artifacts {
			if file.Path == "approval.json" {
				raw, err := readEvaluatorArtifact(root, file.Path, 4096)
				if err != nil {
					return false, err
				}
				if file.SHA256 != sourceDigest(raw) {
					return false, errors.New("approval differs from the final experiment checkpoint")
				}
				return true, nil
			}
		}
		return false, nil
	}
	return false, nil
}

func approvePendingExperiments(ctx context.Context, config trialConfig, directory, inbox string, key ed25519.PrivateKey) ([]evaluatorReceipt, error) {
	results := []evaluatorReceipt{}
	if err := experimentDirectory(directory, false); err != nil {
		return results, err
	}
	if err := experimentDirectory(inbox, false); err != nil {
		return results, err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return results, err
	}
	defer root.Close()
	output, err := os.OpenRoot(inbox)
	if err != nil {
		return results, err
	}
	defer output.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return results, err
	}
	byRun := make(map[int64][]string)
	invalid := make(map[int64]bool)
	var failures error
	for _, entry := range entries {
		run, valid := evaluatorAttemptRun(entry.Name())
		if !valid || !entry.IsDir() {
			continue
		}
		attempt, err := root.OpenRoot(entry.Name())
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("run %d: %w", run, err))
			invalid[run] = true
			continue
		}
		finalized, err := finalizedEvaluatorAttempt(attempt)
		_ = attempt.Close()
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("run %d: %w", run, err))
			invalid[run] = true
		} else if finalized {
			byRun[run] = append(byRun[run], entry.Name())
		}
	}
	order := make([]int64, 0, len(byRun))
	for run := range byRun {
		order = append(order, run)
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	for _, run := range order {
		if ctx.Err() != nil {
			return results, errors.Join(failures, ctx.Err())
		}
		if invalid[run] {
			continue
		}
		attempts := byRun[run]
		if len(attempts) != 1 {
			failures = errors.Join(failures, fmt.Errorf("run %d has multiple finalized approval attempts", run))
			continue
		}
		name := fmt.Sprintf("run-%d.sig", run)
		if signed, err := inboxSignature(output, run); err == nil {
			raw, readErr := readEvaluatorArtifact(root, attempts[0]+"/approval.json", 4096)
			signature, decodeErr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(signed)))
			if readErr != nil || decodeErr != nil || !ed25519.Verify(key.Public().(ed25519.PublicKey), raw, signature) {
				failures = errors.Join(failures, fmt.Errorf("run %d has an existing signature for different approval evidence or evaluator", run))
			}
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			failures = errors.Join(failures, fmt.Errorf("run %d: %w", run, err))
			continue
		}
		result, err := approveIndependentExperiment(ctx, config, filepath.Join(directory, attempts[0]), filepath.Join(inbox, name), key)
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("run %d: %w", run, err))
			continue
		}
		result.RunID = run
		results = append(results, result)
	}
	return results, failures
}
