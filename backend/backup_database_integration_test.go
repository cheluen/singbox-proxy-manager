package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"sb-proxy/backend/api"
	"sb-proxy/backend/backup"
	"sb-proxy/backend/models"
	"sb-proxy/backend/services"
)

func verifyEncryptedBackup(t *testing.T, db *sql.DB) {
	t.Helper()
	resetApplicationTables(t, db)
	defer resetApplicationTables(t, db)
	if err := models.InitDB(db); err != nil {
		t.Fatal(err)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("恢复测试"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE settings SET admin_password=?,auth_generation=3 WHERE singleton_key=1", string(hash)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO admin_sessions (token_hash,auth_generation,expires_at) VALUES ('backup-session',3,?)`, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	exported, err := backup.Export(t.Context(), db, "集成口令", backup.ExportOptions{Modules: []string{backup.Groups, backup.Nodes, backup.Settings, backup.Auth}, IncludeKeys: true, AcknowledgeRisk: true})
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := backup.Decrypt([]byte(exported.Content), "集成口令")
	if err != nil {
		t.Fatal(err)
	}
	bundle.Groups[0].ID = 750
	bundle.Nodes = []backup.NodeRecord{{ID: 850, GroupID: 750, Name: "恢复节点", Type: "direct", Config: "{}", InboundPort: 31011, Enabled: true}}
	if _, err := db.Exec("DELETE FROM admin_sessions"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "sing-box")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n[ \"$1\" = check ]\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	handler := api.NewHandler(db, services.NewSingBoxService(dir, services.WithBinaryPath(binary)))
	for iteration := range 2 {
		result, err := handler.RestoreBackup(t.Context(), bundle, nil, true, false)
		if err != nil {
			t.Fatal(err)
		}
		if summary := result.Summary; summary.Nodes.Added != 1-iteration || summary.Auth.SessionsDeduped != iteration || summary.Auth.SessionsAdded != 1-iteration {
			t.Fatalf("恢复计数错误：%+v", summary)
		}
	}
	for _, test := range []struct {
		query, lookup string
		minimum       int
	}{
		{`INSERT INTO node_groups (name,sort_order,start_port,upstream_config) VALUES ('after-restore',0,31000,'')`, `SELECT id FROM node_groups WHERE name='after-restore'`, 750},
		{`INSERT INTO proxy_nodes (group_id,name,type,config,sort_order,upstream_config) VALUES (750,'after-restore','direct','{}',0,'')`, `SELECT id FROM proxy_nodes WHERE name='after-restore'`, 850},
	} {
		if _, err := db.Exec(test.query); err != nil {
			t.Fatal(err)
		}
		var id int
		if err := db.QueryRow(test.lookup).Scan(&id); err != nil || id <= test.minimum {
			t.Fatalf("恢复后生成的 ID=%d，最低显式 ID=%d，错误 %v", id, test.minimum, err)
		}
	}
}
