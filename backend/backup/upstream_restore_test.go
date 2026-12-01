package backup

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"sb-proxy/backend/models"
)

func restoreGroup(id int) GroupRecord {
	return GroupRecord{ID: id, Name: fmt.Sprintf("分组 %d", id), AllocatePort: true, StartPort: 20000, SubscriptionIntervalMinutes: 60}
}

func restoreNode(id, group int, mode string) NodeRecord {
	return NodeRecord{ID: id, GroupID: group, Name: fmt.Sprintf("节点 %d", id), Type: "direct", Config: "{}", Enabled: true, InboundMode: "mixed", UpstreamMode: mode}
}

func TestUnavailableUpstreamsDisableDependents(t *testing.T) {
	for _, reason := range []string{"missing_file", "redacted"} {
		t.Run(reason, func(t *testing.T) {
			db := testDB(t)
			seedNode(t, db, 90, 0, "direct", "{}")
			execDB(t, db, `UPDATE proxy_nodes SET upstream_mode='group' WHERE id=90`)
			bundle := testBundle(Groups, Nodes, Settings)
			first, healthy, globalOnly := restoreGroup(1), restoreGroup(2), restoreGroup(3)
			first.UpstreamEnabled, healthy.UpstreamEnabled = true, true
			healthy.UpstreamType, healthy.UpstreamConfig = "direct", "{}"
			bundle.Settings = &SettingsRecord{GlobalUpstreamEnabled: true}
			if reason == "missing_file" {
				path := filepath.Join(t.TempDir(), "missing")
				first.UpstreamType, first.UpstreamConfig = "ssh", fmt.Sprintf(`{"private_key_path":%q}`, path)
				bundle.Settings.GlobalUpstreamType, bundle.Settings.GlobalUpstreamConfig = "trojan", fmt.Sprintf(`{"tls_options":{"ech":{"config_path":%q}}}`, path)
			} else {
				bundle.Keys = false
				first.UpstreamType, first.UpstreamConfig = "trojan", "{}"
				bundle.Settings.GlobalUpstreamType, bundle.Settings.GlobalUpstreamConfig = "tuic", "{}"
			}
			bundle.Groups = []GroupRecord{first, healthy, globalOnly}
			bundle.Nodes = []NodeRecord{restoreNode(1, 1, "group"), restoreNode(2, 1, "global"), restoreNode(3, 2, "global"), restoreNode(4, 3, "global"), restoreNode(5, 1, "none")}
			result, err := restoreDB(t, db, &bundle, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			var enabled bool
			if err := db.QueryRow("SELECT global_upstream_enabled FROM settings").Scan(&enabled); err != nil || enabled {
				t.Fatal("损坏的全局上游未关闭", err)
			}
			if err := db.QueryRow("SELECT upstream_enabled FROM node_groups WHERE id=1").Scan(&enabled); err != nil || enabled {
				t.Fatal("损坏的分组上游未关闭", err)
			}
			warnings := strings.Join(result.Warnings, "\n")
			for id, want := range map[int]bool{1: false, 2: false, 3: true, 4: false, 5: true, 90: false} {
				node, err := models.LoadProxyNode(t.Context(), db, id)
				if err != nil || node.Enabled != want {
					t.Fatalf("节点 %d 启用状态=%v 期望=%v %v", id, node.Enabled, want, err)
				}
				if !want && !strings.Contains(warnings, fmt.Sprintf("节点 %d ", id)) {
					t.Fatalf("缺少节点 %d 的停用提示", id)
				}
			}
			if reason == "missing_file" && strings.Count(warnings, "本机缺少所需文件") != 2 {
				t.Fatal(warnings)
			}
		})
	}
}

func TestKeyedBackupPreservesOptionalEmptyPasswords(t *testing.T) {
	db := testDB(t)
	bundle := testBundle(Groups, Nodes, Settings)
	group := restoreGroup(1)
	group.UpstreamEnabled, group.UpstreamType, group.UpstreamConfig = true, "anytls", "{}"
	bundle.Groups = []GroupRecord{group}
	bundle.Settings = &SettingsRecord{GlobalUpstreamEnabled: true, GlobalUpstreamType: "hy2", GlobalUpstreamConfig: "{}"}
	for index, protocol := range []string{"trojan", "hy2", "anytls"} {
		node := restoreNode(index+1, 1, "custom")
		node.Type = protocol
		node.UpstreamType, node.UpstreamConfig = "trojan", "{}"
		bundle.Nodes = append(bundle.Nodes, node)
	}
	result, err := restoreDB(t, db, &bundle, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM proxy_nodes WHERE enabled").Scan(&count); err != nil || count != 3 || len(result.MissingCredentials) != 0 {
		t.Fatal("含密钥备份改变了空密码节点", err)
	}
	settings, err := models.LoadRuntimeSettings(t.Context(), db)
	if err != nil || !settings.GlobalUpstreamEnabled || !settings.GroupUpstreams[1].Enabled {
		t.Fatal("含密钥备份改变了上游状态", err)
	}
}

func TestRestorePortsFollowGroupAndManagementListener(t *testing.T) {
	for _, port := range []string{"", "30008"} {
		t.Run("port="+port, func(t *testing.T) {
			t.Setenv("PORT", port)
			db := testDB(t)
			manager := 30000
			if port != "" {
				manager = 30008
			}
			seedNode(t, db, 90, 27000, "direct", "{}")
			execDB(t, db, "UPDATE proxy_nodes SET inbound_port_pinned=TRUE")
			group := restoreGroup(1)
			group.AllocatePort = false
			bundle := testBundle(Groups, Nodes)
			bundle.Groups = []GroupRecord{group, restoreGroup(2)}
			for index, requested := range []int{manager - 1, manager - 1, 27000, manager} {
				node := restoreNode(index+1, 2, "none")
				node.InboundPort = requested
				bundle.Nodes = append(bundle.Nodes, node)
			}
			result, err := restoreDB(t, db, &bundle, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			for id, want := range map[int]int{90: 0, 1: manager - 1, 2: manager + 1, 3: 27000, 4: manager + 2} {
				node, err := models.LoadProxyNode(t.Context(), db, id)
				if err != nil || node.InboundPort != want || node.InboundPortPinned {
					t.Fatalf("节点 %d 端口=%d 期望=%d %v", id, node.InboundPort, want, err)
				}
			}
			if len(result.Warnings) != 2 {
				t.Fatalf("端口重新分配提示 %v", result.Warnings)
			}
		})
	}
}
