package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type lightAgent struct {
	endpoint *url.URL
	source   string
	token    string
	client   *http.Client
}

func newLightAgent(base, source, token string) (*lightAgent, error) {
	if base == "" {
		return nil, nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && (u.Scheme != "http" || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1"))) {
		return nil, errors.New("LIGHT_AGENT_URL must use HTTPS or loopback HTTP")
	}
	if !identifier.MatchString(source) {
		return nil, errors.New("LIGHT_AGENT_SOURCE must be a stable instance identifier")
	}
	u = u.JoinPath("v1", "trace", "history")
	u.RawQuery = "limit=100"
	return &lightAgent{u, source, token, &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

type lightAgentRecord struct {
	ID        *int64          `json:"id"`
	Timestamp json.RawMessage `json:"ts"`
	Status    string          `json:"status"`
	Spans     []struct {
		ID     *int64 `json:"id"`
		Name   string `json:"name"`
		Status int    `json:"status"`
	} `json:"spans"`
}

func (a *lightAgent) fetch(ctx context.Context) ([]trace, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	response, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Light Agent trace HTTP status %d", response.StatusCode)
	}
	const maxBytes = 32 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, errors.New("Light Agent trace response exceeds size limit")
	}
	var records []lightAgentRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, err
	}
	rows := make([]trace, 0, len(records))
	for _, r := range records {
		if r.ID == nil || *r.ID < 0 || len(r.Timestamp) == 0 || string(r.Timestamp) == "null" {
			continue
		}
		identity := a.source + "\x00" + strconv.FormatInt(*r.ID, 10) + "\x00" + string(r.Timestamp)
		for _, span := range r.Spans {
			if span.Name != "evolver.file_read.retry" || span.ID == nil || *span.ID <= 0 ||
				(span.Status != -1 && span.Status != 1) {
				continue
			}
			recovered := span.Status == 1
			digest := sha256.Sum256([]byte(identity + "\x00retry\x00" + strconv.FormatInt(*span.ID, 10)))
			rows = append(rows, trace{ID: fmt.Sprintf("la-%x", digest), Category: "tool", RetrySucceeded: &recovered})
		}
		var category string
		switch r.Status {
		case "DONE":
			category = "completed"
		case "TIMEOUT":
			category = "timeout"
		case "FAILED":
			category = "runtime"
			for _, span := range r.Spans {
				if span.Status != -1 {
					continue
				}
				if span.Name == "llm.plan" {
					category = "planning"
				}
				if strings.HasPrefix(span.Name, "tool.") {
					category = "tool"
				}
			}
		default:
			continue
		}
		digest := sha256.Sum256([]byte(identity + "\x00" + r.Status))
		rows = append(rows, trace{ID: fmt.Sprintf("la-%x", digest), Category: category, Succeeded: r.Status == "DONE"})
	}
	return rows, nil
}

func (a *lightAgent) collect(ctx context.Context, e engine) error {
	rows, err := a.fetch(ctx)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, e.db, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		for _, row := range rows {
			batch.Queue(`INSERT INTO evolution_trace(id,category,succeeded,retry_succeeded) VALUES ($1,$2,$3,$4)
                ON CONFLICT(id) DO NOTHING`, row.ID, row.Category, row.Succeeded, row.RetrySucceeded)
		}
		if batch.Len() == 0 {
			return nil
		}
		return tx.SendBatch(ctx, batch).Close()
	})
}

func (a *lightAgent) poll(ctx context.Context, e engine) {
	ticks := time.NewTicker(30 * time.Second)
	defer ticks.Stop()
	for ctx.Err() == nil {
		call, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := a.collect(call, e)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("Light Agent trace collection: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
		}
	}
}
