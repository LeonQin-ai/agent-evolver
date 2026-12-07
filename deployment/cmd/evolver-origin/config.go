package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"agent-evolver/deployment"
)

type config struct {
	Executable           string            `json:"executable"`
	ExecutableSHA256     string            `json:"executable_sha256"`
	SourceArtifactSHA256 string            `json:"source_artifact_sha256"`
	BuildAttestation     string            `json:"build_attestation"`
	Args                 []string          `json:"args"`
	WorkingDirectory     string            `json:"working_directory"`
	BackendURL           string            `json:"backend_url"`
	BackendHealthPath    string            `json:"backend_health_path"`
	BackendShutdownPath  string            `json:"backend_shutdown_path"`
	Listen               string            `json:"listen"`
	Environment          map[string]string `json:"environment"`
	InheritEnvironment   []string          `json:"inherit_environment"`
}

func (c config) verifyBuildAttestation(pinned string) (*deployment.BuildAttestation, error) {
	if c.BuildAttestation == "" && pinned == "" {
		return nil, nil
	}
	public, err := base64.StdEncoding.Strict().DecodeString(pinned)
	if c.BuildAttestation == "" || err != nil || len(public) != ed25519.PublicKeySize {
		return nil, errors.New("origin build attestation requires the attestation file and EVOLVER_ORIGIN_BUILD_PUBLIC_KEY")
	}
	file, err := os.Open(c.BuildAttestation)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const max = 4096
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > max {
		return nil, errors.New("origin build attestation must be a regular file of at most 4 KiB")
	}
	decoder := json.NewDecoder(io.LimitReader(file, max+1))
	decoder.DisallowUnknownFields()
	var proof deployment.BuildAttestation
	if decoder.Decode(&proof) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid origin build attestation")
	}
	if err := proof.Verify(public, proof.Manifest.ReleaseID, c.SourceArtifactSHA256, c.ExecutableSHA256); err != nil {
		return nil, err
	}
	if proof.Manifest.Target != runtime.GOOS+"/"+runtime.GOARCH {
		return nil, errors.New("origin build attestation target does not match the runtime platform")
	}
	return &proof, nil
}

var (
	shaPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	envPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func readConfig(path string) (config, error) {
	var cfg config
	if path == "" {
		return cfg, errors.New("EVOLVER_ORIGIN_CONFIG is required")
	}
	file, err := os.Open(path)
	if err != nil {
		return cfg, err
	}
	defer file.Close()
	const max = 64 << 10
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > max {
		return cfg, errors.New("origin configuration must be a regular file of at most 64 KiB")
	}
	decoder := json.NewDecoder(io.LimitReader(file, max+1))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cfg) != nil || decoder.Decode(new(any)) != io.EOF {
		return cfg, errors.New("invalid origin configuration")
	}
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:18080"
	}
	return cfg, nil
}

func (c config) backendSettings() (*url.URL, *url.URL, *url.URL, error) {
	if c.Executable == "" || !shaPattern.MatchString(c.ExecutableSHA256) || !shaPattern.MatchString(c.SourceArtifactSHA256) {
		return nil, nil, nil, errors.New("executable and both lowercase SHA-256 digests are required")
	}
	if err := validateLoopback(c.Listen); err != nil {
		return nil, nil, nil, fmt.Errorf("origin listen: %w", err)
	}
	backend, err := url.Parse(c.BackendURL)
	if err != nil || (backend.Scheme != "http" && backend.Scheme != "https") || backend.User != nil ||
		backend.RawQuery != "" || backend.ForceQuery || backend.Fragment != "" ||
		(backend.Path != "" && backend.Path != "/") || backend.RawPath != "" {
		return nil, nil, nil, errors.New("backend must be an HTTP(S) origin URL")
	}
	if err := validateLoopback(backend.Host); err != nil {
		return nil, nil, nil, fmt.Errorf("backend: %w", err)
	}
	health, err := endpoint(backend, c.BackendHealthPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("backend health: %w", err)
	}
	var shutdown *url.URL
	if c.BackendShutdownPath != "" {
		shutdown, err = endpoint(backend, c.BackendShutdownPath)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("backend shutdown: %w", err)
		}
		if shutdown.Path == "/" || shutdown.Path == health.Path {
			return nil, nil, nil, errors.New("backend shutdown path must differ from the root and health paths")
		}
	}
	return backend, health, shutdown, nil
}

func validateLoopback(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("address must use a loopback IP and an explicit port")
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNumber == 0 {
		return errors.New("address port must be between 1 and 65535")
	}
	return nil
}

func endpoint(base *url.URL, route string) (*url.URL, error) {
	parsed, err := url.Parse(route)
	if err != nil || strings.HasPrefix(route, "//") || !strings.HasPrefix(route, "/") ||
		parsed.IsAbs() || parsed.Host != "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.ForceQuery || parsed.Fragment != "" || parsed.RawPath != "" ||
		strings.ContainsAny(parsed.Path, "\\") {
		return nil, errors.New("use an absolute HTTP path without query or escaped segments")
	}
	return base.ResolveReference(parsed), nil
}

func childEnvironment(cfg config) ([]string, error) {
	return environmentWithLookup(cfg.Environment, cfg.InheritEnvironment, os.LookupEnv)
}

func environmentWithLookup(explicit map[string]string, inherited []string, lookup func(string) (string, bool)) ([]string, error) {
	values := make(map[string]string, len(explicit)+len(inherited))
	for _, name := range inherited {
		if !envPattern.MatchString(name) {
			return nil, errors.New("invalid inherited environment variable name")
		}
		if value, ok := lookup(name); ok {
			values[name] = value
		}
	}
	for name, value := range explicit {
		if !envPattern.MatchString(name) {
			return nil, errors.New("invalid configured environment variable name")
		}
		values[name] = value
	}
	result := make([]string, 0, len(values))
	names := make(map[string]bool, len(values))
	for name, value := range values {
		canonical := strings.ToUpper(name)
		if names[canonical] || strings.ContainsRune(value, 0) {
			return nil, errors.New("duplicate environment variable name or invalid environment value")
		}
		names[canonical] = true
		result = append(result, name+"="+value)
	}
	sort.Strings(result)
	return result, nil
}
