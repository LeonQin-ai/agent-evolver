package deployment

import (
	"archive/zip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

const runtimeFixture = `package main
import ("context"; "errors"; "fmt"; "net/http"; "os"; "time")
func main() {
  mux := http.NewServeMux()
  server := &http.Server{Addr: os.Getenv("FIXTURE_ADDRESS"), Handler: mux}
  stopped := make(chan struct{})
  mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
    if _, err := os.Stat(os.Getenv("FIXTURE_FAIL")); err == nil { http.Error(w, "unhealthy", 503); return }
    if %[1]q == "baseline" { time.Sleep(15*time.Millisecond) }
    w.WriteHeader(204)
  })
  mux.HandleFunc("GET /fixture", func(w http.ResponseWriter, r *http.Request) {
    if %[1]q == "baseline" { time.Sleep(15*time.Millisecond) }
    fmt.Fprint(w, %[1]q)
  })
  mux.HandleFunc("POST /private/stop", func(w http.ResponseWriter, r *http.Request) {
    if r.Header.Get("Authorization") != "Bearer fixture-token" { w.WriteHeader(401); return }
    w.WriteHeader(204)
    go func() { defer close(stopped); server.Shutdown(context.Background()) }()
  })
  if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) { panic(err) }
  <-stopped
}`

func runtimeArchive(t *testing.T, variant string) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.zip")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	archive := zip.NewWriter(file)
	entry, err := archive.Create("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(entry, runtimeFixture, variant); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path, fixtureDigest(t, path)
}

func fixtureDigest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func executableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

type deploymentTools struct{ origin, attest string }

func compileDeploymentTools(t *testing.T) deploymentTools {
	t.Helper()
	dir := t.TempDir()
	command := exec.Command(filepath.Join(runtime.GOROOT(), "bin", executableName("go")), "build", "-o", dir+string(os.PathSeparator), "./cmd/evolver-origin", "./cmd/evolver-attest")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build deployment tools: %v\n%s", err, out)
	}
	return deploymentTools{filepath.Join(dir, executableName("evolver-origin")), filepath.Join(dir, executableName("evolver-attest"))}
}

type processOrigin struct{ URL, FailMarker string }

func (tools deploymentTools) stage(t *testing.T, registry string, releaseKey ed25519.PublicKey, builder ed25519.PrivateKey, release VerifiedRelease, source, sourceSHA string) processOrigin {
	t.Helper()
	workdir := t.TempDir()
	archive, err := zip.OpenReader(source)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	if len(archive.File) != 1 || archive.File[0].Name != "main.go" || fixtureDigest(t, source) != sourceSHA {
		t.Fatal("unexpected fixture archive")
	}
	entry, err := archive.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer entry.Close()
	data, err := io.ReadAll(entry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "main.go"), data, 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(workdir, executableName("runtime"))
	build := exec.Command(filepath.Join(runtime.GOROOT(), "bin", executableName("go")), "build", "-trimpath", "-o", binary, "main.go")
	build.Dir, build.Env = workdir, append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build signed source executable: %v\n%s", err, out)
	}
	attest := exec.Command(tools.attest, "-release", release.ID, "-source", source, "-executable", binary)
	attest.Env = append(os.Environ(), "EVOLVER_PROVIDER_REGISTRY_URL="+registry, "EVOLVER_PROVIDER_REGISTRY_TOKEN=",
		"EVOLVER_PROVIDER_RELEASE_PUBLIC_KEY="+base64.StdEncoding.EncodeToString(releaseKey),
		"EVOLVER_BUILD_ATTESTATION_SEED="+base64.StdEncoding.EncodeToString(builder.Seed()))
	statement, err := attest.CombinedOutput()
	if err != nil {
		t.Fatalf("issue build attestation: %v\n%s", err, statement)
	}
	file := filepath.Join(workdir, "build.json")
	if err := os.WriteFile(file, statement, 0600); err != nil {
		t.Fatal(err)
	}
	adapter, backend := fixtureAddress(t), fixtureAddress(t)
	for backend == adapter {
		backend = fixtureAddress(t)
	}
	fail := filepath.Join(workdir, "unhealthy")
	configuration, err := json.Marshal(map[string]any{
		"executable": binary, "executable_sha256": fixtureDigest(t, binary), "source_artifact_sha256": sourceSHA,
		"build_attestation": file, "listen": adapter, "backend_url": "http://" + backend,
		"backend_health_path": "/health", "backend_shutdown_path": "/private/stop",
		"environment": map[string]string{"FIXTURE_ADDRESS": backend, "FIXTURE_FAIL": fail},
	})
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(workdir, "origin.json")
	if err := os.WriteFile(config, configuration, 0600); err != nil {
		t.Fatal(err)
	}
	process := exec.Command(tools.origin)
	process.Stdout, process.Stderr = os.Stdout, os.Stderr
	process.Env = append(os.Environ(), "EVOLVER_ORIGIN_CONFIG="+config, "EVOLVER_ORIGIN_PROBE_TOKEN=",
		"EVOLVER_ORIGIN_BACKEND_HEALTH_TOKEN=fixture-token",
		"EVOLVER_ORIGIN_BUILD_PUBLIC_KEY="+base64.StdEncoding.EncodeToString(builder.Public().(ed25519.PublicKey)))
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() { _ = process.Wait(); close(stopped) }()
	client := &http.Client{Timeout: time.Second}
	t.Cleanup(func() {
		request, _ := http.NewRequest(http.MethodPost, "http://"+backend+"/private/stop", nil)
		request.Header.Set("Authorization", "Bearer fixture-token")
		if response, err := client.Do(request); err == nil {
			response.Body.Close()
		}
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
			_ = process.Process.Kill()
			<-stopped
		}
	})
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		select {
		case <-stopped:
			t.Fatal("staged origin stopped before verifying readiness")
		default:
		}
		response, err := client.Get("http://" + adapter + "/ready")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return processOrigin{"http://" + adapter, fail}
			}
		}
	}
	t.Fatal("staged runtime did not become ready")
	return processOrigin{}
}

func fixtureAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}
