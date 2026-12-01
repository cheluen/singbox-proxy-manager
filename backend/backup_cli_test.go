package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"

	"sb-proxy/backend/api"
	"sb-proxy/backend/backup"
	appdb "sb-proxy/backend/database"
	"sb-proxy/backend/models"
)

func TestBackupCLIExportInspectImport(t *testing.T) {
	for _, name := range strings.Fields("DATABASE_URL POSTGRES_DATABASE_URL POSTGRES_URL PGSQL_DATABASE_URL PGSQL MYSQL_DATABASE_URL MYSQL TURSO_DATABASE_URL TURSO_AUTH_TOKEN") {
		t.Setenv(name, "")
	}
	source := t.TempDir()
	t.Setenv("CONFIG_DIR", source)
	t.Setenv("SPM_BACKUP_TEST_PHRASE", "测试口令")
	db, err := appdb.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := models.InitDB(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE node_groups SET name='迁移分组'"); err != nil {
		t.Fatal(err)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("认证模块测试"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE settings SET admin_password=?,auth_generation=9", string(hash)); err != nil {
		t.Fatal(err)
	}
	db.Close()
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	call := func(args ...string) (string, error) {
		var output bytes.Buffer
		err := runBackupCLI(args, stdin, &output, io.Discard)
		return output.String(), err
	}
	if _, err := call("export"); err == nil || !strings.Contains(err.Error(), "--passphrase-env") {
		t.Fatal("非 TTY 应要求环境变量")
	}
	emptyDir := t.TempDir()
	t.Setenv("CONFIG_DIR", emptyDir)
	if _, err := call("export", "--passphrase-env", "SPM_BACKUP_TEST_PHRASE"); err == nil {
		t.Fatal("导出了不存在的 SQLite 数据库")
	}
	if _, err := os.Stat(filepath.Join(emptyDir, "proxy.db")); !os.IsNotExist(err) {
		t.Fatal("导出创建了空数据库", err)
	}
	t.Setenv("CONFIG_DIR", source)
	dir := t.TempDir()
	opts := []string{"export", "--json", "-o", dir, "--modules", "groups", "--no-keys", "--passphrase-env", "SPM_BACKUP_TEST_PHRASE"}
	var result struct {
		Path   string        `json:"path"`
		Counts backup.Counts `json:"counts"`
		Keys   bool          `json:"keys"`
	}
	for range 2 {
		output, err := call(opts...)
		if err != nil || json.Unmarshal([]byte(output), &result) != nil || result.Keys || result.Counts.Groups != 1 {
			t.Fatalf("CLI 导出失败 %v, %q", err, output)
		}
	}
	if !strings.HasSuffix(result.Path, "-2.spm-backup") {
		t.Fatal("CLI 未报告实际文件名")
	}
	if _, err := call("export", "--modules", "auth", "--passphrase-env", "SPM_BACKUP_TEST_PHRASE"); err == nil || !strings.Contains(err.Error(), "--yes-risk") {
		t.Fatal("高风险模块缺少确认")
	}
	exportAuth := func(modules string) string {
		t.Helper()
		output, err := call("export", "--json", "--output", dir, "--modules", modules, "--yes-risk", "--passphrase-env", "SPM_BACKUP_TEST_PHRASE")
		var saved struct {
			Path string `json:"path"`
		}
		if err != nil || json.Unmarshal([]byte(output), &saved) != nil || saved.Path == "" {
			t.Fatal(err)
		}
		return saved.Path
	}
	mixed, authOnly := exportAuth("groups,auth"), exportAuth("auth")
	destination := filepath.Join(t.TempDir(), "new")
	t.Setenv("CONFIG_DIR", destination)
	output, err := call("import", result.Path, "--inspect", "--json", "--passphrase-env", "SPM_BACKUP_TEST_PHRASE")
	var inspection backup.Inspection
	if err != nil || json.Unmarshal([]byte(output), &inspection) != nil || inspection.EnvelopeVersion != 1 || len(inspection.Modules) != 1 {
		t.Fatalf("CLI 预览 %s %v", output, err)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatal("预览创建了目标数据库")
	}
	binary := filepath.Join(t.TempDir(), "sing-box")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n[ \"$1\" = check ]\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SINGBOX_BINARY", binary)
	output, err = call("import", "--file", result.Path, "--modules", "groups", "--passphrase-env", "SPM_BACKUP_TEST_PHRASE", "--json")
	var restored backup.Result
	if err != nil || json.Unmarshal([]byte(output), &restored) != nil || restored.Summary.Groups.Replaced != 1 || len(restored.BackupPaths) != 0 {
		t.Fatalf("CLI 恢复 %s %v", output, err)
	}
	db, err = appdb.Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var name string
	if err := db.QueryRow("SELECT name FROM node_groups WHERE id=1").Scan(&name); err != nil || name != "迁移分组" {
		t.Fatalf("恢复后的分组 %q %v", name, err)
	}
	if _, err := call("import", mixed, "--passphrase-env", "SPM_BACKUP_TEST_PHRASE", "--yes-risk"); err != nil {
		t.Fatal(err)
	}
	if _, err := call("import", authOnly, "--passphrase-env", "SPM_BACKUP_TEST_PHRASE", "--yes-risk"); err == nil || !strings.Contains(err.Error(), "--modules auth --yes-risk") {
		t.Fatal("仅认证备份应要求显式选择", err)
	}
	var generation int
	if err := db.QueryRow("SELECT auth_generation FROM settings").Scan(&generation); err != nil || generation != 0 {
		t.Fatal("默认导入触碰了认证模块", err)
	}
	if _, err := call("import", authOnly, "--modules", "auth", "--yes-risk", "--passphrase-env", "SPM_BACKUP_TEST_PHRASE"); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT auth_generation FROM settings").Scan(&generation); err != nil || generation != 10 {
		t.Fatal("显式认证恢复失败", err)
	}
}

func TestBackupUploadLimitForJSONAndChunkedRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := models.InitDB(db); err != nil {
		t.Fatal(err)
	}
	exported, err := backup.Export(t.Context(), db, "检查", backup.ExportOptions{Modules: []string{backup.Groups}})
	if err != nil {
		t.Fatal(err)
	}
	newRouter := func() *gin.Engine {
		router := gin.New()
		router.Use(apiRequestBodyLimitMiddleware(1 << 20))
		api.NewHandler(db, nil).RegisterBackupRoutes(router.Group("/api"))
		return router
	}
	post := func(router *gin.Engine, action string, body []byte, chunked bool) int {
		req := httptest.NewRequest(http.MethodPost, "/api/backup/"+action, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if chunked {
			req.ContentLength = -1
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code == http.StatusRequestEntityTooLarge {
			var response struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || response.Code != "upload_too_large" {
				t.Fatalf("%s 超限错误码 %q %v", action, response.Code, err)
			}
		}
		return rec.Code
	}
	body, err := json.Marshal(gin.H{"content": strings.Repeat(" ", 1<<20) + exported.Content, "passphrase": "检查"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BACKUP_MAX_UPLOAD_BYTES", "")
	router := newRouter()
	if status := post(router, "inspect", body, false); status != 200 {
		t.Fatalf("预览大文件 %d", status)
	}
	if status := post(router, "export", body, false); status != 413 {
		t.Fatalf("导出接口大小限制 %d", status)
	}
	t.Setenv("BACKUP_MAX_UPLOAD_BYTES", "1048576")
	router = newRouter()
	for _, action := range []string{"inspect", "import"} {
		for _, chunked := range []bool{true, false} {
			if status := post(router, action, body, chunked); status != 413 {
				t.Fatalf("%s chunked=%t status=%d", action, chunked, status)
			}
		}
	}
}
