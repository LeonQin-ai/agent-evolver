package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	githubReleaseRepositoryEnv = "EVOLVER_GITHUB_RELEASE_REPOSITORY"
	githubReleaseTokenEnv      = "EVOLVER_GITHUB_RELEASE_TOKEN"
)

var githubRepository = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,37}[A-Za-z0-9])?/[A-Za-z0-9._-]{1,100}$`)
var githubToken = regexp.MustCompile(`^[[:graph:]]+$`)

// Dispatch only for the approved candidate after both local registry writes.
// The workflow has a separate credential for publishing its verified assets.
func dispatchGitHubRelease(ctx context.Context, sourceID string) (bool, error) {
	repository, token := os.Getenv(githubReleaseRepositoryEnv), os.Getenv(githubReleaseTokenEnv)
	if repository == "" && token == "" {
		return false, nil
	}
	err := sendGitHubReleaseDispatch(ctx, nil, repository, token, sourceID)
	return err == nil, err
}

func sendGitHubReleaseDispatch(ctx context.Context, transport http.RoundTripper, repository, token, sourceID string) error {
	_, name, _ := strings.Cut(repository, "/")
	if !githubRepository.MatchString(repository) || name == "." || name == ".." {
		return errors.New(githubReleaseRepositoryEnv + " must be a GitHub owner/name")
	}
	if len(token) > 4096 || !githubToken.MatchString(token) {
		return errors.New(githubReleaseTokenEnv + " must be a valid GitHub Actions dispatch token")
	}
	if !sha256ID.MatchString(sourceID) {
		return errors.New("invalid GitHub release source ID")
	}

	payload, err := json.Marshal(struct {
		Ref              string            `json:"ref"`
		Inputs           map[string]string `json:"inputs"`
		ReturnRunDetails bool              `json:"return_run_details"`
	}{"main", map[string]string{"source_id": sourceID, "publish": "true"}, false})
	if err != nil {
		return err
	}
	endpoint := "https://api.github.com/repos/" + repository + "/actions/workflows/evolved-release.yml/dispatches"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := &http.Client{
		Transport: transport,
		Timeout:   15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return errors.New("GitHub workflow dispatch timed out")
		}
		return errors.New("GitHub workflow dispatch request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("GitHub workflow dispatch returned HTTP %d", resp.StatusCode)
	}
	return nil
}
