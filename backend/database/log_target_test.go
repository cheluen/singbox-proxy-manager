package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/tursodatabase/libsql-client-go/libsql"
)

const testTursoLogTimeout = 125 * time.Millisecond

type tursoLogDeadlineProbe struct {
	mu        sync.Mutex
	deadlines []time.Time
}

func (probe *tursoLogDeadlineProbe) RoundTrip(req *http.Request) (*http.Response, error) {
	deadline, _ := req.Context().Deadline()
	probe.mu.Lock()
	probe.deadlines = append(probe.deadlines, deadline)
	probe.mu.Unlock()
	return http.DefaultTransport.RoundTrip(req)
}

func (probe *tursoLogDeadlineProbe) snapshot() []time.Time {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	return slices.Clone(probe.deadlines)
}

func TestLibSQLLogTargetIsolation(t *testing.T) {
	originalClient := http.DefaultClient
	if originalClient.Transport != nil {
		t.Fatalf("default HTTP transport was replaced with %T", originalClient.Transport)
	}
	probe := &tursoLogDeadlineProbe{}
	client := &http.Client{Transport: probe}
	http.DefaultClient = client
	t.Cleanup(func() { http.DefaultClient = originalClient })

	address := newTursoLogPipeline(t, func(w http.ResponseWriter, _ *http.Request, _, _ string) {
		writeTursoLogResult(w, "")
	})
	primary := sql.OpenDB(newTursoLogTestConnector(t, address))
	defer primary.Close()
	logs, err := OpenLogTarget(t.Context(), DialectTurso, address, "")
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()

	for _, test := range []struct {
		name    string
		db      *sql.DB
		timeout time.Duration
	}{
		{"primary", primary, 0},
		{"log default", logs, 0},
		{"log shorter caller deadline", logs, 2 * time.Second},
		{"log longer caller deadline", logs, 10 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			var callerDeadline time.Time
			if test.timeout != 0 {
				callerDeadline = time.Now().Add(test.timeout)
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, callerDeadline)
				defer cancel()
			}
			before, requestCount := time.Now(), len(probe.snapshot())
			var value int
			if err := test.db.QueryRowContext(ctx, "SELECT 1").Scan(&value); err != nil || value != 1 {
				t.Fatalf("query returned %d, %v", value, err)
			}
			deadlines := probe.snapshot()
			if len(deadlines) != requestCount+1 {
				t.Fatalf("query sent %d requests", len(deadlines)-requestCount)
			}
			deadline := deadlines[requestCount]
			if test.db == logs && callerDeadline.IsZero() {
				if deadline.Before(before.Add(4*time.Second)) || deadline.After(time.Now().Add(4*time.Second)) {
					t.Fatalf("log deadline %v is not four seconds after query start", deadline)
				}
			} else if !deadline.Equal(callerDeadline) {
				t.Fatalf("request deadline = %v, want %v", deadline, callerDeadline)
			}
		})
	}
	if http.DefaultClient != client || client.Transport != probe {
		t.Fatal("opening and using a log target changed the default HTTP client")
	}
}

func TestLibSQLLogTargetPing(t *testing.T) {
	t.Run("HTTP 503", func(t *testing.T) {
		address := newTursoLogPipeline(t, func(w http.ResponseWriter, _ *http.Request, _, _ string) {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		})
		db, err := OpenLogTarget(t.Context(), DialectTurso, address, "")
		if err == nil {
			db.Close()
			t.Fatal("OpenLogTarget accepted HTTP 503")
		}
	})
	t.Run("timeout", func(t *testing.T) {
		address, canceled := newHangingTursoLogPipeline(t, "SELECT 1", "")
		db := sql.OpenDB(tursoLogConnector{newTursoLogTestConnector(t, address), testTursoLogTimeout})
		defer db.Close()
		requireTursoLogCancellation(t, db.PingContext(t.Context()), canceled)
	})
}

func TestLibSQLLogTargetRequestTimeouts(t *testing.T) {
	const query = "SELECT ?"
	for _, test := range []struct {
		name, statement string
		run             func(context.Context, *sql.DB, *sql.Stmt) error
	}{
		{"exec", query, func(ctx context.Context, db *sql.DB, _ *sql.Stmt) error {
			_, err := db.ExecContext(ctx, query, 1)
			return err
		}},
		{"query", query, func(ctx context.Context, db *sql.DB, _ *sql.Stmt) error {
			var value int
			return db.QueryRowContext(ctx, query, 1).Scan(&value)
		}},
		{"prepared exec", query, func(ctx context.Context, _ *sql.DB, stmt *sql.Stmt) error {
			_, err := stmt.ExecContext(ctx, 1)
			return err
		}},
		{"prepared query", query, func(ctx context.Context, _ *sql.DB, stmt *sql.Stmt) error {
			var value int
			return stmt.QueryRowContext(ctx, 1).Scan(&value)
		}},
		{"prepared exec without context", query, func(_ context.Context, _ *sql.DB, stmt *sql.Stmt) error {
			_, err := stmt.Exec(1)
			return err
		}},
		{"prepared query without context", query, func(_ context.Context, _ *sql.DB, stmt *sql.Stmt) error {
			var value int
			return stmt.QueryRow(1).Scan(&value)
		}},
		{"begin without context", "BEGIN", func(_ context.Context, db *sql.DB, _ *sql.Stmt) error {
			_, err := db.Begin()
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			address, canceled := newHangingTursoLogPipeline(t, test.statement, "")
			db := sql.OpenDB(tursoLogConnector{newTursoLogTestConnector(t, address), testTursoLogTimeout})
			defer db.Close()
			stmt, err := db.PrepareContext(t.Context(), query)
			if err != nil {
				t.Fatal(err)
			}
			defer stmt.Close()
			requireTursoLogCancellation(t, test.run(t.Context(), db, stmt), canceled)
		})
	}
}

func TestLibSQLLogTargetTransactionTimeouts(t *testing.T) {
	for _, test := range []struct {
		statement string
		finish    func(*sql.Tx) error
	}{
		{"COMMIT", (*sql.Tx).Commit},
		{"ROLLBACK", (*sql.Tx).Rollback},
	} {
		t.Run(test.statement, func(t *testing.T) {
			address, canceled := newHangingTursoLogPipeline(t, test.statement, "log-transaction")
			db := sql.OpenDB(tursoLogConnector{newTursoLogTestConnector(t, address), testTursoLogTimeout})
			db.SetMaxIdleConns(0)
			defer db.Close()
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			requireTursoLogCancellation(t, test.finish(tx), canceled)
		})
	}
}

func newTursoLogTestConnector(t *testing.T, address string) driver.Connector {
	t.Helper()
	connector, err := libsql.NewConnector(address)
	if err != nil {
		t.Fatal(err)
	}
	return connector
}

func newTursoLogPipeline(t *testing.T, handle func(http.ResponseWriter, *http.Request, string, string)) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/v2/pipeline" {
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
			return
		}
		var pipeline struct {
			Baton    string `json:"baton"`
			Requests []struct {
				Type string `json:"type"`
				Stmt struct {
					SQL string `json:"sql"`
				} `json:"stmt"`
			} `json:"requests"`
		}
		body, err := io.ReadAll(req.Body)
		if err != nil || json.Unmarshal(body, &pipeline) != nil || len(pipeline.Requests) != 1 {
			t.Errorf("invalid pipeline request: %s (%v)", body, err)
			http.Error(w, "invalid pipeline request", http.StatusBadRequest)
			return
		}
		request := pipeline.Requests[0]
		if request.Type == "close" {
			_, _ = io.WriteString(w, `{"results":[{"type":"ok","response":{"type":"close"}}]}`)
			return
		}
		handle(w, req, request.Stmt.SQL, pipeline.Baton)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func writeTursoLogResult(w http.ResponseWriter, baton string) {
	_, _ = fmt.Fprintf(w, `{"baton":%q,"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[{"name":"value","decltype":"INTEGER"}],"rows":[[{"type":"integer","value":"1"}]],"affected_row_count":1}}}]}`, baton)
}

func newHangingTursoLogPipeline(t *testing.T, statement, baton string) (string, <-chan error) {
	t.Helper()
	canceled := make(chan error, 1)
	address := newTursoLogPipeline(t, func(w http.ResponseWriter, req *http.Request, sql, requestBaton string) {
		if baton != "" && sql == "BEGIN" && requestBaton == "" {
			writeTursoLogResult(w, baton)
			return
		}
		if sql != statement || requestBaton != baton {
			t.Errorf("unexpected statement %q or baton %q", sql, requestBaton)
			http.Error(w, "unexpected statement or baton", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-req.Context().Done():
			select {
			case canceled <- req.Context().Err():
			default:
				t.Errorf("repeated request for %q", sql)
			}
		case <-time.After(time.Second):
			t.Errorf("HTTP request for %q was not canceled", sql)
		}
	})
	return address, canceled
}

func requireTursoLogCancellation(t *testing.T, err error, canceled <-chan error) {
	t.Helper()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("operation returned %v, want deadline exceeded", err)
	}
	select {
	case err := <-canceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("HTTP request context returned %v, want canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("upstream HTTP request did not observe cancellation")
	}
}
