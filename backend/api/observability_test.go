package api

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"sb-proxy/backend/services"
)

func TestObservabilityAuthenticatedSnapshotAndStream(t *testing.T) {
	handler := newTestHandler(t, nil)
	observer := services.NewObservability(handler.db, handler.singBoxService)
	t.Cleanup(func() {
		if err := observer.Close(); err != nil {
			t.Error(err)
		}
	})
	router := gin.New()
	protected := router.Group("/protected")
	protected.Use(handler.AuthMiddleware())
	handler.RegisterObservabilityRoutes(protected, observer)
	protected.POST("/logout", handler.Logout)
	server := httptest.NewServer(router)
	defer server.Close()
	for _, resource := range []string{"connections", "connections/stream", "logs", "logs/settings", "logs/traffic"} {
		res, err := server.Client().Get(server.URL + "/protected/" + resource)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: %d", resource, res.StatusCode)
		}
	}
	send := func(ctx context.Context, method, path, token string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, server.URL+"/protected/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	token, _, err := createTestAdminSession(t, handler)
	if err != nil {
		t.Fatal(err)
	}
	res := send(t.Context(), "GET", "connections", token)
	var snap services.ConnectionSnapshot
	err = json.NewDecoder(res.Body).Decode(&snap)
	res.Body.Close()
	if err != nil || snap.Routes == nil || snap.Up != nil {
		t.Fatalf("empty snapshot %+v %v", snap, err)
	}
	for _, action := range []string{"logout", "expire", "generation"} {
		t.Run(action, func(t *testing.T) {
			token, _, err := createTestAdminSession(t, handler)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			stream := send(ctx, "GET", "connections/stream", token)
			defer stream.Body.Close()
			reader := bufio.NewReader(stream.Body)
			event, err := reader.ReadString('\n')
			if err != nil || event != "event: error\n" {
				t.Fatalf("SSE event %q %v", event, err)
			}
			data, err := reader.ReadString('\n')
			var failure struct{ Error string }
			if err != nil || json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &failure) != nil || failure.Error == "" {
				t.Fatalf("SSE error frame: %q, %v", data, err)
			}
			if _, err = reader.ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			switch action {
			case "logout":
				loggedOut := send(ctx, "POST", "logout", token)
				loggedOut.Body.Close()
				if loggedOut.StatusCode != http.StatusOK {
					t.Fatal(loggedOut.Status)
				}
			case "expire":
				_, err = handler.db.Exec("UPDATE admin_sessions SET expires_at=0 WHERE token_hash=?", hashSessionToken(token))
			case "generation":
				_, err = handler.db.Exec("UPDATE settings SET auth_generation=auth_generation+1 WHERE singleton_key=1")
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("revoked stream still readable: %v", err)
			}
		})
	}
}

func TestTrafficIncludeBucketsParameter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		query    string
		wantOmit bool
		wantErr  bool
	}{
		{query: "", wantOmit: false},
		{query: "include_buckets=", wantOmit: false},
		{query: "include_buckets=true", wantOmit: false},
		{query: "include_buckets=1", wantOmit: false},
		{query: "include_buckets=false", wantOmit: true},
		{query: "include_buckets=0", wantOmit: true},
		{query: "include_buckets=%20false%20", wantOmit: true},
		{query: "include_buckets=abc", wantErr: true},
		{query: "include_buckets=%20", wantErr: true},
	} {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		target := "/api/logs/traffic"
		if tc.query != "" {
			target += "?" + tc.query
		}
		ctx.Request = httptest.NewRequest(http.MethodGet, target, nil)
		filter, err := logFilter(ctx)
		if (err != nil) != tc.wantErr {
			t.Fatalf("query=%q: err=%v, wantErr=%t", tc.query, err, tc.wantErr)
		}
		if !tc.wantErr && filter.OmitBuckets != tc.wantOmit {
			t.Fatalf("query=%q: OmitBuckets=%t, want=%t", tc.query, filter.OmitBuckets, tc.wantOmit)
		}
	}

	handler := newTestHandler(t, nil)
	observer := services.NewObservability(handler.db, handler.singBoxService)
	if err := observer.Save(t.Context(), services.LogSettingsInput{
		LogSettings: services.LogSettings{Enabled: true, MinLevel: "WARN", StoreMode: "local_sqlite", RemoteDriver: "postgres", Days: 1, MaxMB: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := observer.Close(); err != nil {
		t.Fatal(err)
	}

	logsPath := filepath.Join(filepath.Dir(handler.singBoxService.ConfigPath()), "logs.db")
	logsDB, err := sql.Open("sqlite", logsPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := logsDB.Exec(
		`INSERT INTO traffic_buckets (bucket_ts,path_key,client_ip,inbound_port,inbound_node_name,route_id,outbound_node_id,outbound_node_name,policy_member_name,upload_bytes,download_bytes)
		 VALUES (1700000040,'0000000000000000000000000000000000000000000000000000000000000001','127.0.0.1',30001,'in','route-1',1,'out','',100,200)`,
	); err != nil {
		logsDB.Close()
		t.Fatal(err)
	}
	if err := logsDB.Close(); err != nil {
		t.Fatal(err)
	}

	observer = services.NewObservability(handler.db, handler.singBoxService)
	if err := observer.Restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := observer.Close(); err != nil {
			t.Error(err)
		}
	})

	router := gin.New()
	protected := router.Group("/protected")
	protected.Use(handler.AuthMiddleware())
	handler.RegisterObservabilityRoutes(protected, observer)
	token, _, err := createTestAdminSession(t, handler)
	if err != nil {
		t.Fatal(err)
	}

	requestTraffic := func(query string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/protected/logs/traffic"+query, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range []struct {
		query       string
		wantBuckets int
	}{
		{query: "", wantBuckets: 1},
		{query: "?include_buckets=true", wantBuckets: 1},
		{query: "?include_buckets=false", wantBuckets: 0},
	} {
		rec := requestTraffic(tc.query)
		if rec.Code != http.StatusOK {
			t.Fatalf("query=%q: status=%d body=%s", tc.query, rec.Code, rec.Body.String())
		}
		var report struct {
			Persisted bool              `json:"persisted"`
			Total     int64             `json:"total_bytes"`
			Items     []json.RawMessage `json:"items"`
			Buckets   []json.RawMessage `json:"buckets"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
			t.Fatalf("query=%q: decode error=%v", tc.query, err)
		}
		if !report.Persisted || report.Total != 300 || len(report.Items) != 1 || len(report.Buckets) != tc.wantBuckets {
			t.Fatalf("query=%q: unexpected report %+v", tc.query, report)
		}
	}

	bad := requestTraffic("?include_buckets=abc")
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid include_buckets status=%d want=400 body=%s", bad.Code, bad.Body.String())
	}
}
