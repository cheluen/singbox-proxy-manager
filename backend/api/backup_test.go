package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"sb-proxy/backend/backup"
	"sb-proxy/backend/models"
)

func TestBackupAPIUploadDownloadAndErrors(t *testing.T) {
	handler := newTestHandler(t, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	routes := router.Group("/api", handler.AuthMiddleware())
	handler.RegisterBackupRoutes(routes)
	const token = "备份路由会话"
	if _, err := handler.db.Exec(`INSERT INTO admin_sessions(token_hash,auth_generation,expires_at) VALUES (?,0,?)`, hashSessionToken(token), time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	call := func(path, media string, raw []byte, authenticate bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/backup/"+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", media)
		if authenticate {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	encode := func(value any) []byte {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	request := encode(gin.H{"modules": []string{"groups"}, "passphrase": "口令", "passphrase_confirm": "口令"})
	if got := call("export", "application/json", request, false); got.Code != 401 {
		t.Fatal("导出路由未要求登录")
	}
	response := call("export", "application/json", request, true)
	var exported backup.Exported
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &exported) != nil || exported.Content == "" || exported.Counts.Groups != 1 || !exported.Keys || exported.SizeBytes != len(exported.Content) {
		t.Fatalf("导出 %d", response.Code)
	}
	download := call("export?download=1", "application/json", request, true)
	if download.Code != 200 || download.Header().Get("Content-Type") != "application/octet-stream" || !strings.Contains(download.Header().Get("Content-Disposition"), exported.Filename) {
		t.Fatal("下载文件头无效")
	}
	if _, err := backup.Decrypt(download.Body.Bytes(), "口令"); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		content, passphrase, code string
		status                    int
	}{{"invalid", "口令", backup.CodeNotBackupFile, 400}, {`{"format":"spm-backup",`, "口令", backup.CodeCorruptedFile, 400}, {`{"format":"spm-backup","version":2,"kdf":"pbkdf2-sha256"}`, "口令", backup.CodeUnsupportedVersion, 422}, {exported.Content, "错口令", backup.CodeInvalidPassphraseOrTampered, 400}} {
		for _, action := range []string{"inspect", "import"} {
			response := call(action, "application/json", encode(gin.H{"content": test.content, "passphrase": test.passphrase}), true)
			var body backup.BackupError
			json.Unmarshal(response.Body.Bytes(), &body)
			if response.Code != test.status || body.Code != test.code || body.Message == "" {
				t.Fatalf("%s => %d %s", action, response.Code, body.Code)
			}
		}
	}
	for _, action := range []string{"inspect", "import"} {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		part, err := form.CreateFormFile("file", "test.spm-backup")
		if err != nil {
			t.Fatal(err)
		}
		part.Write([]byte(exported.Content))
		form.WriteField("passphrase", "口令")
		form.WriteField("modules", `["groups"]`)
		form.WriteField("acknowledge_risk", "false")
		form.Close()
		if result := call(action, form.FormDataContentType(), body.Bytes(), true); result.Code != 200 {
			t.Fatalf("multipart %s: %d %s", action, result.Code, result.Body.String())
		}
		if result := call(action, "application/json", encode(gin.H{"content": exported.Content, "passphrase": "口令"}), true); result.Code != 200 {
			t.Fatalf("JSON %s: %d %s", action, result.Code, result.Body.String())
		}
	}
}

func TestBackupRuntimeRollbackAndSnapshot(t *testing.T) {
	handler := newTestHandlerWithScriptedKernel(t)
	const oldConfig = `{"log":{"level":"warn"}}`
	path := handler.singBoxService.ConfigPath()
	if err := os.WriteFile(path, []byte(oldConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	group := firstTestGroup(t, handler.db)
	bundle := backup.Bundle{Version: 1, Created: time.Now().UTC().Format(time.RFC3339), App: "1.0.0", Keys: true, Modules: []string{backup.Nodes}, Nodes: []backup.NodeRecord{{ID: 100, GroupID: group.ID, Name: "候选", Type: "http", Config: `{"server":"BAD_MARKER.invalid","server_port":8080}`, Enabled: true}}}
	if _, err := handler.RestoreBackup(t.Context(), &bundle, nil, false, true); err == nil {
		t.Fatal("损坏的运行时配置通过校验")
	}
	verify := func() {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil || string(content) != oldConfig {
			t.Fatal("运行时已被覆盖")
		}
		var count int
		if err := handler.db.QueryRow("SELECT COUNT(*) FROM proxy_nodes").Scan(&count); err != nil || count != 0 {
			t.Fatal("候选节点未回滚")
		}
	}
	verify()
	bundle.Nodes[0].Config = `{"server":"valid.invalid","server_port":8080}`
	if _, err := handler.db.Exec(`CREATE TRIGGER fail_restore BEFORE INSERT ON proxy_nodes BEGIN SELECT RAISE(ABORT,'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := handler.RestoreBackup(t.Context(), &bundle, nil, false, true); err == nil {
		t.Fatal("数据库写入失败未回滚运行时")
	}
	verify()
	if _, err := handler.db.Exec("DROP TRIGGER fail_restore"); err != nil {
		t.Fatal(err)
	}
	result, err := handler.RestoreBackup(t.Context(), &bundle, nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.BackupPaths) != 1 || filepath.Dir(result.BackupPaths[0]) != filepath.Join(filepath.Dir(path), "backups") {
		t.Fatalf("备份路径 %v", result.BackupPaths)
	}
	content, err := os.ReadFile(result.BackupPaths[0])
	info, statErr := os.Stat(result.BackupPaths[0])
	if err != nil || statErr != nil || string(content) != oldConfig || info.Mode().Perm() != 0o600 {
		t.Fatal("运行时备份内容或权限不正确")
	}
}

func TestBackupReconcilesManualPoliciesAndSkipsUnchangedRuntime(t *testing.T) {
	handler := newTestHandler(t, nil)
	group := firstTestGroup(t, handler.db)
	for _, record := range []struct {
		id               int
		protocol, config string
	}{{10, "direct", "{}"}, {11, "direct", "{}"}, {12, "failover", `{"member_ids":[10,11,999]}`}} {
		if _, err := handler.db.Exec(`INSERT INTO proxy_nodes (id,group_id,name,type,config,sort_order) VALUES (?,?,'local',?,?,0)`, record.id, group.ID, record.protocol, record.config); err != nil {
			t.Fatal(err)
		}
	}
	bundle := backup.Bundle{Version: 1, Created: time.Now().UTC().Format(time.RFC3339), App: "1.0.0", Keys: true, Modules: []string{backup.Nodes}, Nodes: []backup.NodeRecord{{ID: 10, GroupID: group.ID, Name: "变更为策略", Type: "failover", Config: `{"member_ids":[11]}`, Enabled: true, InboundMode: "mixed", UpstreamMode: "none"}}}
	if _, err := handler.RestoreBackup(t.Context(), &bundle, nil, false, true); err != nil {
		t.Fatal(err)
	}
	policy, err := models.LoadProxyNode(t.Context(), handler.db, 12)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := policy.ParseConfig()
	if err != nil {
		t.Fatal(err)
	}
	if members := parsed.(*models.PolicyConfig).MemberIDs; len(members) != 1 || members[0] != 11 {
		t.Fatalf("手选策略含失效或嵌套成员 %v", members)
	}
	path := handler.singBoxService.ConfigPath()
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	status := handler.singBoxService.RuntimeStatus()
	if !status.Running || status.PID == 0 {
		t.Fatal("首次导入没有启动内核")
	}
	lastGood, err := os.Stat(path + ".last-good")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SINGBOX_BINARY", filepath.Join(t.TempDir(), "unavailable"))
	check := func(bundle *backup.Bundle) {
		t.Helper()
		result, err := handler.RestoreBackup(t.Context(), bundle, nil, false, true)
		if err != nil {
			t.Fatal(err)
		}
		current, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(current, original) || len(result.BackupPaths) != 0 {
			t.Fatal("运行态相同仍改写了内核配置或生成备份", err)
		}
		active, err := os.Stat(path + ".last-good")
		if err != nil || !os.SameFile(active, lastGood) || handler.singBoxService.RuntimeStatus() != status {
			t.Fatal("运行态相同仍重启了内核或替换了已生效配置", err)
		}
	}
	check(&bundle)
	bundle.Nodes = nil
	bundle.Modules = []string{backup.Settings}
	bundle.Settings = &backup.SettingsRecord{NodeListColumnWidths: map[string]int{"name": 251}}
	check(&bundle)
	var widths string
	if err := handler.db.QueryRow("SELECT node_list_column_widths FROM settings").Scan(&widths); err != nil || widths != `{"name":251}` {
		t.Fatal("免重启恢复未提交列宽", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "backups")); !os.IsNotExist(err) {
		t.Fatal("重复导入创建了额外的备份目录", err)
	}
}
