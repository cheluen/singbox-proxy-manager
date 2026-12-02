package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"sb-proxy/backend/models"
	"sb-proxy/backend/services"

	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
)

func useRealSingBoxForChecks(t *testing.T) {
	t.Helper()
	realBinary := os.Getenv("SINGBOX_TEST_BINARY")
	if realBinary == "" {
		t.Skip("SINGBOX_TEST_BINARY not set")
	}

	wrapper := filepath.Join(t.TempDir(), "sing-box-check-wrapper")
	script := `#!/bin/sh
if [ "$1" = "check" ]; then
  exec "$REAL_SINGBOX_BINARY" "$@"
fi
sleep 300
`
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write sing-box wrapper: %v", err)
	}
	t.Setenv("REAL_SINGBOX_BINARY", realBinary)
	t.Setenv("SINGBOX_BINARY", wrapper)
	t.Setenv("SINGBOX_ENV_ALLOWLIST", "REAL_SINGBOX_BINARY")
}

// newTestHandler builds a handler with in-memory sqlite and stubbed proxy checker.
func newTestHandler(t *testing.T, checker func(string, string, string) (*services.IPInfo, error)) *Handler {
	t.Helper()

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := models.InitDB(db); err != nil {
		t.Fatalf("init db: %v", err)
	}

	// The fake binary must answer `check` quickly (used by config validation)
	// and block on `run` like the real kernel does.
	fakeBinary := filepath.Join(t.TempDir(), "fake-sing-box")
	if err := os.WriteFile(fakeBinary, []byte("#!/bin/sh\nif [ \"$1\" = \"check\" ]; then exit 0; fi\nsleep 300\n"), 0o755); err != nil {
		t.Fatalf("write fake sing-box binary: %v", err)
	}
	t.Setenv("SINGBOX_BINARY", fakeBinary)
	t.Setenv("SBPM_SINGBOX_STARTUP_GRACE", "10ms")
	svc := services.NewSingBoxService(t.TempDir())
	h := NewHandler(db, svc)
	h.skipPortAvailabilityCheck = true
	if checker != nil {
		h.checkProxyIP = func(_ context.Context, proxyAddr, username, password string) (*services.IPInfo, error) {
			return checker(proxyAddr, username, password)
		}
	}
	t.Cleanup(func() {
		_ = svc.Stop()
		_ = db.Close()
	})
	return h
}

func writeTestRuntimeConfig(t *testing.T, service *services.SingBoxService, nodes []models.ProxyNode) {
	t.Helper()
	data, err := service.BuildGlobalConfigContext(context.Background(), nodes)
	if err != nil {
		t.Fatalf("build initial config: %v", err)
	}
	if err := os.WriteFile(service.ConfigPath(), data, 0o600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}
}

func firstTestGroup(t *testing.T, db *sql.DB) models.NodeGroup {
	t.Helper()
	group, err := models.LoadGroup(t.Context(), db, 0)
	if err != nil {
		t.Fatal(err)
	}
	return group
}

func setTestGroupStartPort(t *testing.T, db *sql.DB, port int) {
	t.Helper()
	if _, err := db.Exec("UPDATE node_groups SET start_port = ? WHERE id = ?", port, firstTestGroup(t, db).ID); err != nil {
		t.Fatal(err)
	}
}

func setTestGroupPreserveInboundPorts(t *testing.T, db *sql.DB, groupID int, preserve bool) {
	t.Helper()
	if _, err := db.Exec("UPDATE node_groups SET preserve_inbound_ports = ? WHERE id = ?", preserve, groupID); err != nil {
		t.Fatal(err)
	}
}

func insertTestNode(t *testing.T, db *sql.DB) int {
	t.Helper()
	return insertTestNodeWithPortAndOrder(t, db, "node1", 30001, 0)
}

func insertTestNodeWithPortAndOrder(t *testing.T, db *sql.DB, name string, inboundPort int, sortOrder int) int {
	t.Helper()
	res, err := db.Exec(`
		INSERT INTO proxy_nodes (name, type, config, inbound_port, username, password, sort_order, latency, enabled, group_id)
		VALUES (?, 'ss', '{"server":"example.com","server_port":443,"method":"aes-128-gcm","password":"p"}', ?, 'user', 'pass', ?, 0, 1, ?)
	`, name, models.NullablePort(inboundPort), sortOrder, firstTestGroup(t, db).ID)
	if err != nil {
		t.Fatalf("insert node: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return int(id)
}

func TestCheckNodeIPSuccessUpdatesNode(t *testing.T) {
	gin.SetMode(gin.TestMode)

	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return &services.IPInfo{
			IP:          "1.2.3.4",
			Country:     "Testland",
			CountryCode: "TL",
			City:        "Test City",
			Region:      "Test Region",
			Location:    "Test City, Testland",
			Latency:     123,
			Transport:   "http",
		}, nil
	})

	nodeID := insertTestNode(t, handler.db)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Params = gin.Params{gin.Param{Key: "id", Value: strconv.Itoa(nodeID)}}
	ctx.Request, _ = http.NewRequest(http.MethodPost, "/api/nodes/"+strconv.Itoa(nodeID)+"/check-ip", nil)

	handler.CheckNodeIP(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d", rec.Code)
	}
	var capturedBody map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &capturedBody); err != nil {
		t.Fatalf("parse body: %v", err)
	}
	if capturedBody["ip"] != "1.2.3.4" {
		t.Fatalf("unexpected response ip: %v", capturedBody["ip"])
	}

	var ip, location, countryCode string
	var latency int
	if err := handler.db.QueryRow(`
		SELECT node_ip, location, country_code, latency
		FROM proxy_nodes WHERE id = ?
	`, nodeID).Scan(&ip, &location, &countryCode, &latency); err != nil {
		t.Fatalf("query node: %v", err)
	}
	if ip != "1.2.3.4" || location == "" || countryCode != "TL" || latency != 123 {
		t.Fatalf("unexpected node values: ip=%s location=%s country=%s latency=%d", ip, location, countryCode, latency)
	}
}

func TestCheckNodeIPAlsoPersistsCustomUpstreamResult(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return &services.IPInfo{IP: "203.0.113.20", Location: "Final", CountryCode: "FN", Latency: 80}, nil
	})
	handler.checkUpstreamIP = func(_ context.Context, definition models.ProxyDefinition) (*services.IPInfo, error) {
		if definition.Type != "socks5" || !strings.Contains(definition.Config, "upstream.example.com") {
			t.Fatalf("unexpected upstream definition: %+v", definition)
		}
		return &services.IPInfo{IP: "198.51.100.10", Location: "Upstream", CountryCode: "UP", Latency: 35}, nil
	}
	nodeID := insertTestNode(t, handler.db)
	if _, err := handler.db.Exec(`
		UPDATE proxy_nodes
		SET upstream_mode = 'custom', upstream_type = 'socks5',
		    upstream_config = '{"server":"upstream.example.com","server_port":1080}'
		WHERE id = ?
	`, nodeID); err != nil {
		t.Fatalf("configure custom upstream: %v", err)
	}

	recorder := postJSON(
		t,
		handler.CheckNodeIP,
		http.MethodPost,
		"/api/nodes/"+strconv.Itoa(nodeID)+"/check-ip",
		nil,
		ginParams("id", strconv.Itoa(nodeID)),
	)
	if recorder.Code != http.StatusOK {
		t.Fatalf("check node and upstream: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var payload struct {
		IP       string `json:"ip"`
		Upstream struct {
			IP      string `json:"ip"`
			Latency int    `json:"latency"`
		} `json:"upstream"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode combined check response: %v", err)
	}
	if payload.IP != "203.0.113.20" || payload.Upstream.IP != "198.51.100.10" || payload.Upstream.Latency != 35 {
		t.Fatalf("unexpected combined check response: %+v", payload)
	}

	var upstreamIP, upstreamLocation, upstreamCountry, upstreamError string
	var upstreamLatency int
	if err := handler.db.QueryRow(`
		SELECT upstream_ip, upstream_location, upstream_country_code,
		       upstream_latency, upstream_error
		FROM proxy_nodes WHERE id = ?
	`, nodeID).Scan(&upstreamIP, &upstreamLocation, &upstreamCountry, &upstreamLatency, &upstreamError); err != nil {
		t.Fatalf("query upstream check result: %v", err)
	}
	if upstreamIP != "198.51.100.10" || upstreamLocation != "Upstream" || upstreamCountry != "UP" || upstreamLatency != 35 || upstreamError != "" {
		t.Fatalf("unexpected persisted upstream check: ip=%q location=%q country=%q latency=%d error=%q", upstreamIP, upstreamLocation, upstreamCountry, upstreamLatency, upstreamError)
	}
}

func TestCheckNodeIPReturnsFinalSuccessWhenCustomUpstreamCheckFails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return &services.IPInfo{IP: "203.0.113.21", Location: "Final", Latency: 90}, nil
	})
	handler.checkUpstreamIP = func(context.Context, models.ProxyDefinition) (*services.IPInfo, error) {
		return nil, fmt.Errorf("upstream handshake failed")
	}
	nodeID := insertTestNode(t, handler.db)
	if _, err := handler.db.Exec(`
		UPDATE proxy_nodes
		SET upstream_mode = 'custom', upstream_type = 'socks5',
		    upstream_config = '{"server":"upstream.example.com","server_port":1080}',
		    upstream_ip = '192.0.2.1', upstream_latency = 10
		WHERE id = ?
	`, nodeID); err != nil {
		t.Fatalf("configure custom upstream: %v", err)
	}

	recorder := postJSON(
		t,
		handler.CheckNodeIP,
		http.MethodPost,
		"/api/nodes/"+strconv.Itoa(nodeID)+"/check-ip",
		nil,
		ginParams("id", strconv.Itoa(nodeID)),
	)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "upstream handshake failed") {
		t.Fatalf("final success did not preserve upstream failure detail: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var upstreamIP, upstreamError string
	if err := handler.db.QueryRow("SELECT upstream_ip, upstream_error FROM proxy_nodes WHERE id = ?", nodeID).Scan(&upstreamIP, &upstreamError); err != nil {
		t.Fatalf("query failed upstream result: %v", err)
	}
	if upstreamIP != "" || upstreamError != "upstream handshake failed" {
		t.Fatalf("stale upstream status was not replaced: ip=%q error=%q", upstreamIP, upstreamError)
	}
}

func TestCheckNodeIPHandlesEmptyCheckerResults(t *testing.T) {
	t.Run("final exit", func(t *testing.T) {
		handler := newTestHandler(t, func(string, string, string) (*services.IPInfo, error) {
			return nil, nil
		})
		nodeID := insertTestNode(t, handler.db)
		recorder := postJSON(
			t,
			handler.CheckNodeIP,
			http.MethodPost,
			"/api/nodes/"+strconv.Itoa(nodeID)+"/check-ip",
			nil,
			ginParams("id", strconv.Itoa(nodeID)),
		)
		if recorder.Code != http.StatusBadGateway || !strings.Contains(recorder.Body.String(), "node IP check returned no result") {
			t.Fatalf("unexpected empty final result response: status=%d body=%s", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("custom upstream", func(t *testing.T) {
		handler := newTestHandler(t, func(string, string, string) (*services.IPInfo, error) {
			return &services.IPInfo{IP: "203.0.113.22", Location: "Final", Latency: 91}, nil
		})
		handler.checkUpstreamIP = func(context.Context, models.ProxyDefinition) (*services.IPInfo, error) {
			return nil, nil
		}
		nodeID := insertTestNode(t, handler.db)
		if _, err := handler.db.Exec(`
			UPDATE proxy_nodes
			SET upstream_mode = 'custom', upstream_type = 'socks5',
			    upstream_config = '{"server":"upstream.example.com","server_port":1080}'
			WHERE id = ?
		`, nodeID); err != nil {
			t.Fatalf("configure custom upstream: %v", err)
		}

		recorder := postJSON(
			t,
			handler.CheckNodeIP,
			http.MethodPost,
			"/api/nodes/"+strconv.Itoa(nodeID)+"/check-ip",
			nil,
			ginParams("id", strconv.Itoa(nodeID)),
		)
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "upstream IP check returned no result") {
			t.Fatalf("unexpected empty upstream result response: status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		var upstreamError string
		if err := handler.db.QueryRow("SELECT upstream_error FROM proxy_nodes WHERE id = ?", nodeID).Scan(&upstreamError); err != nil {
			t.Fatalf("query empty upstream result: %v", err)
		}
		if upstreamError != "upstream IP check returned no result" {
			t.Fatalf("unexpected persisted empty upstream result: %q", upstreamError)
		}
	})
}

func TestCheckNodeIPDatabaseFailureReturns500(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, nil)
	if err := handler.db.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Params = gin.Params{{Key: "id", Value: "1"}}
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/nodes/1/check-ip", nil)
	handler.CheckNodeIP(ctx)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for database failure, got %d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestCheckNodeIPMapsExternalRateLimitToHTTP429(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(string, string, string) (*services.IPInfo, error) {
		return nil, &services.IPCheckHTTPStatusError{
			Service:    "ip-api.com",
			StatusCode: http.StatusTooManyRequests,
			Status:     "429 Too Many Requests",
			RetryAfter: "23",
		}
	})
	nodeID := insertTestNode(t, handler.db)

	recorder := postJSON(
		t,
		handler.CheckNodeIP,
		http.MethodPost,
		fmt.Sprintf("/api/nodes/%d/check-ip", nodeID),
		nil,
		ginParams("id", strconv.Itoa(nodeID)),
	)
	if recorder.Code != http.StatusTooManyRequests || recorder.Header().Get("Retry-After") != "23" {
		t.Fatalf("rate limit did not preserve HTTP semantics: status=%d retry=%q body=%s", recorder.Code, recorder.Header().Get("Retry-After"), recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "rate limited") || !strings.Contains(recorder.Body.String(), "HTTP 429") {
		t.Fatalf("rate-limit response is not actionable: %s", recorder.Body.String())
	}
}

func TestRestartRuntimeReturnsServiceUnavailableWithoutRuntime(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	NewHandler(nil, nil).RestartRuntime(ctx)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 without runtime service, got %d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestRestartRuntimeReappliesDatabaseState(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, nil)
	insertTestNode(t, handler.db)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/runtime/restart", nil)
	handler.RestartRuntime(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("restart failed: status=%d body=%s", recorder.Code, recorder.Body.String())
	}

	nodes, err := models.LoadProxyNodes(context.Background(), handler.db)
	if err != nil {
		t.Fatalf("load expected database state: %v", err)
	}
	expectedConfig, err := os.ReadFile(handler.singBoxService.ConfigPath())
	if err != nil {
		t.Fatalf("build expected runtime config: %v", err)
	}
	expectedSum := sha256.Sum256(expectedConfig)
	if len(nodes) != 1 || !bytes.Contains(expectedConfig, []byte(fmt.Sprintf("node-%d-out", nodes[0].ID))) {
		t.Fatal("restarted config omitted database node")
	}
	expectedHash := fmt.Sprintf("%x", expectedSum[:8])
	status := handler.singBoxService.RuntimeStatus()
	if !status.Running || status.Degraded || status.ActiveConfigHash != expectedHash {
		t.Fatalf("reapplied runtime is not healthy: %+v", status)
	}
}

func TestRestartRuntimeFailurePreservesPreviousRuntime(t *testing.T) {
	for _, failure := range []string{"check", "start", "snapshot", "read", "cancel", "cancel-late"} {
		t.Run(failure, func(t *testing.T) {
			handler := newTestHandler(t, nil)
			nodeID := insertTestNode(t, handler.db)
			configDir := t.TempDir()
			failSnapshot := false
			service := services.NewSingBoxService(configDir, services.WithLastGoodSnapshotWriter(func(path string, content []byte) error {
				if failSnapshot {
					return fmt.Errorf("injected snapshot failure")
				}
				return os.WriteFile(path, content, 0o600)
			}))
			t.Cleanup(func() { _ = service.Stop() })
			handler.singBoxService = service
			handler.nodeMutations = newNodeMutationCoordinator(handler.db, service)
			response := postJSON(t, handler.RestartRuntime, http.MethodPost, "/api/runtime/restart", nil, nil)
			if response.Code != http.StatusOK {
				t.Fatalf("初次启动失败：%s", response.Body.String())
			}
			before := service.RuntimeStatus()
			configPath := service.ConfigPath()
			previous, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := handler.db.Exec("UPDATE proxy_nodes SET config = ? WHERE id = ?", `{"server":"candidate.example.com","server_port":443,"method":"aes-128-gcm","password":"p"}`, nodeID); err != nil {
				t.Fatal(err)
			}
			binary := filepath.Join(t.TempDir(), "failing-sing-box")
			marker := filepath.Join(t.TempDir(), "candidate-started")
			script := "#!/bin/sh\nif [ \"$1\" = check ]; then\n"
			if failure == "check" {
				script += " exit 1\n"
			} else {
				script += " exit 0\n"
			}
			script += "fi\n"
			if failure == "start" {
				script += "if grep -q candidate.example.com \"$3\"; then exit 1; fi\n"
			}
			if failure == "cancel-late" {
				script += fmt.Sprintf("if grep -q candidate.example.com \"$3\"; then touch '%s'; fi\n", marker)
				t.Setenv("SBPM_SINGBOX_STARTUP_GRACE", "100ms")
			}
			script += "exec sleep 300\n"
			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SINGBOX_BINARY", binary)
			failSnapshot = failure == "snapshot"
			if failure == "read" {
				if err := handler.db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if failure == "cancel" || failure == "cancel-late" {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/api/runtime/restart", nil).WithContext(ctx)
				if failure == "cancel" {
					cancel()
					handler.RestartRuntime(c)
				} else {
					done := make(chan struct{})
					go func() {
						handler.RestartRuntime(c)
						close(done)
					}()
					deadline := time.Now().Add(3 * time.Second)
					for {
						if _, err := os.Stat(marker); err == nil {
							break
						}
						if time.Now().After(deadline) {
							t.Fatal("候选内核没有开始启动")
						}
						time.Sleep(time.Millisecond)
					}
					cancel()
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Fatal("取消重启没有结束")
					}
				}
				response = recorder
			} else {
				response = postJSON(t, handler.RestartRuntime, http.MethodPost, "/api/runtime/restart", nil, nil)
			}
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("失败重启未报错：status=%d body=%s", response.Code, response.Body.String())
			}
			after := service.RuntimeStatus()
			if !after.Running || !after.Degraded || after.ActiveConfigHash != before.ActiveConfigHash {
				t.Fatalf("失败重启未保留之前的运行时：before=%+v after=%+v", before, after)
			}
			if failure == "check" || failure == "read" || failure == "cancel" {
				if after.PID != before.PID {
					t.Fatal("准备失败不应替换正在运行的内核")
				}
			}
			for _, path := range []string{configPath, configPath + ".last-good"} {
				content, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(content, previous) {
					t.Fatalf("失败重启未恢复配置 %s：%v", path, err)
				}
			}
		})
	}
}

func TestCheckNodeIPFailureClearsStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)

	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("dial failed")
	})

	nodeID := insertTestNode(t, handler.db)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Params = gin.Params{gin.Param{Key: "id", Value: strconv.Itoa(nodeID)}}
	ctx.Request, _ = http.NewRequest(http.MethodPost, "/api/nodes/"+strconv.Itoa(nodeID)+"/check-ip", nil)

	// Prime node with old values to ensure they get cleared.
	if _, err := handler.db.Exec(`
		UPDATE proxy_nodes SET node_ip='8.8.8.8', location='Old', country_code='US', latency=50 WHERE id=?
	`, nodeID); err != nil {
		t.Fatalf("seed node: %v", err)
	}

	handler.CheckNodeIP(ctx)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unexpected status %d", rec.Code)
	}
	var ip, location, countryCode string
	var latency int
	if err := handler.db.QueryRow(`
		SELECT node_ip, location, country_code, latency
		FROM proxy_nodes WHERE id = ?
	`, nodeID).Scan(&ip, &location, &countryCode, &latency); err != nil {
		t.Fatalf("query node: %v", err)
	}
	if ip != "" || location != "" || countryCode != "" || latency != 0 {
		t.Fatalf("expected cleared status, got ip=%s location=%s country=%s latency=%d", ip, location, countryCode, latency)
	}
}

func TestCheckNodeIPAcceptsSocksFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)

	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return &services.IPInfo{
			IP:          "9.9.9.9",
			Location:    "Fallback",
			CountryCode: "XX",
			Latency:     40,
			Transport:   "socks5",
			HTTPError:   "http unavailable",
		}, nil
	})

	nodeID := insertTestNode(t, handler.db)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Params = gin.Params{gin.Param{Key: "id", Value: strconv.Itoa(nodeID)}}
	ctx.Request, _ = http.NewRequest(http.MethodPost, "/api/nodes/"+strconv.Itoa(nodeID)+"/check-ip", nil)

	handler.CheckNodeIP(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected ok, got %d", rec.Code)
	}
	var ip, location, countryCode string
	var latency int
	if err := handler.db.QueryRow(`
		SELECT node_ip, location, country_code, latency
		FROM proxy_nodes WHERE id = ?
	`, nodeID).Scan(&ip, &location, &countryCode, &latency); err != nil {
		t.Fatalf("query node: %v", err)
	}
	if ip != "9.9.9.9" || location != "Fallback" || countryCode != "XX" || latency != 40 {
		t.Fatalf("expected status updated after fallback, got ip=%s location=%s country=%s latency=%d", ip, location, countryCode, latency)
	}
}

func TestUpdateNodeRemarkUpdatesRemark(t *testing.T) {
	gin.SetMode(gin.TestMode)

	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	nodeID := insertTestNode(t, handler.db)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Params = gin.Params{gin.Param{Key: "id", Value: strconv.Itoa(nodeID)}}

	req, _ := http.NewRequest(
		http.MethodPut,
		"/api/nodes/"+strconv.Itoa(nodeID)+"/remark",
		strings.NewReader(`{"remark":"hello"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.UpdateNodeRemark(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d", rec.Code)
	}

	var remark string
	if err := handler.db.QueryRow("SELECT remark FROM proxy_nodes WHERE id = ?", nodeID).Scan(&remark); err != nil {
		t.Fatalf("query node: %v", err)
	}
	if remark != "hello" {
		t.Fatalf("expected remark to be updated, got %q", remark)
	}
}

func TestUpdateNodeAppliesInboundPortAndTCPReuseFlag(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})
	nodeID := insertTestNode(t, handler.db)

	setTestGroupPreserveInboundPorts(t, handler.db, firstTestGroup(t, handler.db).ID, true)

	payload := map[string]interface{}{
		"name":              "node1-updated",
		"remark":            "remark",
		"type":              "ss",
		"config":            `{"server":"example.com","server_port":443,"method":"aes-128-gcm","password":"p"}`,
		"inbound_port":      33055,
		"username":          "newuser",
		"password":          "newpass",
		"enabled":           true,
		"tcp_reuse_enabled": false,
	}
	body, _ := json.Marshal(payload)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Params = gin.Params{gin.Param{Key: "id", Value: strconv.Itoa(nodeID)}}
	req, _ := http.NewRequest(http.MethodPut, "/api/nodes/"+strconv.Itoa(nodeID), bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.UpdateNode(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var inboundPort int
	var username string
	var password string
	var tcpReuseEnabled bool
	if err := handler.db.QueryRow(
		"SELECT inbound_port, username, password, tcp_reuse_enabled FROM proxy_nodes WHERE id = ?",
		nodeID,
	).Scan(&inboundPort, &username, &password, &tcpReuseEnabled); err != nil {
		t.Fatalf("query node: %v", err)
	}

	if inboundPort != 33055 {
		t.Fatalf("expected inbound_port=33055, got %d", inboundPort)
	}
	if username != "newuser" || password != "newpass" {
		t.Fatalf("expected updated auth, got %s/%s", username, password)
	}
	if tcpReuseEnabled {
		t.Fatalf("expected tcp_reuse_enabled=false after update")
	}
}

func TestUpdateNodeWhenPreserveDisabledForcesInboundPortToOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})
	nodeID := insertTestNode(t, handler.db)

	// preserve_inbound_ports is disabled by default.
	payload := map[string]interface{}{
		"name":         "node1-updated",
		"remark":       "remark",
		"type":         "ss",
		"config":       `{"server":"example.com","server_port":443,"method":"aes-128-gcm","password":"p"}`,
		"inbound_port": 33055,
		"username":     "newuser",
		"password":     "newpass",
		"enabled":      true,
	}
	body, _ := json.Marshal(payload)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Params = gin.Params{gin.Param{Key: "id", Value: strconv.Itoa(nodeID)}}
	req, _ := http.NewRequest(http.MethodPut, "/api/nodes/"+strconv.Itoa(nodeID), bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.UpdateNode(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var inboundPort int
	if err := handler.db.QueryRow("SELECT inbound_port FROM proxy_nodes WHERE id = ?", nodeID).Scan(&inboundPort); err != nil {
		t.Fatalf("query inbound_port: %v", err)
	}
	if inboundPort != 30001 {
		t.Fatalf("expected inbound_port to remain 30001 when preserve disabled, got %d", inboundPort)
	}
}

func TestUpdateNodeInboundPortZeroUsesStartPortWhenAvailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})
	nodeID := insertTestNode(t, handler.db)

	setTestGroupStartPort(t, handler.db, 41000)

	payload := map[string]interface{}{
		"name":         "node1-updated",
		"remark":       "",
		"type":         "ss",
		"config":       `{"server":"example.com","server_port":443,"method":"aes-128-gcm","password":"p"}`,
		"inbound_port": 0,
		"username":     "user",
		"password":     "pass",
		"enabled":      true,
	}
	body, _ := json.Marshal(payload)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Params = gin.Params{gin.Param{Key: "id", Value: strconv.Itoa(nodeID)}}
	req, _ := http.NewRequest(http.MethodPut, "/api/nodes/"+strconv.Itoa(nodeID), bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.UpdateNode(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var inboundPort int
	if err := handler.db.QueryRow("SELECT inbound_port FROM proxy_nodes WHERE id = ?", nodeID).Scan(&inboundPort); err != nil {
		t.Fatalf("query inbound_port: %v", err)
	}
	if inboundPort != 41000 {
		t.Fatalf("expected inbound_port=41000, got %d", inboundPort)
	}
}

func TestCreateNodeAutoAssignSkipsUsedInboundPorts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	setTestGroupPreserveInboundPorts(t, handler.db, firstTestGroup(t, handler.db).ID, true)
	insertTestNodeWithPortAndOrder(t, handler.db, "node-a", 30001, 0)
	insertTestNodeWithPortAndOrder(t, handler.db, "node-b", 30005, 1)

	payload := map[string]interface{}{
		"name":         "node-new",
		"remark":       "",
		"type":         "ss",
		"config":       `{"server":"example.com","server_port":443,"method":"aes-128-gcm","password":"p"}`,
		"inbound_port": 0,
		"username":     "",
		"password":     "",
		"enabled":      true,
	}
	body, _ := json.Marshal(payload)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req, _ := http.NewRequest(http.MethodPost, "/api/nodes", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.CreateNode(ctx)
	if rec.Code != http.StatusCreated {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var inboundPort int
	if err := handler.db.QueryRow("SELECT inbound_port FROM proxy_nodes WHERE name = ?", "node-new").Scan(&inboundPort); err != nil {
		t.Fatalf("query inbound_port: %v", err)
	}
	if inboundPort != 30002 {
		t.Fatalf("expected inbound_port=30002, got %d", inboundPort)
	}
}

func TestBatchImportReturnsEveryFailureWhenAllSourcesAreRejected(t *testing.T) {
	handler := newTestHandler(t, nil)
	recorder := postJSON(t, handler.BatchImportNodes, http.MethodPost, "/api/nodes/batch-import", map[string]interface{}{
		"content": "proxies:\n  - {name: one, type: socks5, server: proxy.example, port: 443, tls: true}\n  - {name: two, type: trojan, server: proxy.example, port: 443, password: test, fingerprint: deadbeef, client-fingerprint: chrome}\n",
	}, nil)
	var result struct {
		Total   int `json:"total"`
		Failed  int `json:"failed"`
		Results []struct {
			Source  string `json:"source"`
			Error   string `json:"error"`
			Success bool   `json:"success"`
		} `json:"results"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusBadRequest || result.Total != 2 || result.Failed != 2 || len(result.Results) != 2 {
		t.Fatalf("missing batch errors: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	for _, item := range result.Results {
		if item.Success || item.Source == "" || item.Error == "" {
			t.Fatalf("incomplete error detail: %+v", item)
		}
	}
}

func TestNextBindableInboundPortExhaustion(t *testing.T) {
	handler := NewHandler(nil, nil)
	listener, err := net.Listen("tcp", ":65535")
	if err != nil {
		t.Skipf("cannot reserve final port: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	if port, err := handler.nextBindablePort(context.Background(), 65535, nil); err == nil || port != 0 {
		t.Fatalf("occupied final port was allocated: port=%d err=%v", port, err)
	}
	if port, err := handler.nextBindablePort(context.Background(), 65535, map[int]struct{}{65535: {}}); err == nil || port != 0 {
		t.Fatalf("used final port was allocated: port=%d err=%v", port, err)
	}
}

func TestNextBindablePortAndBatchPortRespectCanceledContext(t *testing.T) {
	t.Setenv("PORT", "1")
	handler := NewHandler(nil, nil)
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	occupiedPort := listener.Addr().(*net.TCPAddr).Port

	probed := false
	baseCtx := context.WithValue(context.Background(), ownedPortKey{}, func() map[int]bool {
		probed = true
		return nil
	})
	ctx, cancel := context.WithCancel(baseCtx)
	cancel()

	usedPorts := map[int]struct{}{}
	if port, err := handler.nextBindablePort(ctx, occupiedPort, usedPorts); !errors.Is(err, context.Canceled) || port != 0 {
		t.Fatalf("expected context.Canceled without probing, got port=%d err=%v", port, err)
	}
	if probed || len(usedPorts) != 0 {
		t.Fatalf("canceled nextBindablePort still probed port: probed=%t usedPorts=%v", probed, usedPorts)
	}

	allocator := batchImportAllocator{startPort: occupiedPort, usedPorts: usedPorts}
	group := models.NodeGroup{ID: 1, AllocatePort: true, StartPort: occupiedPort}
	if port, err := handler.batchPort(ctx, group, &allocator); !errors.Is(err, context.Canceled) || port != 0 {
		t.Fatalf("expected batchPort context.Canceled, got port=%d err=%v", port, err)
	}
	if probed || allocator.startPort != occupiedPort || len(allocator.usedPorts) != 0 {
		t.Fatalf("canceled batchPort mutated allocator or probed port: probed=%t allocator=%+v", probed, allocator)
	}

	candidate := &batchImportCandidate{node: models.ProxyNode{Name: "canceled"}, result: map[string]interface{}{}}
	accepted, changed := handler.assignBatchImportCandidates(ctx, nil, []*batchImportCandidate{candidate}, group, true)
	if len(accepted) != 0 || !changed || candidate.result["success"] != false || !strings.Contains(fmt.Sprint(candidate.result["error"]), context.Canceled.Error()) {
		t.Fatalf("canceled assignBatchImportCandidates unexpected result: accepted=%d changed=%t result=%+v", len(accepted), changed, candidate.result)
	}
	if probed {
		t.Fatal("canceled assignBatchImportCandidates probed port")
	}
}

func TestCreateNodeAutoAssignSkipsSystemOccupiedPort(t *testing.T) {
	handler := newTestHandler(t, nil)
	handler.skipPortAvailabilityCheck = false
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	startPort := listener.Addr().(*net.TCPAddr).Port
	setTestGroupStartPort(t, handler.db, startPort)
	setTestGroupPreserveInboundPorts(t, handler.db, firstTestGroup(t, handler.db).ID, true)
	payload := map[string]interface{}{
		"name": "automatic-port", "type": "direct", "config": `{}`,
		"enabled": true, "auth_enabled": false,
	}
	recorder := postJSON(t, handler.CreateNode, http.MethodPost, "/api/nodes", payload, nil)
	var node models.ProxyNode
	if err := json.Unmarshal(recorder.Body.Bytes(), &node); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusCreated || node.InboundPort <= startPort {
		t.Fatalf("automatic port was not advanced: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	payload["inbound_port"] = startPort
	recorder = postJSON(t, handler.CreateNode, http.MethodPost, "/api/nodes", payload, nil)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "inbound port not available") {
		t.Fatalf("explicit occupied port was silently reassigned: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestBatchImportNodesAutoAssignSkipsSystemOccupiedPorts(t *testing.T) {
	handler := newTestHandler(t, nil)
	handler.skipPortAvailabilityCheck = false
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	startPort := listener.Addr().(*net.TCPAddr).Port
	setTestGroupStartPort(t, handler.db, startPort)
	recorder := postJSON(t, handler.BatchImportNodes, http.MethodPost, "/api/nodes/batch-import", map[string]interface{}{
		"content": "socks5://127.0.0.1:1080#one\nsocks5://127.0.0.1:1080#two\nsocks5://127.0.0.1:1080#three",
		"enabled": true,
	}, nil)
	var result struct {
		Success int `json:"success"`
		Failed  int `json:"failed"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusOK || result.Success != 3 || result.Failed != 0 {
		t.Fatalf("occupied port poisoned batch: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	nodes, err := models.LoadProxyNodes(context.Background(), handler.db)
	if err != nil || len(nodes) != 3 {
		t.Fatalf("load imported nodes: count=%d err=%v", len(nodes), err)
	}
	ports := make(map[int]bool)
	for _, node := range nodes {
		if node.InboundPort <= startPort || ports[node.InboundPort] {
			t.Fatalf("invalid assigned port: %d", node.InboundPort)
		}
		ports[node.InboundPort] = true
	}
}

func TestBatchImportNodesAutoAssignSkipsUsedInboundPorts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	setTestGroupPreserveInboundPorts(t, handler.db, firstTestGroup(t, handler.db).ID, true)
	insertTestNodeWithPortAndOrder(t, handler.db, "node-a", 30001, 0)
	insertTestNodeWithPortAndOrder(t, handler.db, "node-b", 30005, 1)

	payload := map[string]interface{}{
		"links": []string{
			"trojan://pass123@example.com:443?type=ws&host=example.com&path=%2Fws&sni=sni.example.com&alpn=h2,http/1.1&insecure=1&fp=firefox#Batch-1",
			"trojan://pass123@example.com:443?type=ws&host=example.com&path=%2Fws&sni=sni.example.com&alpn=h2,http/1.1&insecure=1&fp=firefox#Batch-2",
			"trojan://pass123@example.com:443?type=ws&host=example.com&path=%2Fws&sni=sni.example.com&alpn=h2,http/1.1&insecure=1&fp=firefox#Batch-3",
			"trojan://pass123@example.com:443?type=ws&host=example.com&path=%2Fws&sni=sni.example.com&alpn=h2,http/1.1&insecure=1&fp=firefox#Batch-4",
			"trojan://pass123@example.com:443?type=ws&host=example.com&path=%2Fws&sni=sni.example.com&alpn=h2,http/1.1&insecure=1&fp=firefox#Batch-5",
		},
		"enabled": true,
	}
	body, _ := json.Marshal(payload)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req, _ := http.NewRequest(http.MethodPost, "/api/nodes/batch-import", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.BatchImportNodes(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	rows, err := handler.db.Query("SELECT inbound_port FROM proxy_nodes WHERE name LIKE 'Batch-%' ORDER BY sort_order")
	if err != nil {
		t.Fatalf("query imported ports: %v", err)
	}
	defer rows.Close()

	var got []int
	for rows.Next() {
		var inboundPort int
		if err := rows.Scan(&inboundPort); err != nil {
			t.Fatalf("scan imported port: %v", err)
		}
		got = append(got, inboundPort)
	}
	want := []int{30002, 30003, 30004, 30006, 30007}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("unexpected imported ports: got=%v want=%v", got, want)
	}
}

func TestCreateNodeWireGuardPersistsConfig(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	payload := map[string]interface{}{
		"name":    "warp-node",
		"remark":  "cf",
		"type":    "wireguard",
		"enabled": true,
		"config": `{
			"server":"engage.cloudflareclient.com",
			"server_port":2408,
			"local_address":["172.16.0.2/32","2606:4700:110:8765::2/128"],
			"private_key":"private-key",
			"peer_public_key":"peer-public-key",
			"allowed_ips":["0.0.0.0/0","::/0"],
			"reserved":[162,104,222],
			"domain_resolver":"local",
			"domain_resolver_strategy":"prefer_ipv4",
			"udp_fragment":true,
			"connect_timeout":"5s"
		}`,
	}
	body, _ := json.Marshal(payload)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req, _ := http.NewRequest(http.MethodPost, "/api/nodes", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.CreateNode(ctx)
	if rec.Code != http.StatusCreated {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var (
		nodeType   string
		configJSON string
	)
	if err := handler.db.QueryRow(
		"SELECT type, config FROM proxy_nodes WHERE name = ?",
		"warp-node",
	).Scan(&nodeType, &configJSON); err != nil {
		t.Fatalf("query node: %v", err)
	}
	if nodeType != "wireguard" {
		t.Fatalf("expected wireguard type, got %q", nodeType)
	}

	var cfg models.WireGuardConfig
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if cfg.Server != "engage.cloudflareclient.com" || cfg.ServerPort != 2408 {
		t.Fatalf("unexpected endpoint: %+v", cfg)
	}
	if len(cfg.LocalAddress) != 2 || cfg.LocalAddress[1] != "2606:4700:110:8765::2/128" {
		t.Fatalf("unexpected local_address: %+v", cfg.LocalAddress)
	}
	if cfg.PeerPublicKey != "peer-public-key" || cfg.Detour != "" {
		t.Fatalf("unexpected wireguard config: %+v", cfg)
	}
	if cfg.UDPFragment == nil || !*cfg.UDPFragment {
		t.Fatalf("expected udp_fragment=true, got %+v", cfg.UDPFragment)
	}
}

func TestParseShareLinkWireGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	link := "wireguard://private-key@engage.cloudflareclient.com:2408?publickey=peer-public-key&ip=172.16.0.2/32&ipv6=2606:4700:110:8765::2/128&allowedips=0.0.0.0/0,::/0&reserved=162,104,222&mtu=1280&workers=2&detour=warp-selector&domain_resolver=local&domain_resolver_strategy=prefer_ipv4&udp_fragment=1#WARP"
	body := bytes.NewBufferString(fmt.Sprintf(`{"link":%q}`, link))

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req, _ := http.NewRequest(http.MethodPost, "/api/parse-link", body)
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.ParseShareLink(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Type   string `json:"type"`
		Name   string `json:"name"`
		Config string `json:"config"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Type != "wireguard" || resp.Name != "WARP" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	var cfg models.WireGuardConfig
	if err := json.Unmarshal([]byte(resp.Config), &cfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if cfg.PrivateKey != "private-key" || cfg.Workers != 2 || cfg.MTU != 1280 {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	if len(cfg.Reserved) != 3 || cfg.Reserved[0] != 162 {
		t.Fatalf("unexpected reserved bytes: %+v", cfg.Reserved)
	}
}

func TestReplaceNodeWithWireGuardLinkClearsIPAndPreservesNameWhenRequested(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	nodeID := insertTestNode(t, handler.db)
	if _, err := handler.db.Exec(`
		UPDATE proxy_nodes
		SET name = 'old-name', node_ip = '8.8.8.8', location = 'Old', country_code = 'US', latency = 99
		WHERE id = ?
	`, nodeID); err != nil {
		t.Fatalf("seed node: %v", err)
	}

	link := "wireguard://private-key@engage.cloudflareclient.com:2408?publickey=peer-public-key&ip=172.16.0.2/32&ipv6=2606:4700:110:8765::2/128&allowedips=0.0.0.0/0,::/0&reserved=162,104,222#WARP"
	body := bytes.NewBufferString(fmt.Sprintf(`{"link":%q,"update_name":false}`, link))

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Params = gin.Params{gin.Param{Key: "id", Value: strconv.Itoa(nodeID)}}
	req, _ := http.NewRequest(http.MethodPut, "/api/nodes/"+strconv.Itoa(nodeID)+"/replace", body)
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.ReplaceNode(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var (
		name        string
		nodeType    string
		configJSON  string
		nodeIP      string
		location    string
		countryCode string
		latency     int
	)
	if err := handler.db.QueryRow(`
		SELECT name, type, config, node_ip, location, country_code, latency
		FROM proxy_nodes WHERE id = ?
	`, nodeID).Scan(&name, &nodeType, &configJSON, &nodeIP, &location, &countryCode, &latency); err != nil {
		t.Fatalf("query node: %v", err)
	}
	if name != "old-name" || nodeType != "wireguard" {
		t.Fatalf("unexpected node identity: name=%q type=%q", name, nodeType)
	}
	if nodeIP != "" || location != "" || countryCode != "" || latency != 0 {
		t.Fatalf("expected IP status cleared, got ip=%q location=%q country=%q latency=%d", nodeIP, location, countryCode, latency)
	}

	var cfg models.WireGuardConfig
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if cfg.Server != "engage.cloudflareclient.com" || cfg.PeerPublicKey != "peer-public-key" {
		t.Fatalf("unexpected replaced config: %+v", cfg)
	}
}

func TestBatchImportNodesAcceptsWireGuardYAMLContent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	yaml := `
proxies:
  - name: "WARP"
    type: wireguard
    server: engage.cloudflareclient.com
    port: 2408
    ip: 172.16.0.2
    ipv6: "2606:4700:110:8765::2"
    private-key: private-key
    public-key: peer-public-key
    allowed-ips: ["0.0.0.0/0", "::/0"]
    reserved: [162, 104, 222]
    mtu: 1280
    udp: true
`
	payload := map[string]interface{}{
		"content": yaml,
		"enabled": true,
	}
	body, _ := json.Marshal(payload)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req, _ := http.NewRequest(http.MethodPost, "/api/nodes/batch-import", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.BatchImportNodes(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Success int `json:"success"`
		Failed  int `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Success != 1 || resp.Failed != 0 {
		t.Fatalf("unexpected import response: %+v", resp)
	}

	var configJSON string
	if err := handler.db.QueryRow(
		"SELECT config FROM proxy_nodes WHERE name = ?",
		"WARP",
	).Scan(&configJSON); err != nil {
		t.Fatalf("query node: %v", err)
	}

	var cfg models.WireGuardConfig
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if cfg.Network != "udp" || cfg.Detour != "" {
		t.Fatalf("unexpected batch-import config: %+v", cfg)
	}
	if len(cfg.LocalAddress) != 2 || cfg.LocalAddress[0] != "172.16.0.2/32" {
		t.Fatalf("unexpected local_address: %+v", cfg.LocalAddress)
	}
}

func TestReorderNodesPreserveInboundPortsKeepsPorts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	setTestGroupPreserveInboundPorts(t, handler.db, firstTestGroup(t, handler.db).ID, true)
	firstID := insertTestNodeWithPortAndOrder(t, handler.db, "node-a", 30001, 0)
	secondID := insertTestNodeWithPortAndOrder(t, handler.db, "node-b", 30005, 1)

	payload := map[string]interface{}{
		"nodes": []map[string]int{
			{"id": secondID, "sort_order": 0},
			{"id": firstID, "sort_order": 1},
		},
	}
	body, _ := json.Marshal(payload)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req, _ := http.NewRequest(http.MethodPost, "/api/nodes/reorder", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.ReorderNodes(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	rows, err := handler.db.Query("SELECT name, inbound_port, sort_order FROM proxy_nodes ORDER BY sort_order")
	if err != nil {
		t.Fatalf("query nodes: %v", err)
	}
	defer rows.Close()

	type row struct {
		name        string
		inboundPort int
		sortOrder   int
	}
	var got []row
	for rows.Next() {
		var current row
		if err := rows.Scan(&current.name, &current.inboundPort, &current.sortOrder); err != nil {
			t.Fatalf("scan node: %v", err)
		}
		got = append(got, current)
	}

	if len(got) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(got))
	}
	if got[0].name != "node-b" || got[0].inboundPort != 30005 || got[0].sortOrder != 0 {
		t.Fatalf("unexpected first row: %+v", got[0])
	}
	if got[1].name != "node-a" || got[1].inboundPort != 30001 || got[1].sortOrder != 1 {
		t.Fatalf("unexpected second row: %+v", got[1])
	}
}

func TestNodeListColumnWidthsPreserveKernelAndSession(t *testing.T) {
	gin.SetMode(gin.TestMode)
	invocations := filepath.Join(t.TempDir(), "invocations")
	t.Setenv("SBPM_TEST_KERNEL_INVOCATIONS", invocations)
	t.Setenv("SINGBOX_ENV_ALLOWLIST", "SBPM_TEST_KERNEL_INVOCATIONS")
	handler := newTestHandlerWithKernelScript(t, `#!/bin/sh
printf '%s\n' "$1" >> "$SBPM_TEST_KERNEL_INVOCATIONS"
if [ "$1" = "check" ]; then exit 0; fi
exec sleep 300
`)
	insertTestNode(t, handler.db)
	if _, err := handler.db.Exec("UPDATE settings SET auth_generation = 7 WHERE singleton_key = 1"); err != nil {
		t.Fatal(err)
	}
	token, _, err := createTestAdminSession(t, handler)
	if err != nil {
		t.Fatal(err)
	}
	if response := postJSON(t, handler.RestartRuntime, http.MethodPost, "/api/runtime/restart", nil, nil); response.Code != http.StatusOK {
		t.Fatalf("start test runtime: %d %s", response.Code, response.Body.String())
	}
	before := handler.singBoxService.RuntimeStatus()
	commands, err := os.ReadFile(invocations)
	if err != nil || !before.Running || !strings.Contains(string(commands), "run\n") {
		t.Fatalf("test runtime did not start: %+v, %q, %v", before, commands, err)
	}
	assertSettings := func(response *httptest.ResponseRecorder, expected map[string]int, changed *bool) {
		t.Helper()
		var output struct {
			Widths  map[string]int `json:"node_list_column_widths"`
			Changed *bool          `json:"changed"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &output); err != nil || response.Code != http.StatusOK ||
			output.Widths == nil || !maps.Equal(output.Widths, expected) || (changed != nil && (output.Changed == nil || *output.Changed != *changed)) {
			t.Fatalf("unexpected settings response: %d %s, parse error %v", response.Code, response.Body.String(), err)
		}
	}
	get := func(expected map[string]int) {
		t.Helper()
		assertSettings(postJSON(t, handler.GetSettings, http.MethodGet, "/api/settings", nil, nil), expected, nil)
	}
	put := func(payload any, expected map[string]int, changed bool) {
		t.Helper()
		assertSettings(postJSON(t, handler.UpdateSettings, http.MethodPut, "/api/settings", payload, nil), expected, &changed)
	}
	empty := map[string]int{}
	widths := map[string]int{"name": 40, "latency": 1200}
	payload := map[string]any{"node_list_column_widths": widths}
	get(empty)
	put(payload, widths, true)
	put(payload, widths, false)
	put(map[string]any{}, widths, false)
	get(widths)
	put(map[string]any{"node_list_column_widths": empty}, empty, true)
	get(empty)

	after := handler.singBoxService.RuntimeStatus()
	afterCommands, err := os.ReadFile(invocations)
	if err != nil || !after.Running || after.PID != before.PID || after.ActiveConfigHash != before.ActiveConfigHash || !bytes.Equal(commands, afterCommands) {
		t.Fatalf("column widths changed the sing-box runtime: before=%+v after=%+v commands=%q err=%v", before, after, afterCommands, err)
	}
	var generation int
	if err := handler.db.QueryRow("SELECT auth_generation FROM settings WHERE singleton_key = 1").Scan(&generation); err != nil || generation != 7 {
		t.Fatalf("column widths changed auth_generation: %d, %v", generation, err)
	}
	if hash, err := handler.verifiedAdminSessionHash(context.Background(), token); err != nil || hash == "" {
		t.Fatalf("column widths invalidated the active session: %v", err)
	}

	put(map[string]any{"node_list_column_widths": widths}, widths, true)
	groupID := strconv.Itoa(firstTestGroup(t, handler.db).ID)
	for _, preserve := range []bool{true, false} {
		response := postJSON(t, handler.UpdateGroup, http.MethodPatch, "/api/node-groups/"+groupID,
			map[string]any{"preserve_inbound_ports": preserve}, ginParams("id", groupID))
		if response.Code != http.StatusOK || firstTestGroup(t, handler.db).PreserveInboundPorts != preserve {
			t.Fatalf("update group preserve mode: %d %s", response.Code, response.Body.String())
		}
		get(widths)
	}
	get(widths)
}

func TestSettingsRejectLegacyPreserveInboundPortsWithoutSideEffects(t *testing.T) {
	client := newGroupTestClient(t)
	group := firstTestGroup(t, client.db)
	client.request(http.MethodPatch, testGroupPath(group.ID), gin.H{"preserve_inbound_ports": true}, http.StatusOK, nil)
	node := client.createNode("unchanged", group.ID, true)
	beforeSettings, err := models.LoadRuntimeSettings(t.Context(), client.db)
	if err != nil {
		t.Fatal(err)
	}
	beforeRuntime := client.handler.singBoxService.RuntimeStatus()
	var beforeHash string
	var beforeGeneration int
	if err := client.db.QueryRow("SELECT admin_password,auth_generation FROM settings WHERE singleton_key=1").Scan(&beforeHash, &beforeGeneration); err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []bool{false, true} {
		var response struct {
			Error string `json:"error"`
		}
		client.request(http.MethodPut, "/api/settings", gin.H{
			"preserve_inbound_ports": legacy, "node_list_column_widths": gin.H{"name": 211}, "admin_password": "rejected-update-123",
		}, http.StatusBadRequest, &response)
		if !strings.Contains(response.Error, "已迁移") || !strings.Contains(response.Error, "分组") {
			t.Fatalf("旧版设置拒绝提示不明确：%q", response.Error)
		}
	}
	var settingsResponse map[string]any
	client.request(http.MethodGet, "/api/settings", nil, http.StatusOK, &settingsResponse)
	if _, exists := settingsResponse["preserve_inbound_ports"]; exists {
		t.Fatal("系统设置响应仍暴露旧版保留字段")
	}
	afterSettings, err := models.LoadRuntimeSettings(t.Context(), client.db)
	if err != nil || !maps.Equal(beforeSettings.NodeListColumnWidths, afterSettings.NodeListColumnWidths) || !firstTestGroup(t, client.db).PreserveInboundPorts {
		t.Fatal("拒绝旧 API 字段时修改了列宽或分组策略", err)
	}
	var afterHash string
	var afterGeneration int
	if err := client.db.QueryRow("SELECT admin_password,auth_generation FROM settings WHERE singleton_key=1").Scan(&afterHash, &afterGeneration); err != nil || afterHash != beforeHash || afterGeneration != beforeGeneration {
		t.Fatal("拒绝旧 API 字段时修改了密码或会话代数", err)
	}
	client.assertPort(node.ID, group.ID, node.InboundPort, false)
	afterRuntime := client.handler.singBoxService.RuntimeStatus()
	if afterRuntime.PID != beforeRuntime.PID || afterRuntime.ActiveConfigHash != beforeRuntime.ActiveConfigHash {
		t.Fatal("拒绝旧 API 字段时重启了内核")
	}
}

func TestUpdateSettingsRejectsInvalidNodeListColumnWidths(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, nil)
	for _, payload := range []string{
		`{"unknown":100}`, `{"name":1.5}`, `{"name":1e2}`, `{"name":"100"}`, `{"name":true}`, `{"name":null}`,
		`{"name":-1}`, `{"name":0}`, `{"name":39}`, `{"name":1201}`, `null`, `[]`, `"100"`,
	} {
		t.Run(payload, func(t *testing.T) {
			recorder := postJSON(t, handler.UpdateSettings, http.MethodPut, "/api/settings",
				map[string]json.RawMessage{"node_list_column_widths": json.RawMessage(payload)}, nil)
			if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "node_list_column_widths") {
				t.Fatalf("invalid widths = %d %s", recorder.Code, recorder.Body.String())
			}
		})
	}
	settings, err := models.LoadRuntimeSettings(context.Background(), handler.db)
	if err != nil || len(settings.NodeListColumnWidths) != 0 {
		t.Fatalf("invalid widths were written: %v, %v", settings.NodeListColumnWidths, err)
	}
}

func TestUpdateGroupPreserveModeStartPortDoesNotRewritePorts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, nil)

	setTestGroupPreserveInboundPorts(t, handler.db, firstTestGroup(t, handler.db).ID, true)
	nodeID := insertTestNodeWithPortAndOrder(t, handler.db, "node-a", 30010, 0)
	groupID := strconv.Itoa(firstTestGroup(t, handler.db).ID)
	rec := postJSON(t, handler.UpdateGroup, http.MethodPatch, "/api/node-groups/"+groupID,
		map[string]int{"start_port": 35000}, ginParams("id", groupID))
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var inboundPort int
	if err := handler.db.QueryRow("SELECT inbound_port FROM proxy_nodes WHERE id = ?", nodeID).Scan(&inboundPort); err != nil {
		t.Fatalf("query inbound_port: %v", err)
	}
	if inboundPort != 30010 {
		t.Fatalf("expected inbound_port to stay 30010, got %d", inboundPort)
	}
	if startPort := firstTestGroup(t, handler.db).StartPort; startPort != 35000 {
		t.Fatalf("expected start_port=35000, got %d", startPort)
	}
}

func TestUpdateGroupDisablingPreserveModeRealignsPorts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	setTestGroupStartPort(t, handler.db, 32000)
	setTestGroupPreserveInboundPorts(t, handler.db, firstTestGroup(t, handler.db).ID, true)
	insertTestNodeWithPortAndOrder(t, handler.db, "node-a", 30010, 0)
	insertTestNodeWithPortAndOrder(t, handler.db, "node-b", 30050, 1)

	payload := map[string]interface{}{
		"preserve_inbound_ports": false,
	}
	groupID := strconv.Itoa(firstTestGroup(t, handler.db).ID)
	rec := postJSON(t, handler.UpdateGroup, http.MethodPatch, "/api/node-groups/"+groupID, payload, ginParams("id", groupID))
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	rows, err := handler.db.Query("SELECT name, inbound_port FROM proxy_nodes ORDER BY sort_order")
	if err != nil {
		t.Fatalf("query nodes: %v", err)
	}
	defer rows.Close()

	got := map[string]int{}
	for rows.Next() {
		var name string
		var inboundPort int
		if err := rows.Scan(&name, &inboundPort); err != nil {
			t.Fatalf("scan node: %v", err)
		}
		got[name] = inboundPort
	}
	if got["node-a"] != 32000 || got["node-b"] != 32001 {
		t.Fatalf("unexpected realigned ports: %+v", got)
	}

	if firstTestGroup(t, handler.db).PreserveInboundPorts {
		t.Fatalf("expected preserve_inbound_ports=false after update")
	}
}

func TestDeleteNodePreserveInboundPortsKeepsRemainingPorts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	setTestGroupPreserveInboundPorts(t, handler.db, firstTestGroup(t, handler.db).ID, true)
	firstID := insertTestNodeWithPortAndOrder(t, handler.db, "node-a", 30001, 0)
	deleteID := insertTestNodeWithPortAndOrder(t, handler.db, "node-b", 30005, 1)
	thirdID := insertTestNodeWithPortAndOrder(t, handler.db, "node-c", 30009, 2)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Params = gin.Params{gin.Param{Key: "id", Value: strconv.Itoa(deleteID)}}
	ctx.Request, _ = http.NewRequest(http.MethodDelete, "/api/nodes/"+strconv.Itoa(deleteID), nil)

	handler.DeleteNode(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	type row struct {
		id          int
		name        string
		inboundPort int
		sortOrder   int
	}
	rows, err := handler.db.Query("SELECT id, name, inbound_port, sort_order FROM proxy_nodes ORDER BY sort_order")
	if err != nil {
		t.Fatalf("query nodes: %v", err)
	}
	defer rows.Close()

	var got []row
	for rows.Next() {
		var current row
		if err := rows.Scan(&current.id, &current.name, &current.inboundPort, &current.sortOrder); err != nil {
			t.Fatalf("scan node: %v", err)
		}
		got = append(got, current)
	}

	if len(got) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(got))
	}
	if got[0].id != firstID || got[0].inboundPort != 30001 || got[0].sortOrder != 0 {
		t.Fatalf("unexpected first row after delete: %+v", got[0])
	}
	if got[1].id != thirdID || got[1].inboundPort != 30009 || got[1].sortOrder != 1 {
		t.Fatalf("unexpected second row after delete: %+v", got[1])
	}
}

func TestBatchDeleteNodesPreserveInboundPortsKeepsRemainingPorts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	setTestGroupPreserveInboundPorts(t, handler.db, firstTestGroup(t, handler.db).ID, true)
	deleteFirstID := insertTestNodeWithPortAndOrder(t, handler.db, "node-a", 30001, 0)
	keepID := insertTestNodeWithPortAndOrder(t, handler.db, "node-b", 30005, 1)
	deleteLastID := insertTestNodeWithPortAndOrder(t, handler.db, "node-c", 30009, 2)

	payload := map[string]interface{}{
		"ids": []int{deleteFirstID, deleteLastID},
	}
	body, _ := json.Marshal(payload)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req, _ := http.NewRequest(http.MethodPost, "/api/nodes/batch-delete", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.BatchDeleteNodes(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}

	var inboundPort int
	var sortOrder int
	if err := handler.db.QueryRow("SELECT inbound_port, sort_order FROM proxy_nodes WHERE id = ?", keepID).Scan(&inboundPort, &sortOrder); err != nil {
		t.Fatalf("query kept node: %v", err)
	}
	if inboundPort != 30005 || sortOrder != 0 {
		t.Fatalf("expected kept node to stay on port 30005 with sort_order 0, got port=%d sort=%d", inboundPort, sortOrder)
	}
}

func TestBatchDeleteRejectsInvalidOrMissingIDsWithoutDeleting(t *testing.T) {
	handler := newTestHandler(t, nil)
	existingID := insertTestNode(t, handler.db)
	for _, testCase := range []struct {
		ids  []int
		code int
	}{
		{ids: []int{existingID, existingID}, code: http.StatusBadRequest},
		{ids: []int{existingID, 0}, code: http.StatusBadRequest},
		{ids: []int{existingID, existingID + 100}, code: http.StatusNotFound},
	} {
		response := postJSON(t, handler.BatchDeleteNodes, http.MethodPost, "/api/nodes/batch-delete", map[string][]int{"ids": testCase.ids}, nil)
		if response.Code != testCase.code {
			t.Fatalf("delete IDs %v returned %d, want %d", testCase.ids, response.Code, testCase.code)
		}
		if _, err := models.LoadProxyNode(context.Background(), handler.db, existingID); err != nil {
			t.Fatalf("rejected batch changed existing node: %v", err)
		}
	}
}

func TestBatchExportKeepsOrderAndPartialResultsAcrossChunks(t *testing.T) {
	handler := newTestHandler(t, nil)
	firstID := insertTestNodeWithPortAndOrder(t, handler.db, "first", 30001, 0)
	secondID := insertTestNodeWithPortAndOrder(t, handler.db, "second", 30002, 1)
	missingID := secondID + 100
	ids := make([]int, nodeIDsPerQuery)
	for index := range ids {
		ids[index] = secondID
	}
	ids = append(ids, missingID, firstID, secondID)
	response := postJSON(t, handler.BatchExportNodes, http.MethodPost, "/api/nodes/batch-export", map[string][]int{"ids": ids}, nil)
	var result struct {
		Success int `json:"success"`
		Failed  int `json:"failed"`
		Results []struct {
			ID      int    `json:"id"`
			Success bool   `json:"success"`
			Name    string `json:"name"`
			Error   string `json:"error"`
		}
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || result.Success != len(ids)-1 || result.Failed != 1 || len(result.Results) != len(ids) {
		t.Fatalf("unexpected export summary: status=%d success=%d failed=%d results=%d", response.Code, result.Success, result.Failed, len(result.Results))
	}
	for index, item := range result.Results {
		if item.ID != ids[index] || item.Success != (item.ID != missingID) {
			t.Fatalf("export result %d was not preserved: %+v", index, item)
		}
		switch item.ID {
		case firstID:
			if item.Name != "first" {
				t.Fatalf("unexpected first node: %+v", item)
			}
		case secondID:
			if item.Name != "second" {
				t.Fatalf("unexpected second node: %+v", item)
			}
		case missingID:
			if item.Error != "node not found" {
				t.Fatalf("unexpected missing node error: %+v", item)
			}
		}
	}
}

func TestCreateNodeRejectsUsernameWithPlus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})

	payload := map[string]interface{}{
		"name":              "node-with-plus",
		"remark":            "",
		"type":              "ss",
		"config":            `{"server":"example.com","server_port":443,"method":"aes-128-gcm","password":"p"}`,
		"inbound_port":      32001,
		"username":          "bad+name",
		"password":          "pass",
		"enabled":           true,
		"tcp_reuse_enabled": true,
	}
	body, _ := json.Marshal(payload)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req, _ := http.NewRequest(http.MethodPost, "/api/nodes", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.CreateNode(ctx)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestBatchSetAuthRejectsUsernameWithPlus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, func(proxyAddr, username, password string) (*services.IPInfo, error) {
		return nil, fmt.Errorf("not used")
	})
	nodeID := insertTestNode(t, handler.db)

	payload := map[string]interface{}{
		"node_ids": []int{nodeID},
		"username": "bad+name",
		"password": "newpass",
	}
	body, _ := json.Marshal(payload)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req, _ := http.NewRequest(http.MethodPost, "/api/nodes/batch-auth", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req

	handler.BatchSetAuth(ctx)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d body=%s", rec.Code, rec.Body.String())
	}

	var username string
	if err := handler.db.QueryRow("SELECT username FROM proxy_nodes WHERE id = ?", nodeID).Scan(&username); err != nil {
		t.Fatalf("query username: %v", err)
	}
	if username != "user" {
		t.Fatalf("username should remain unchanged, got %q", username)
	}
}

// newTestHandlerWithScriptedKernel builds a handler whose fake sing-box
// rejects `check` for configs containing BAD_MARKER, mirroring how the real
// kernel rejects unsupported node parameters.
func newTestHandlerWithScriptedKernel(t *testing.T) *Handler {
	t.Helper()
	script := `#!/bin/sh
if [ "$1" = "check" ]; then
  if grep -q "BAD_MARKER\|unsupported-flow" "$3"; then
    echo "FATAL[0000] decode config: unknown field" >&2
    exit 1
  fi
  exit 0
fi
sleep 300
`
	return newTestHandlerWithKernelScript(t, script)
}

func newTestHandlerWithKernelScript(t *testing.T, script string) *Handler {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := models.InitDB(db); err != nil {
		t.Fatalf("init db: %v", err)
	}
	fakeBinary := filepath.Join(t.TempDir(), "fake-sing-box")
	if err := os.WriteFile(fakeBinary, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake sing-box binary: %v", err)
	}
	t.Setenv("SINGBOX_BINARY", fakeBinary)
	t.Setenv("SBPM_SINGBOX_STARTUP_GRACE", "10ms")
	svc := services.NewSingBoxService(t.TempDir())
	h := NewHandler(db, svc)
	h.skipPortAvailabilityCheck = true
	t.Cleanup(func() {
		_ = svc.Stop()
		_ = db.Close()
	})
	return h
}

func postJSON(t *testing.T, handlerFn gin.HandlerFunc, method, path string, payload interface{}, params gin.Params) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(payload)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	req, _ := http.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req
	ctx.Params = params
	handlerFn(ctx)
	return rec
}

func TestCreateNodeRevertsWhenKernelRejectsConfig(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandlerWithScriptedKernel(t)

	badPayload := map[string]interface{}{
		"name":    "bad-node",
		"type":    "ss",
		"config":  `{"server":"BAD_MARKER.example.com","server_port":443,"method":"aes-128-gcm","password":"p"}`,
		"enabled": true,
	}

	rec := postJSON(t, handler.CreateNode, http.MethodPost, "/api/nodes", badPayload, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for kernel-rejected node, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "decode config: unknown field") {
		t.Fatalf("kernel error must be surfaced to the client, got %s", rec.Body.String())
	}

	var count int
	if err := handler.db.QueryRow("SELECT COUNT(*) FROM proxy_nodes").Scan(&count); err != nil {
		t.Fatalf("count nodes: %v", err)
	}
	if count != 0 {
		t.Fatalf("rejected node must be reverted from the database, found %d rows", count)
	}

	// The panel must stay fully usable: a valid node right after must succeed.
	goodPayload := map[string]interface{}{
		"name":    "good-node",
		"type":    "ss",
		"config":  `{"server":"good.example.com","server_port":443,"method":"aes-128-gcm","password":"p"}`,
		"enabled": true,
	}
	rec = postJSON(t, handler.CreateNode, http.MethodPost, "/api/nodes", goodPayload, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 after revert, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestUpdateNodeRevertsWhenKernelRejectsConfig(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandlerWithScriptedKernel(t)
	nodeID := insertTestNode(t, handler.db)

	badPayload := map[string]interface{}{
		"name":    "node1",
		"type":    "ss",
		"config":  `{"server":"BAD_MARKER.example.com","server_port":443,"method":"aes-128-gcm","password":"p"}`,
		"enabled": true,
	}

	rec := postJSON(t, handler.UpdateNode, http.MethodPut, "/api/nodes/"+strconv.Itoa(nodeID), badPayload,
		gin.Params{gin.Param{Key: "id", Value: strconv.Itoa(nodeID)}})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for kernel-rejected update, got %d body=%s", rec.Code, rec.Body.String())
	}

	var config string
	if err := handler.db.QueryRow("SELECT config FROM proxy_nodes WHERE id = ?", nodeID).Scan(&config); err != nil {
		t.Fatalf("query config: %v", err)
	}
	if strings.Contains(config, "BAD_MARKER") {
		t.Fatalf("rejected update must be reverted, config still contains bad data: %s", config)
	}
	if !strings.Contains(config, "example.com") {
		t.Fatalf("previous config must be restored, got: %s", config)
	}
}

func TestBatchImportKeepsGoodNodeWhenKernelRejectsPeer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandlerWithScriptedKernel(t)

	payload := map[string]interface{}{
		"content": strings.Join([]string{
			"socks5://user:pass@127.0.0.1:1080#valid-socks",
			"vless://00000000-0000-0000-0000-000000000000@127.0.0.1:443?security=tls&flow=unsupported-flow&detour=valid-socks#bad-vless",
		}, "\n"),
		"enabled": true,
	}
	rec := postJSON(t, handler.BatchImportNodes, http.MethodPost, "/api/nodes/batch-import", payload, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected partial-success status 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	var response struct {
		Total   int `json:"total"`
		Success int `json:"success"`
		Failed  int `json:"failed"`
		Results []struct {
			Success bool   `json:"success"`
			Name    string `json:"name"`
			Error   string `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Total != 2 || response.Success != 1 || response.Failed != 1 {
		t.Fatalf("unexpected partial import summary: %+v body=%s", response, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "decode config: unknown field") {
		t.Fatalf("kernel rejection was not attributed to the bad node: %s", rec.Body.String())
	}

	var count int
	var proxyType, name string
	if err := handler.db.QueryRow("SELECT COUNT(*), MIN(type), MIN(name) FROM proxy_nodes").Scan(&count, &proxyType, &name); err != nil {
		t.Fatalf("query persisted batch: %v", err)
	}
	if count != 1 || proxyType != "socks5" || name != "valid-socks" {
		t.Fatalf("valid SOCKS node was not retained: count=%d type=%q name=%q", count, proxyType, name)
	}
}

func TestBatchImportBadNodesUseLinearBoundedKernelChecks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	callPath := filepath.Join(t.TempDir(), "check-calls")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "check" ]; then
  printf '1\n' >> %s
  if grep -q "unsupported-flow" "$3"; then
    echo "FATAL[0000] decode config: unknown field" >&2
    exit 1
  fi
  exit 0
fi
sleep 300
`, strconv.Quote(callPath))
	handler := newTestHandlerWithKernelScript(t, script)

	const itemCount = 64
	links := make([]string, 0, itemCount)
	for index := 0; index < itemCount; index++ {
		links = append(links, fmt.Sprintf(
			"vless://00000000-0000-0000-0000-%012d@bad-%d.example.test:443?security=tls&flow=unsupported-flow#bad-%d",
			index,
			index,
			index,
		))
	}
	recorder := postJSON(
		t,
		handler.BatchImportNodes,
		http.MethodPost,
		"/api/nodes/batch-import",
		map[string]interface{}{"links": links, "enabled": true},
		nil,
	)
	if recorder.Code != http.StatusOK {
		t.Fatalf("batch import status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Success int `json:"success"`
		Failed  int `json:"failed"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode batch response: %v", err)
	}
	if response.Success != 0 || response.Failed != itemCount {
		t.Fatalf("unexpected batch result: %+v", response)
	}
	callData, err := os.ReadFile(callPath)
	if err != nil {
		t.Fatalf("read sing-box check calls: %v", err)
	}
	callCount := len(strings.Fields(string(callData)))
	if callCount > itemCount+2 {
		t.Fatalf("kernel checks=%d exceed linear bound %d", callCount, itemCount+2)
	}
	if callCount < itemCount+1 {
		t.Fatalf("kernel checks=%d did not validate every rejected candidate", callCount)
	}
}

func TestBatchImportValidationDoesNotHoldNodeWriteLock(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("SBPM_SINGBOX_CHECK_TIMEOUT", "200ms")
	t.Setenv("SBPM_SINGBOX_CHECK_CONCURRENCY", "4")
	t.Setenv("SBPM_BATCH_IMPORT_VALIDATION_TIMEOUT", "800ms")
	startedPath := filepath.Join(t.TempDir(), "hanging-check-started")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "check" ]; then
  if grep -qi "hang-marker" "$3"; then
    touch %s
    sleep 300
  fi
  exit 0
fi
sleep 300
`, strconv.Quote(startedPath))
	handler := newTestHandlerWithKernelScript(t, script)
	handler.db.SetMaxOpenConns(1)

	links := make([]string, 0, 8)
	for index := 0; index < 8; index++ {
		links = append(links, fmt.Sprintf("socks5://user:pass@hang-marker-%d.example.test:1080#hang-%d", index, index))
	}
	batchDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		batchDone <- postJSON(
			t,
			handler.BatchImportNodes,
			http.MethodPost,
			"/api/nodes/batch-import",
			map[string]interface{}{"links": links, "enabled": true},
			nil,
		)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(startedPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("hanging batch validation did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	startedAt := time.Now()
	create := postJSON(
		t,
		handler.CreateNode,
		http.MethodPost,
		"/api/nodes",
		map[string]interface{}{
			"name": "concurrent-create", "type": "direct", "config": `{}`, "enabled": true,
		},
		nil,
	)
	if create.Code != http.StatusCreated {
		t.Fatalf("concurrent create status=%d body=%s", create.Code, create.Body.String())
	}
	if elapsed := time.Since(startedAt); elapsed > 500*time.Millisecond {
		t.Fatalf("concurrent create waited behind batch validation for %s", elapsed)
	}

	select {
	case recorder := <-batchDone:
		if recorder.Code != http.StatusOK {
			t.Fatalf("batch timeout status=%d body=%s", recorder.Code, recorder.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("bounded batch validation did not finish")
	}
}

func TestBatchImportKeepsGoodNodeWhenRealSingBoxRejectsFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, nil)
	useRealSingBoxForChecks(t)

	payload := map[string]interface{}{
		"content": strings.Join([]string{
			"socks5://user:pass@127.0.0.1:1080#real-valid-socks",
			"vless://00000000-0000-0000-0000-000000000000@127.0.0.1:443?security=tls&flow=unsupported-flow&detour=real-valid-socks#real-bad-vless",
		}, "\n"),
		"enabled": true,
	}
	rec := postJSON(t, handler.BatchImportNodes, http.MethodPost, "/api/nodes/batch-import", payload, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected real-kernel partial success, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"success":1`) || !strings.Contains(rec.Body.String(), `"failed":1`) {
		t.Fatalf("real kernel did not isolate unsupported flow: %s", rec.Body.String())
	}
	var count int
	var proxyType string
	if err := handler.db.QueryRow("SELECT COUNT(*), MIN(type) FROM proxy_nodes").Scan(&count, &proxyType); err != nil {
		t.Fatalf("query real-kernel import: %v", err)
	}
	if count != 1 || proxyType != "socks5" {
		t.Fatalf("valid node was lost after real kernel rejection: count=%d type=%q", count, proxyType)
	}
}

func TestBatchImportProtocolMatrixPassesRealSingBoxValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, nil)
	useRealSingBoxForChecks(t)

	vmessJSON, err := json.Marshal(map[string]interface{}{
		"v":    "2",
		"ps":   "VMess HTTP",
		"add":  "127.0.0.1",
		"port": "10082",
		"id":   "11111111-1111-1111-1111-111111111111",
		"aid":  "0",
		"scy":  "auto",
		"net":  "http",
		"host": "vmess.example.com",
		"path": "/vmess",
		"tls":  "",
	})
	if err != nil {
		t.Fatalf("marshal VMess fixture: %v", err)
	}

	ssPassword := "MDEyMzQ1Njc4OWFiY2RlZg=="
	privateKey := "YNXtAzepDqRv9H52osJVDQnznT5AM11eCK3ESpwSt04="
	publicKey := "Z1XXLsKYkYxuiYjJIkRvtIKFepCYHTgON+GwPq7SOV4="
	content := strings.Join([]string{
		"ss://2022-blake3-aes-128-gcm:" + url.QueryEscape(ssPassword) + "@127.0.0.1:10080/?plugin=" + url.QueryEscape("obfs-local;obfs=http;obfs-host=example.com") + "#SS-SIP002",
		"vless://22222222-2222-2222-2222-222222222222@[2001:db8::1]:443?security=tls&type=ws&path=%2Fvless&host=vless.example.com&sni=vless.example.com&allowInsecure=1#VLESS-IPv6",
		"vmess://" + base64.RawURLEncoding.EncodeToString(vmessJSON),
		"trojan://p%40ss@[2001:db8::2]:443?type=h2&host=trojan.example.com&path=%2Ftrojan&sni=trojan.example.com&insecure=1#Trojan-H2",
		"hysteria2://hy%3Apass@127.0.0.1:443,8443-8444/?obfs=salamander&obfs-password=obfs-pass&sni=hy2.example.com&insecure=1#HY2-Hop",
		"tuic://33333333-3333-3333-3333-333333333333:tuic%40pass@127.0.0.1:10443?congestion_control=bbr&udp_relay_mode=native&reduce_rtt=1&disable_sni=1&insecure=1#TUIC",
		"anytls://any%40pass@[2001:db8::3]:443?sni=anytls.example.com&alpn=h2,http/1.1&insecure=1#AnyTLS",
		"socks5h://user%40name:pass%3Aword@127.0.0.1:1080#SOCKS5H",
		"https://http%40user:http%3Apass@127.0.0.1:8443?proxy=1&sni=http.example.com&insecure=1#HTTPS",
		"wireguard://" + url.QueryEscape(privateKey) + "@127.0.0.1:2408?publickey=" + url.QueryEscape(publicKey) + "&ip=172.16.0.2/32&allowedips=0.0.0.0/0,::/0&reserved=1,2,3#WireGuard",
	}, "\n")

	payload := map[string]interface{}{
		"content": content,
		"enabled": true,
	}
	rec := postJSON(t, handler.BatchImportNodes, http.MethodPost, "/api/nodes/batch-import", payload, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("protocol batch import failed real sing-box validation: status=%d body=%s", rec.Code, rec.Body.String())
	}

	var response struct {
		Total   int `json:"total"`
		Success int `json:"success"`
		Failed  int `json:"failed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Total != 10 || response.Success != 10 || response.Failed != 0 {
		t.Fatalf("unexpected import summary: %+v body=%s", response, rec.Body.String())
	}

	var count int
	if err := handler.db.QueryRow("SELECT COUNT(*) FROM proxy_nodes").Scan(&count); err != nil {
		t.Fatalf("count imported nodes: %v", err)
	}
	if count != 10 {
		t.Fatalf("expected all protocol fixtures persisted, got %d", count)
	}
}

func TestCreateDisabledNodeRejectsUnknownProtocol(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, nil)

	payload := map[string]interface{}{
		"name":    "unsupported",
		"type":    "shadowtls",
		"config":  `{}`,
		"enabled": false,
	}
	rec := postJSON(t, handler.CreateNode, http.MethodPost, "/api/nodes", payload, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown protocol must be rejected before persistence, got %d body=%s", rec.Code, rec.Body.String())
	}

	var count int
	if err := handler.db.QueryRow("SELECT COUNT(*) FROM proxy_nodes").Scan(&count); err != nil {
		t.Fatalf("count nodes: %v", err)
	}
	if count != 0 {
		t.Fatalf("unknown disabled protocol must not be stored, found %d rows", count)
	}
}

func TestCreateDisabledNodeRejectsUnknownConfigField(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, nil)

	payload := map[string]interface{}{
		"name":    "unknown-field",
		"type":    "socks5",
		"config":  `{"server":"127.0.0.1","server_port":1080,"silently_dropped":true}`,
		"enabled": false,
	}
	rec := postJSON(t, handler.CreateNode, http.MethodPost, "/api/nodes", payload, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown config fields must not be silently accepted, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestNodeMutationsRejectValuesThatMySQLWouldTruncate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := newTestHandler(t, nil)

	t.Run("create name", func(t *testing.T) {
		payload := map[string]interface{}{
			"name":    strings.Repeat("名", maxNodeNameCharacters+1),
			"type":    "direct",
			"config":  `{}`,
			"enabled": false,
		}
		recorder := postJSON(t, handler.CreateNode, http.MethodPost, "/api/nodes", payload, nil)
		if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "name must not exceed") {
			t.Fatalf("overlong name was not rejected: status=%d body=%s", recorder.Code, recorder.Body.String())
		}
	})

	nodeID := insertTestNode(t, handler.db)
	t.Run("remark", func(t *testing.T) {
		recorder := postJSON(
			t,
			handler.UpdateNodeRemark,
			http.MethodPut,
			fmt.Sprintf("/api/nodes/%d/remark", nodeID),
			map[string]string{"remark": strings.Repeat("r", maxNodeRemarkCharacters+1)},
			ginParams("id", strconv.Itoa(nodeID)),
		)
		if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "remark must not exceed") {
			t.Fatalf("overlong remark was not rejected: status=%d body=%s", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("batch password", func(t *testing.T) {
		recorder := postJSON(
			t,
			handler.BatchSetAuth,
			http.MethodPost,
			"/api/nodes/batch-auth",
			map[string]interface{}{
				"node_ids":     []int{nodeID},
				"username":     "user",
				"password":     strings.Repeat("p", maxInboundCredentialCharacters+1),
				"auth_enabled": true,
			},
			nil,
		)
		if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "password must not exceed") {
			t.Fatalf("overlong password was not rejected: status=%d body=%s", recorder.Code, recorder.Body.String())
		}
	})
}
