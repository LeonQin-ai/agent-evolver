package deployment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type platformClient struct {
	url   *url.URL
	token string
	http  *http.Client
}

func newPlatform(raw, token string) (platformClient, error) {
	return newAPIClient(raw, token, true)
}

func newAPIClient(raw, token string, tokenRequired bool) (platformClient, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && (u.Scheme != "http" || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1"))) {
		return platformClient{}, errors.New("platform URL must use HTTPS or loopback HTTP")
	}
	if ((tokenRequired || token != "") && len(token) < 32) || strings.IndexFunc(token, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return platformClient{}, errors.New("platform token must contain at least 32 visible ASCII bytes")
	}
	return platformClient{
		url: u, token: token,
		http: &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

type platformTransition struct {
	DeploymentID   int64  `json:"deployment_id"`
	OperationID    string `json:"operation_id"`
	Candidate      string `json:"candidate"`
	Baseline       string `json:"baseline"`
	ExpectedPhase  phase  `json:"expected_phase"`
	TargetPhase    phase  `json:"target_phase"`
	UserTrafficBPS int    `json:"user_traffic_bps"`
}

func (p platformClient) transition(ctx context.Context, rollout rollout) error {
	traffic := map[phase]int{shadow: 0, canary: 500, stable: 10000, rolledBack: 0}
	operationID := fmt.Sprintf("%d-%d", rollout.ID, rollout.Version)
	body := platformTransition{
		DeploymentID:   rollout.ID,
		OperationID:    operationID,
		Candidate:      rollout.Candidate,
		Baseline:       rollout.Baseline,
		ExpectedPhase:  rollout.Phase,
		TargetPhase:    rollout.Target,
		UserTrafficBPS: traffic[rollout.Target],
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url.JoinPath("v1", "evolver", "transitions").String(), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", operationID)
	var response struct {
		OperationID string `json:"operation_id"`
		Phase       phase  `json:"phase"`
	}
	if err := p.do(req, &response); err != nil {
		return err
	}
	if response.OperationID != operationID || response.Phase != rollout.Target {
		return errors.New("platform transition acknowledgement mismatch")
	}
	return nil
}

type health struct {
	Candidate     string    `json:"candidate"`
	Phase         phase     `json:"phase"`
	WindowStart   time.Time `json:"window_start"`
	ObservedAt    time.Time `json:"observed_at"`
	Readiness     *bool     `json:"ready"`
	Samples       *int64    `json:"samples"`
	ErrorBPS      *int64    `json:"error_bps"`
	P95MS         *int64    `json:"p95_ms"`
	BaselineP95MS *int64    `json:"baseline_p95_ms"`
}

func (p platformClient) health(ctx context.Context, rollout rollout) (health, error) {
	var response health
	endpoint := p.url.JoinPath("v1", "evolver", "deployments", strconv.FormatInt(rollout.ID, 10), "health")
	query := endpoint.Query()
	query.Set("since", rollout.PhaseSince.UTC().Format(time.RFC3339Nano))
	endpoint.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return response, err
	}
	if err := p.do(req, &response); err != nil {
		return response, err
	}
	return response, nil
}

func (p platformClient) do(req *http.Request, response any) error {
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	req.Header.Set("Accept", "application/json")
	result, err := p.http.Do(req)
	if err != nil {
		return errors.New("platform request unavailable")
	}
	defer result.Body.Close()
	if result.StatusCode != http.StatusOK {
		return fmt.Errorf("platform returned HTTP %d", result.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(result.Body, 8193))
	if err != nil || len(raw) > 8192 {
		return errors.New("platform response exceeds read limit or is incomplete")
	}
	if err := json.Unmarshal(raw, response); err != nil {
		return errors.New("invalid platform response")
	}
	return nil
}
