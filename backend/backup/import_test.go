package backup

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	appdb "sb-proxy/backend/database"
	"sb-proxy/backend/models"
)

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if err := models.InitDB(db); err != nil {
		t.Fatal(err)
	}
	return db
}

func execDB(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func restoreDB(t *testing.T, db *sql.DB, bundle *Bundle, modules []string, risk bool) (*Result, error) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	plan, err := Plan(t.Context(), tx, bundle, modules, risk)
	if err != nil {
		return nil, err
	}
	if err := plan.Apply(t.Context(), tx, appdb.DialectFor(db)); err != nil {
		return nil, err
	}
	return &plan.Result, tx.Commit()
}

func seedNode(t *testing.T, db *sql.DB, id, port int, protocol, config string) {
	t.Helper()
	execDB(t, db, `INSERT INTO proxy_nodes (id,group_id,name,type,config,sort_order,inbound_port) VALUES (?,1,?,?,?,0,?)`, id, fmt.Sprint("本机", id), protocol, config, models.NullablePort(port))
}

func TestExportFailClosedAndNoSecrets(t *testing.T) {
	db := testDB(t)
	seedNode(t, db, 1, 0, "trojan", `{"password":"仅限本机"}`)
	execDB(t, db, `UPDATE proxy_nodes SET username='user',password='仅限本机',upstream_type='http',upstream_config='{"headers":{"Authorization":"仅限本机","Host":"keep"}}'`)
	execDB(t, db, `UPDATE node_groups SET subscription_url='https://test.invalid/仅限本机',upstream_type='vless',upstream_config='{"uuid":"仅限本机"}'`)
	execDB(t, db, `UPDATE settings SET log_settings_json='仅限日志',inbound_tls_cert_path='仅限证书',global_upstream_type='hy2',global_upstream_config='{"password":"仅限本机"}'`)
	execDB(t, db, `UPDATE proxy_nodes SET subscription_key='仅限订阅指纹'`)
	exported, err := Export(t.Context(), db, "口令", ExportOptions{Modules: []string{Groups, Nodes, Settings}})
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := Decrypt([]byte(exported.Content), "口令")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(bundle)
	if strings.Contains(string(raw), "仅限") || !bundle.Groups[0].HadSubscriptionURL || bundle.Nodes[0].Username != "user" || !strings.Contains(bundle.Nodes[0].UpstreamConfig, "keep") || bundle.Auth != nil {
		t.Fatal("脱敏快照字段不正确")
	}
	if _, err := restoreDB(t, db, bundle, []string{Nodes}, false); err != nil {
		t.Fatal(err)
	}
	var fingerprint string
	if err := db.QueryRow("SELECT subscription_key FROM proxy_nodes WHERE id=1").Scan(&fingerprint); err != nil || fingerprint != "仅限订阅指纹" {
		t.Fatalf("本机订阅指纹未保留：%v", err)
	}
	for _, opts := range []ExportOptions{{Modules: []string{Auth}, AcknowledgeRisk: true}, {Modules: []string{Auth}, IncludeKeys: true}, {Modules: []string{}}, {Modules: []string{"logs"}}} {
		_, err := Export(t.Context(), db, "口令", opts)
		requireCode(t, err, CodeInvalidRequest)
	}
	for _, test := range []struct{ table, column, module string }{{"proxy_nodes", "config", Nodes}, {"proxy_nodes", "upstream_config", Nodes}, {"node_groups", "upstream_config", Groups}, {"settings", "global_upstream_config", Settings}, {"settings", "node_list_column_widths", Settings}} {
		t.Run(test.column, func(t *testing.T) {
			var old string
			if err := db.QueryRow("SELECT " + test.column + " FROM " + test.table).Scan(&old); err != nil {
				t.Fatal(err)
			}
			defer execDB(t, db, "UPDATE "+test.table+" SET "+test.column+"=?", old)
			invalid := []string{"{", `{"server_port":[]}`}
			if test.column == "config" {
				invalid = append(invalid, "")
			}
			for _, value := range invalid {
				execDB(t, db, "UPDATE "+test.table+" SET "+test.column+"=?", value)
				for _, keys := range []bool{true, false} {
					out, err := Export(t.Context(), db, "口令", ExportOptions{Modules: []string{test.module}, IncludeKeys: keys})
					requireCode(t, err, CodeCorruptedSourceData)
					if out != nil {
						t.Fatal("损坏配置被打包")
					}
				}
			}
		})
	}
	execDB(t, db, `UPDATE proxy_nodes SET upstream_type='failover',upstream_config='{"member_ids":[3]}'`)
	_, err = Export(t.Context(), db, "口令", ExportOptions{Modules: []string{Nodes}, IncludeKeys: true})
	requireCode(t, err, CodeCorruptedSourceData)
	execDB(t, db, "DROP TABLE proxy_nodes")
	if out, err := Export(t.Context(), db, "口令", ExportOptions{Modules: []string{Nodes}}); err == nil || out != nil {
		t.Fatal("忽略了查询失败")
	}
	execDB(t, db, "UPDATE settings SET admin_password='damaged'")
	_, err = Export(t.Context(), db, "口令", ExportOptions{Modules: []string{Auth}, IncludeKeys: true, AcknowledgeRisk: true})
	requireCode(t, err, CodeCorruptedSourceData)
}

func TestRestoreDependenciesSecretsAndLocalSettings(t *testing.T) {
	db := testDB(t)
	execDB(t, db, `UPDATE settings SET log_settings_json='本机日志',inbound_tls_cert_path='本机证书',inbound_tls_key_path='本机私钥', start_port=30012,global_upstream_type='trojan',global_upstream_config='{"password":"仅全局"}'`)
	execDB(t, db, `UPDATE node_groups SET subscription_url='https://local.invalid/secret',upstream_enabled=TRUE,upstream_type='trojan',upstream_config='{"password":"仅分组"}' WHERE id=1`)
	seedNode(t, db, 10, 30010, "http", `{"server":"old","username":"out","password":"仅出站","headers":{"Authorization":"仅头"}}`)
	execDB(t, db, `UPDATE proxy_nodes SET username='in',password='仅入站',upstream_mode='custom',upstream_type='trojan',upstream_config='{"password":"仅上游"}' WHERE id=10`)
	seedNode(t, db, 11, 30011, "direct", "{}")
	seedNode(t, db, 99, 30003, "direct", "{}")
	bundle := testBundle(Nodes, Settings, Groups)
	bundle.Keys = false
	group := GroupRecord{ID: 1, Name: "新名", AllocatePort: true, StartPort: 30001, SubscriptionIntervalMinutes: 60, HadSubscriptionURL: true, UpstreamEnabled: true, UpstreamType: "trojan", UpstreamConfig: "{}"}
	group2 := group
	group2.ID = 2
	group2.Name = "新增"
	bundle.Groups = []GroupRecord{group, group2}
	bundle.Settings = &SettingsRecord{GlobalUpstreamEnabled: true, GlobalUpstreamType: "trojan", GlobalUpstreamConfig: `{"server":"new"}`, NodeListColumnWidths: map[string]int{"name": 280}}
	entry := func(id, groupID, port int, protocol, config string) NodeRecord {
		return NodeRecord{ID: id, GroupID: groupID, Name: fmt.Sprint("节点", id), Type: protocol, Config: config, Enabled: true, InboundPort: port}
	}
	updated := entry(10, 1, 30011, "http", `{"server":"new","username":"out","headers":{"Host":"new"}}`)
	updated.Username = "in"
	updated.UpstreamMode = "custom"
	updated.UpstreamType = "trojan"
	updated.UpstreamConfig = "{}"
	https := entry(30, 1, 0, "direct", "{}")
	https.InboundMode = "https"
	t.Setenv("CONFIG_DIR", t.TempDir())
	t.Setenv("CERTS_DIR", t.TempDir())
	ssh := entry(31, 1, 0, "ssh", `{"server":"test","private_key_path":"/spm-unavailable-test-key"}`)
	tls := entry(36, 1, 0, "trojan", `{"tls_options":{"ech":{"config_path":"/spm-unavailable-ech"}}}`)
	tooLong := entry(33, 1, 0, "direct", "{}")
	tooLong.Name = strings.Repeat("长", 256)
	bundle.Nodes = []NodeRecord{entry(24, 2, 0, "failover", `{"member_ids":[22,1777]}`), updated, entry(11, 1, 30010, "direct", "{}"), entry(22, 2, 30003, "ss", `{"server":"new"}`), https, ssh, entry(32, 9999, 0, "direct", "{}"), tooLong, entry(34, 1, 0, "urltest", `{"member_ids":[24]}`), entry(35, 1, 0, "direct", `{"unknown":7}`), tls}
	selectedBackup := bundle
	selectedBackup.Nodes = []NodeRecord{entry(22, 2, 30003, "ss", `{"server":"new"}`)}
	result, err := restoreDB(t, db, &selectedBackup, []string{Nodes}, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Summary.Nodes != (Changes{Skipped: 1}) || result.Summary.Groups.Added != 0 || result.Summary.Settings.Updated {
		t.Fatal("选择恢复越界")
	}
	result, err = restoreDB(t, db, &bundle, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.ModulesApplied, []string{Groups, Nodes, Settings}) || result.Summary.Groups != (Changes{Added: 1, Replaced: 1}) || result.Summary.Nodes != (Changes{Added: 2, Replaced: 2, Skipped: 7}) {
		t.Fatalf("恢复摘要 %+v, skipped=%v", result.Summary, result.Skipped)
	}
	if len(result.MissingCredentials) != 2 || !result.MissingCredentials[0].AutoDisabled || !result.MissingCredentials[1].AutoDisabled || len(result.Warnings) < 2 {
		t.Fatalf("缺失凭据或警告 %v %v", result.MissingCredentials, result.Warnings)
	}
	var logSettings, cert, key, global string
	var start int
	if err := db.QueryRow("SELECT log_settings_json,inbound_tls_cert_path,inbound_tls_key_path,start_port,global_upstream_config FROM settings").Scan(&logSettings, &cert, &key, &start, &global); err != nil || logSettings != "本机日志" || cert != "本机证书" || key != "本机私钥" || start != 30012 || !strings.Contains(global, "仅全局") {
		t.Fatal("本机设置未保留", err)
	}
	read := func(id int) models.ProxyNode {
		node, err := models.LoadProxyNode(t.Context(), db, id)
		if err != nil {
			t.Fatal(err)
		}
		return node
	}
	if node := read(10); node.Password != "仅入站" || !strings.Contains(node.Config, "仅出站") || !strings.Contains(node.Config, "仅头") || !strings.Contains(node.UpstreamConfig, "仅上游") || node.InboundPort != 30011 {
		t.Fatal("同 ID 凭据或互换端口错误")
	}
	if node := read(22); node.Enabled || node.InboundPort != 30004 || read(11).InboundPort != 30010 || read(99).InboundPort != 30003 {
		t.Fatal("冲突端口、自动禁用或本机独有节点错误")
	}
	if node := read(24); strings.Contains(node.Config, "1777") || !strings.Contains(node.Config, "22") {
		t.Fatal("失效策略成员未清理")
	}
	stored, err := models.LoadGroup(t.Context(), db, 1)
	if err != nil || stored.SubscriptionURL != "https://local.invalid/secret" || !strings.Contains(stored.UpstreamConfig, "仅分组") {
		t.Fatal("分组凭据未保留")
	}
	group2Stored, err := models.LoadGroup(t.Context(), db, 2)
	if err != nil || group2Stored.UpstreamEnabled {
		t.Fatal("缺少凭据的新分组上游未禁用")
	}
}

func TestAuthIdempotentAndAtomic(t *testing.T) {
	db := testDB(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("认证测试"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	bundle := testBundle(Groups, Auth)
	bundle.Groups = []GroupRecord{{ID: 7, Name: "事务", StartPort: 31000, SubscriptionIntervalMinutes: 60}}
	now := time.Now()
	bundle.Auth = &AuthRecord{AdminPassword: string(hash), AdminPasswordEnvFingerprint: "fingerprint", Generation: 4, Sessions: []SessionRecord{{TokenHash: "active", Generation: 4, ExpiresAt: now.Unix() + 3600, CreatedAt: now.UTC()}, {TokenHash: "expired", ExpiresAt: now.Unix() - 5}}}
	bundle.Auth.Sessions[0].UserAgent, bundle.Auth.Sessions[0].IP = strings.Repeat("字", 513), strings.Repeat("地", 129)
	bundle.Auth.Sessions = append(bundle.Auth.Sessions, SessionRecord{TokenHash: "old-archive", Generation: 3, ExpiresAt: now.Unix() + 3600})
	execDB(t, db, `INSERT INTO admin_sessions(token_hash,auth_generation,expires_at) VALUES ('revoked',4,?),('local-active',0,?)`, now.Unix()+3600, now.Unix()+3600)
	execDB(t, db, "CREATE TRIGGER fail_session BEFORE INSERT ON admin_sessions BEGIN SELECT RAISE(ABORT,'injected'); END")
	if _, err := restoreDB(t, db, &bundle, nil, true); err == nil {
		t.Fatal("未中止事务")
	}
	var generation, count int
	db.QueryRow("SELECT auth_generation FROM settings").Scan(&generation)
	db.QueryRow("SELECT COUNT(*) FROM node_groups WHERE id=7").Scan(&count)
	if generation != 0 || count != 0 {
		t.Fatal("认证事务部分提交")
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM admin_sessions").Scan(&count); err != nil || count != 2 {
		t.Fatal("认证清理没有随恢复回滚", err)
	}
	execDB(t, db, "DROP TRIGGER fail_session")
	for index := range 2 {
		result, err := restoreDB(t, db, &bundle, nil, true)
		if err != nil || result.Summary.Auth.PasswordUpdated != (index == 0) || result.Summary.Auth.SessionsAdded != 1-index || result.Summary.Auth.SessionsDeduped != index || strings.Contains(strings.Join(result.Warnings, " "), "ADMIN_PASSWORD") != (index == 0) {
			t.Fatalf("幂等性 %v %v", result, err)
		}
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM admin_sessions").Scan(&count); err != nil || count != 1 {
		t.Fatal("恢复使已撤销会话复活", err)
	}
	execDB(t, db, `INSERT INTO admin_sessions (token_hash,auth_generation,expires_at) VALUES ('stale',3,?)`, now.Unix()+3600)
	execDB(t, db, `INSERT INTO admin_sessions (token_hash,auth_generation,expires_at) VALUES ('expired',4,1)`)
	out, err := Export(t.Context(), db, "会话", ExportOptions{Modules: []string{Auth}, IncludeKeys: true, AcknowledgeRisk: true})
	if err != nil || out.Counts.AuthSessions != 1 || out.Counts.AuthPassword != 1 {
		t.Fatalf("导出计数 %v", err)
	}
	restored, err := Decrypt([]byte(out.Content), "会话")
	if err != nil || len(restored.Auth.Sessions) != 1 || restored.Auth.Sessions[0].TokenHash != "active" || restored.Auth.AdminPassword != string(hash) || restored.Auth.Generation != 5 || restored.Auth.Sessions[0].Generation != 5 {
		t.Fatal("认证快照内容错误", err)
	}
	if restored.Auth.Sessions[0].UserAgent != strings.Repeat("字", 512) || restored.Auth.Sessions[0].IP != strings.Repeat("地", 128) {
		t.Fatal("会话审计字段未按字符截断")
	}
	execDB(t, db, `INSERT INTO admin_sessions(token_hash,auth_generation,expires_at) VALUES ('other-valid',?,?)`, restored.Auth.Generation, now.Unix()+3600)
	if _, err := restoreDB(t, db, &bundle, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM admin_sessions WHERE token_hash IN ('active','other-valid')").Scan(&count); err != nil || count != 2 {
		t.Fatal("重复恢复清除了现有有效会话", err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM admin_sessions").Scan(&count); err != nil || count != 2 {
		t.Fatal("过期或异代会话未清理", err)
	}
	secondHash, err := bcrypt.GenerateFromPassword([]byte("另一个密码"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	bundle.Auth = restored.Auth
	bundle.Auth.AdminPassword = string(secondHash)
	result, err := restoreDB(t, db, &bundle, nil, true)
	if err != nil || !result.Summary.Auth.PasswordUpdated || result.Summary.Auth.SessionsAdded != 1 {
		t.Fatal("同代更换密码时未撤销旧会话", err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM admin_sessions WHERE token_hash='other-valid'").Scan(&count); err != nil || count != 0 {
		t.Fatal("更换密码后本机旧令牌依然有效", err)
	}
	if err := db.QueryRow("SELECT auth_generation FROM settings").Scan(&generation); err != nil || generation != 6 {
		t.Fatalf("同代换密后认证代数 = %d，期望 6，错误 %v", generation, err)
	}
	result, err = restoreDB(t, db, &bundle, nil, true)
	if err != nil || result.Summary.Auth.PasswordUpdated || result.Summary.Auth.SessionsDeduped != 1 || result.Summary.Auth.SessionsAdded != 0 {
		t.Fatal("重复导入同代换密备份未去重", err)
	}
	bundle.Auth.Generation = 40
	bundle.Auth.Sessions = []SessionRecord{{TokenHash: "another", Generation: 40, ExpiresAt: now.Unix() + 3600}}
	result, err = restoreDB(t, db, &bundle, nil, true)
	if err != nil || result.Summary.Auth.PasswordUpdated || result.Summary.Auth.SessionsAdded != 1 {
		t.Fatal("相同密码的异代备份未合并有效会话", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM admin_sessions JOIN settings ON settings.auth_generation=admin_sessions.auth_generation WHERE settings.auth_generation=6 AND token_hash IN ('active','another')`).Scan(&count); err != nil || count != 2 {
		t.Fatal("相同密码恢复改变了本机代数或会话代数", err)
	}
	bundle.Auth.AdminPasswordEnvFingerprint = "changed-fingerprint"
	result, err = restoreDB(t, db, &bundle, nil, true)
	if err != nil || result.Summary.Auth.PasswordUpdated {
		t.Fatal("仅改变环境变量指纹导致了多余的登出", err)
	}
	bundle.Auth.Generation, bundle.Auth.AdminPassword = 1, string(hash)
	if _, err := restoreDB(t, db, &bundle, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT auth_generation FROM settings").Scan(&generation); err != nil || generation != 7 {
		t.Fatal("从较早备份换密时未递增本机代数", generation, err)
	}
	bundle.Auth.Generation, bundle.Auth.AdminPassword = math.MaxInt64, string(secondHash)
	_, err = restoreDB(t, db, &bundle, nil, true)
	requireCode(t, err, CodeInvalidRequest)
	bundle.Auth.AdminPassword = "invalid"
	_, err = restoreDB(t, db, &bundle, nil, true)
	requireCode(t, err, CodeCorruptedFile)
}

func TestRestoreGroupNormalizesPreserveInboundPortsWhenPortAllocationDisabled(t *testing.T) {
	db := testDB(t)
	execDB(t, db, `UPDATE node_groups SET allocate_port=TRUE,preserve_inbound_ports=TRUE WHERE id=1`)
	bundle := testBundle(Groups)
	bundle.Groups = []GroupRecord{
		{ID: 1, Name: "默认改无端口", AllocatePort: false, PreserveInboundPorts: true, StartPort: 30001, SubscriptionIntervalMinutes: 60},
		{ID: 2, Name: "无端口组", AllocatePort: false, PreserveInboundPorts: true, StartPort: 32000, SubscriptionIntervalMinutes: 60},
		{ID: 3, Name: "非法端口组", AllocatePort: false, PreserveInboundPorts: true, StartPort: 80, SubscriptionIntervalMinutes: 60},
		{ID: 4, Name: "非法订阅组", AllocatePort: true, StartPort: 32001, SubscriptionIntervalMinutes: 60, SubscriptionURL: "ftp://invalid.example/sub"},
	}

	result, err := restoreDB(t, db, &bundle, []string{Groups}, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Summary.Groups != (Changes{Added: 1, Replaced: 1, Skipped: 2}) {
		t.Fatalf("分组恢复摘要错误：%+v", result.Summary.Groups)
	}
	wantSkipped := []Skipped{
		{Module: Groups, ID: 3, Name: "非法端口组", Reason: "分组名称、端口、订阅间隔或上游类型无效"},
		{Module: Groups, ID: 4, Name: "非法订阅组", Reason: "分组订阅地址无效"},
	}
	if !slices.Equal(result.Skipped, wantSkipped) {
		t.Fatalf("跳过原因未映射为中文：got=%+v want=%+v", result.Skipped, wantSkipped)
	}
	for _, item := range []struct {
		id   int
		name string
	}{{1, "默认改无端口"}, {2, "无端口组"}} {
		stored, err := models.LoadGroup(t.Context(), db, item.id)
		if err != nil {
			t.Fatal(err)
		}
		if stored.AllocatePort || stored.PreserveInboundPorts {
			t.Fatalf("分组 %d 未归一 preserve_inbound_ports=false：%+v", item.id, stored)
		}
		wantWarning := fmt.Sprintf("分组 %s 未开启分配入站端口，已关闭保留入站端口", item.name)
		if !slices.Contains(result.Warnings, wantWarning) {
			t.Fatalf("缺少提示 %q，实际 warnings=%v", wantWarning, result.Warnings)
		}
	}
	if slices.ContainsFunc(result.Warnings, func(w string) bool {
		return strings.Contains(w, "非法端口组") || strings.Contains(w, "非法订阅组")
	}) {
		t.Fatalf("已跳过分组不应产生保留端口警告：%v", result.Warnings)
	}
}

func TestRestoreMultiplePoliciesSameGroupOrderingDeduplicationAndPruning(t *testing.T) {
	db := testDB(t)
	bundle := testBundle(Groups, Nodes)
	bundle.Groups = []GroupRecord{
		{ID: 1, Name: "pool", AllocatePort: false, StartPort: 30001, SubscriptionIntervalMinutes: 60},
		{ID: 2, Name: "extra", AllocatePort: false, StartPort: 31001, SubscriptionIntervalMinutes: 60},
	}
	node := func(id, groupID, sortOrder int, protocol, config string) NodeRecord {
		return NodeRecord{ID: id, GroupID: groupID, Name: fmt.Sprintf("n-%d", id), Type: protocol, Config: config, SortOrder: sortOrder, Enabled: true}
	}
	bundle.Nodes = []NodeRecord{
		node(40, 1, 1, "direct", "{}"),
		node(10, 1, 2, "direct", "{}"),
		node(30, 1, 1, "direct", "{}"),
		node(20, 1, 0, "direct", "{}"),
		node(50, 1, 0, "failover", `{"member_ids":[20]}`),
		node(60, 2, 0, "direct", "{}"),
		node(101, 2, 1, "failover", `{"member_sources":[{"type":"node","id":40},{"type":"group","id":1},{"type":"node","id":60}]}`),
		node(102, 2, 2, "urltest", `{"member_sources":[{"type":"group","id":1},{"type":"group","id":999},{"type":"node","id":60},{"type":"node","id":888}]}`),
		node(103, 2, 3, "loadbalance", `{"member_sources":[{"type":"group","id":999},{"type":"node","id":60}]}`),
		node(104, 2, 4, "failover", `{"member_sources":[{"type":"node","id":50}]}`),
	}

	result, err := restoreDB(t, db, &bundle, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Summary.Nodes != (Changes{Added: 9, Skipped: 1}) {
		t.Fatalf("节点恢复摘要错误：%+v，skipped=%+v", result.Summary.Nodes, result.Skipped)
	}

	readPolicy := func(id int) models.PolicyConfig {
		t.Helper()
		stored, err := models.LoadProxyNode(t.Context(), db, id)
		if err != nil {
			t.Fatal(err)
		}
		var cfg models.PolicyConfig
		if err := json.Unmarshal([]byte(stored.Config), &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	p101 := readPolicy(101)
	if !slices.Equal(p101.MemberIDs, []int{40, 20, 30, 10, 60}) || !slices.Equal(p101.MemberSources, []models.PolicyMemberSource{
		{Type: models.PolicyMemberSourceNode, ID: 40},
		{Type: models.PolicyMemberSourceGroup, ID: 1},
		{Type: models.PolicyMemberSourceNode, ID: 60},
	}) {
		t.Fatalf("策略 101 展开或去重错误：%+v", p101)
	}

	p102 := readPolicy(102)
	if !slices.Equal(p102.MemberIDs, []int{20, 30, 40, 10, 60}) || !slices.Equal(p102.MemberSources, []models.PolicyMemberSource{
		{Type: models.PolicyMemberSourceGroup, ID: 1},
		{Type: models.PolicyMemberSourceNode, ID: 60},
	}) {
		t.Fatalf("策略 102 按 sort_order,id 展开或裁剪错误：%+v", p102)
	}

	p103 := readPolicy(103)
	if !slices.Equal(p103.MemberIDs, []int{60}) || p103.MemberSources != nil {
		t.Fatalf("策略 103 失效分组裁剪后应清空 member_sources：%+v", p103)
	}

	warnings := strings.Join(result.Warnings, "\n")
	if !strings.Contains(warnings, "策略节点 102 已清理失效的成员引用") || !strings.Contains(warnings, "策略节点 103 已清理失效的成员引用") || strings.Contains(warnings, "策略节点 101 ") {
		t.Fatalf("策略清理告警不符合预期：%v", result.Warnings)
	}
}
