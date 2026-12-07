package deployment

import (
	"crypto/ed25519"
	"strings"
	"testing"
)

func TestBuildAttestationRejectsSubstitution(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	m := BuildManifest{1, strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), "linux/amd64"}
	proof, err := SignBuildAttestation(m, private)
	if err != nil {
		t.Fatal(err)
	}
	if err := proof.Verify(public, m.ReleaseID, m.SourceArtifactSHA256, m.ExecutableSHA256); err != nil {
		t.Fatal(err)
	}
	if proof.Verify(public, m.SourceArtifactSHA256, m.SourceArtifactSHA256, m.ExecutableSHA256) == nil ||
		proof.Verify(public, m.ReleaseID, m.ExecutableSHA256, m.ExecutableSHA256) == nil ||
		proof.Verify(public, m.ReleaseID, m.SourceArtifactSHA256, m.SourceArtifactSHA256) == nil ||
		proof.Verify(other, m.ReleaseID, m.SourceArtifactSHA256, m.ExecutableSHA256) == nil {
		t.Fatal("an unrelated release, source, executable or builder was accepted")
	}
	proof.Manifest.Target = "windows/amd64"
	if proof.Verify(public, m.ReleaseID, m.SourceArtifactSHA256, m.ExecutableSHA256) == nil {
		t.Fatal("unsigned build target substitution was accepted")
	}
}
