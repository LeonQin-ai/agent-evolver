package controlplane

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPaginationDetectsLegacyPrefixResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"id":1,"status":"DONE","ts":1000,"spans":[]}]`)
	}))
	defer server.Close()
	adapter, err := newLightAgent(server.URL, "legacy", "")
	if err != nil {
		t.Fatal(err)
	}
	page, err := adapter.fetchPage(context.Background(), "")
	if !errors.Is(err, errLegacyTraceHistory) || len(page.Records) != 1 {
		t.Fatalf("expected legacy array detection, got %+v %v", page, err)
	}
}

func TestLightAgentHistory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/trace/history" || r.URL.Query().Get("limit") != "100" ||
			r.Header.Get("Authorization") != "Bearer example" {
			http.Error(w, "unexpected request", 400)
			return
		}
		io.WriteString(w, `[
		  {"id":0,"status":"FAILED","ts":1000,"spans":[{"name":"tool.call","status":-1,"command":"private"}]},
		  {"id":1,"status":"TIMEOUT","ts":2000,"spans":[]},
		  {"id":2,"status":"DONE","ts":3000,"spans":[{"id":12,"name":"evolver.file_read.retry","status":1}]},
		  {"id":3,"status":"CANCELLED","ts":4000,"spans":[{"id":13,"name":"evolver.file_read.retry","status":-1},
		  {"id":14,"name":"evolver.file_read.retry","status":0}]}
		]`)
	}))
	defer server.Close()
	adapter, err := newLightAgent(server.URL, "local", "example")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := adapter.fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 || rows[0].Category != "tool" || rows[1].Category != "timeout" ||
		!rows[3].Succeeded || rows[0].RetrySucceeded != nil ||
		rows[2].Category != "tool" || rows[2].Succeeded || rows[2].RetrySucceeded == nil || !*rows[2].RetrySucceeded ||
		rows[4].RetrySucceeded == nil || *rows[4].RetrySucceeded || rows[2].TrustedEvidence {
		t.Fatalf("unexpected normalized evidence: %+v", rows)
	}
	repeated, err := adapter.fetch(context.Background())
	if err != nil || len(repeated) != len(rows) || repeated[0].ID != rows[0].ID {
		t.Fatalf("trace IDs are not stable: %+v, %v", repeated, err)
	}
}
