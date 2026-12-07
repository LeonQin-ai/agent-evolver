package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"os"
	"runtime"
	"time"

	"agent-evolver/deployment"
)

func main() {
	release := flag.String("release", "", "signed source release ID")
	source := flag.String("source", "", "verified source archive used by the builder")
	executable := flag.String("executable", "", "runtime executable produced by the builder")
	target := flag.String("target", runtime.GOOS+"/"+runtime.GOARCH, "runtime GOOS/GOARCH")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	key, err := base64.StdEncoding.Strict().DecodeString(os.Getenv("EVOLVER_BUILD_ATTESTATION_SEED"))
	if err != nil || len(key) != ed25519.SeedSize {
		log.Fatal("EVOLVER_BUILD_ATTESTATION_SEED requires a Base64 Ed25519 seed")
	}
	public, err := base64.StdEncoding.Strict().DecodeString(os.Getenv("EVOLVER_PROVIDER_RELEASE_PUBLIC_KEY"))
	if err != nil || len(public) != ed25519.PublicKeySize {
		log.Fatal("EVOLVER_PROVIDER_RELEASE_PUBLIC_KEY requires a Base64 Ed25519 public key")
	}
	builder := ed25519.NewKeyFromSeed(key)
	if builder.Public().(ed25519.PublicKey).Equal(ed25519.PublicKey(public)) {
		log.Fatal("build attestation and source release require separate signing keys")
	}
	verify, err := deployment.NewRegistryVerifier(os.Getenv("EVOLVER_PROVIDER_REGISTRY_URL"), os.Getenv("EVOLVER_PROVIDER_REGISTRY_TOKEN"), public)
	if err != nil {
		log.Fatal(err)
	}
	statement, err := issue(ctx, verify, builder, *release, *source, *executable, *target)
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(statement)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func issue(ctx context.Context, verify func(context.Context, string) (deployment.VerifiedRelease, error), builder ed25519.PrivateKey, id, sourcePath, executablePath, target string) (deployment.BuildAttestation, error) {
	release, err := verify(ctx, id)
	if err != nil {
		return deployment.BuildAttestation{}, err
	}
	var manifest struct {
		Kind   string `json:"kind"`
		Source string `json:"artifact_sha256"`
	}
	if json.Unmarshal(release.Manifest, &manifest) != nil || manifest.Kind != "source-experiment" {
		return deployment.BuildAttestation{}, errors.New("build attestation requires a signed source release")
	}
	source, err := checksum(sourcePath)
	if err != nil {
		return deployment.BuildAttestation{}, err
	}
	if source != manifest.Source {
		return deployment.BuildAttestation{}, errors.New("source archive SHA-256 does not match the signed release")
	}
	executable, err := checksum(executablePath)
	if err != nil {
		return deployment.BuildAttestation{}, err
	}
	return deployment.SignBuildAttestation(deployment.BuildManifest{Schema: 1, ReleaseID: release.ID,
		SourceArtifactSHA256: source, ExecutableSHA256: executable, Target: target}, builder)
}

func checksum(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	const limit = 2 << 30
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > limit {
		return "", errors.New("build attestation inputs must be nonempty regular files of at most 2 GiB")
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(file, limit+1))
	if err != nil || n != info.Size() {
		return "", errors.New("build attestation input was incomplete or changed while reading")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
