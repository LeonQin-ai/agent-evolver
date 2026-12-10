package controlplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
)

var sandboxTokenPattern = regexp.MustCompile("^[A-Za-z0-9_-]{32,256}$")

func sandboxEndpoint(base string) (*url.URL, error) {
	endpoint, err := approvedURL(base, true)
	if err != nil || endpoint.RawQuery != "" || endpoint.ForceQuery {
		return nil, errors.New("sandbox_url must be an HTTPS or loopback HTTP gateway base URL")
	}
	return endpoint.JoinPath("v1", "sandbox", "run"), nil
}

func remoteSandbox(ctx context.Context, base, token, archive string) ([]byte, error) {
	endpoint, err := sandboxEndpoint(base)
	if err != nil {
		return nil, err
	}
	if !sandboxTokenPattern.MatchString(token) {
		return nil, errors.New("EVOLVER_SANDBOX_TOKEN must have 32 to 256 Base64URL characters")
	}
	file, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() || stat.Size() <= 0 || stat.Size() > maxArchiveBytes {
		return nil, errors.New("invalid sandbox archive size or type")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), io.NewSectionReader(file, 0, stat.Size()))
	if err != nil {
		return nil, err
	}
	request.ContentLength = stat.Size()
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/x-tar")
	request.Header.Set("Accept", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("sandbox gateway request: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sandbox gateway HTTP %d", response.StatusCode)
	}
	const limit = 512 << 10
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("sandbox response exceeds size limit")
	}
	return data, nil
}
