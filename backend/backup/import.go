package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	appdb "sb-proxy/backend/database"
	"sb-proxy/backend/models"
)

type RestorePlan struct {
	Result          Result
	groups          []GroupRecord
	nodes           []NodeRecord
	localGroups     map[int]GroupRecord
	localNodes      map[int]NodeRecord
	clearGroupPorts map[int]bool
	disabledLocal   map[int]bool
	settings        *SettingsRecord
	auth            *AuthRecord
}

var bcryptHash = regexp.MustCompile(`^\$2[aby]\$[0-9]{2}\$[./A-Za-z0-9]{53}$`)

func validAdminHash(value string) bool {
	_, err := bcrypt.Cost([]byte(value))
	return err == nil && bcryptHash.MatchString(value)
}

func Plan(ctx context.Context, tx *sql.Tx, bundle *Bundle, modules []string, acknowledged bool) (*RestorePlan, error) {
	selected, err := bundle.Selected(modules, acknowledged)
	if err != nil {
		return nil, err
	}
	plan := &RestorePlan{Result: Result{BackupVersion: bundle.Version, BackupCreated: bundle.Created, BackupApp: bundle.App, BackupKeys: bundle.Keys, ModulesApplied: selected, Skipped: []Skipped{}, MissingCredentials: []MissingCredentials{}, Warnings: []string{}, BackupPaths: []string{}}, localGroups: map[int]GroupRecord{}, localNodes: map[int]NodeRecord{}}
	plan.Result.Summary.Settings.PreservedLocal = []string{}
	groups := map[int]GroupRecord{}
	blockedGroups := map[int]bool{}
	plan.clearGroupPorts = map[int]bool{}
	if slices.Contains(selected, Groups) || slices.Contains(selected, Nodes) || slices.Contains(selected, Settings) {
		local, err := readGroups(ctx, tx)
		if err != nil {
			return nil, err
		}
		for _, group := range local {
			groups[group.ID], plan.localGroups[group.ID] = group, group
		}
	}
	if slices.Contains(selected, Groups) {
		seen := map[int]bool{}
		for _, group := range bundle.Groups {
			if seen[group.ID] {
				return nil, problem(CodeCorruptedFile, "备份中存在重复分组 ID")
			}
			seen[group.ID] = true
			local := plan.localGroups[group.ID]
			missing, disabled, warnings, err := prepareGroup(&group, local, bundle.Keys)
			if err != nil {
				plan.Result.skip(Groups, group.ID, group.Name, err)
				continue
			}
			plan.Result.Warnings = append(plan.Result.Warnings, warnings...)
			if err := checkFiles(group.UpstreamType, group.UpstreamConfig); err != nil {
				disabled = disabled || group.UpstreamEnabled
				group.UpstreamEnabled = false
				plan.Result.Warnings = append(plan.Result.Warnings, fmt.Sprintf("分组 %d 的上游已关闭：%v", group.ID, err))
			}
			if disabled {
				blockedGroups[group.ID] = true
			}
			if !group.AllocatePort {
				plan.clearGroupPorts[group.ID] = true
			}
			plan.Result.missing(Groups, group.ID, group.Name, missing, disabled)
			groups[group.ID] = group
			plan.groups = append(plan.groups, group)
			plan.Result.Summary.Groups.count(local.ID != 0)
		}
	}
	if slices.Contains(selected, Nodes) {
		if err := plan.prepareNodes(ctx, tx, bundle, groups); err != nil {
			return nil, err
		}
	}
	if slices.Contains(selected, Settings) {
		if err := plan.prepareSettings(ctx, tx, bundle); err != nil {
			return nil, err
		}
	}
	blockedGlobal := plan.settings != nil && bundle.Settings.GlobalUpstreamEnabled && !plan.settings.GlobalUpstreamEnabled
	if len(blockedGroups) != 0 || blockedGlobal {
		if err := plan.disableDependents(ctx, tx, groups, blockedGroups, blockedGlobal); err != nil {
			return nil, err
		}
	}
	if slices.Contains(selected, Auth) {
		if bundle.Auth == nil {
			return nil, problem(CodeCorruptedFile, "认证模块缺失")
		}
		if bundle.Auth.AdminPassword == "" && len(bundle.Auth.Sessions) == 0 {
			plan.Result.Warnings = append(plan.Result.Warnings, "备份没有管理员密码或会话，已保留本机认证设置")
		} else if !validAdminHash(bundle.Auth.AdminPassword) {
			return nil, problem(CodeCorruptedFile, "管理员密码哈希无效，已取消恢复")
		} else {
			plan.auth = bundle.Auth
		}
	}
	return plan, nil
}

func (result *Result) skip(module string, id int, name string, err error) {
	result.Skipped = append(result.Skipped, Skipped{module, id, name, err.Error()})
	if module == Groups {
		result.Summary.Groups.Skipped++
	} else {
		result.Summary.Nodes.Skipped++
	}
}

func (result *Result) missing(module string, id int, name string, fields []string, disabled bool) {
	if len(fields) != 0 {
		result.MissingCredentials = append(result.MissingCredentials, MissingCredentials{module, id, name, fields, disabled})
	}
}

func (changes *Changes) count(replaced bool) {
	if replaced {
		changes.Replaced++
	} else {
		changes.Added++
	}
}

func restoreConfig(protocol, config, oldProtocol, oldConfig string, keys bool) (string, error) {
	if !keys {
		if !strings.EqualFold(protocol, oldProtocol) {
			oldConfig = ""
		}
		return MergePreservedSecrets(protocol, config, oldConfig)
	}
	_, err := configObject(config)
	return config, err
}

func restoreUpstream(protocol string, config *string, oldProtocol, oldConfig string, keys bool, prefix string) ([]string, error) {
	merged, err := restoreConfig(protocol, *config, oldProtocol, oldConfig, keys)
	if err != nil {
		return nil, err
	}
	*config = merged
	if protocol == "" && (merged == "" || merged == "{}") {
		return nil, nil
	}
	if _, err := (models.ProxyDefinition{Type: protocol, Config: merged}).ParseConfig(); err != nil || models.IsPolicy(protocol) {
		return nil, errors.New("上游协议配置无效")
	}
	if keys {
		return nil, nil
	}
	missing := MissingRequiredSecretFields(protocol, merged)
	for index := range missing {
		missing[index] = prefix + "." + missing[index]
	}
	return missing, nil
}

func prepareGroup(group *GroupRecord, local GroupRecord, keys bool) ([]string, bool, []string, error) {
	if group.ID < 1 || group.UpstreamEnabled && group.UpstreamType == "" {
		return nil, false, nil, errors.New("分组 ID 或上游类型无效")
	}
	missing, err := restoreUpstream(group.UpstreamType, &group.UpstreamConfig, local.UpstreamType, local.UpstreamConfig, keys, "upstream_config")
	if err != nil {
		return nil, false, nil, err
	}
	disabled := len(missing) > 0 && group.UpstreamEnabled
	if disabled {
		group.UpstreamEnabled = false
	}
	if !keys {
		group.SubscriptionURL = ""
		if group.HadSubscriptionURL {
			group.SubscriptionURL = local.SubscriptionURL
			if group.SubscriptionURL == "" {
				missing = append(missing, "subscription_url")
			}
		}
	}
	if err := models.ValidateGroupFields(group.Name, group.StartPort, group.SubscriptionIntervalMinutes, group.SubscriptionURL); err != nil {
		if errors.Is(err, models.ErrInvalidGroupSubscriptionURL) {
			return nil, false, nil, errors.New("分组订阅地址无效")
		}
		return nil, false, nil, errors.New("分组名称、端口、订阅间隔或上游类型无效")
	}
	if group.SubscriptionURL == "" && group.SubscriptionAutoUpdate {
		group.SubscriptionAutoUpdate = false
	}
	var warnings []string
	if !group.AllocatePort && group.PreserveInboundPorts {
		group.PreserveInboundPorts = false
		warnings = append(warnings, fmt.Sprintf("分组 %s 未开启分配入站端口，已关闭保留入站端口", group.Name))
	}
	return missing, disabled, warnings, nil
}

func (plan *RestorePlan) prepareSettings(ctx context.Context, tx *sql.Tx, bundle *Bundle) error {
	if bundle.Settings == nil {
		return problem(CodeCorruptedFile, "设置模块缺失")
	}
	settings := *bundle.Settings
	var localType, localConfig string
	if err := tx.QueryRowContext(ctx, "SELECT global_upstream_type,global_upstream_config FROM settings WHERE singleton_key=1").Scan(&localType, &localConfig); err != nil {
		return err
	}
	missing, err := restoreUpstream(settings.GlobalUpstreamType, &settings.GlobalUpstreamConfig, localType, localConfig, bundle.Keys, "global_upstream_config")
	if err != nil || settings.GlobalUpstreamEnabled && settings.GlobalUpstreamType == "" {
		return problem(CodeCorruptedFile, "全局上游配置无效")
	}
	if len(missing) > 0 {
		plan.Result.missing(Settings, 1, "全局上游", missing, settings.GlobalUpstreamEnabled)
		settings.GlobalUpstreamEnabled = false
	}
	if err := checkFiles(settings.GlobalUpstreamType, settings.GlobalUpstreamConfig); err != nil {
		settings.GlobalUpstreamEnabled = false
		plan.Result.Warnings = append(plan.Result.Warnings, fmt.Sprintf("全局上游已关闭：%v", err))
	}
	if err := models.ValidateNodeListColumnWidths(settings.NodeListColumnWidths); err != nil {
		settings.NodeListColumnWidths = nil
		plan.Result.Warnings = append(plan.Result.Warnings, "备份列宽无效，已保留本机列宽")
	}
	plan.settings = &settings
	plan.Result.Summary.Settings.Updated = true
	plan.Result.Summary.Settings.PreservedLocal = []string{"inbound_tls_cert_path", "inbound_tls_key_path", "log_settings_json", "start_port"}
	return nil
}

func saveRecord(ctx context.Context, tx *sql.Tx, table, columns, updateExtra string, id int, exists bool, values []any) error {
	values = append(values, id)
	var query string
	if exists {
		assignments := strings.ReplaceAll(columns, ",", "=?,") + "=?"
		query = "UPDATE " + table + " SET " + assignments + "," + updateExtra + ",updated_at=CURRENT_TIMESTAMP WHERE id=?"
	} else {
		query = "INSERT INTO " + table + " (" + columns + ",id) VALUES (" + strings.Repeat("?,", len(values)-1) + "?)"
	}
	_, err := tx.ExecContext(ctx, query, values...)
	return err
}

func (plan *RestorePlan) Apply(ctx context.Context, tx *sql.Tx, dialect appdb.Dialect) error {
	for _, group := range plan.groups {
		if plan.clearGroupPorts[group.ID] {
			if _, err := tx.ExecContext(ctx, "UPDATE proxy_nodes SET inbound_port=NULL,inbound_port_pinned=FALSE WHERE group_id=? AND (inbound_port IS NOT NULL OR inbound_port_pinned)", group.ID); err != nil {
				return err
			}
		}
		if err := saveRecord(ctx, tx, "node_groups", groupColumns, "revision=revision+1,upstream_revision=upstream_revision+1,upstream_ip='',upstream_location='',upstream_country_code='',upstream_latency=0,upstream_error='',subscription_last_error='',subscription_last_updated_at=NULL", group.ID, plan.localGroups[group.ID].ID != 0, group.values()); err != nil {
			return err
		}
	}
	for id := range plan.disabledLocal {
		if _, err := tx.ExecContext(ctx, "UPDATE proxy_nodes SET enabled=FALSE,check_revision=check_revision+1,updated_at=CURRENT_TIMESTAMP WHERE id=?", id); err != nil {
			return err
		}
	}
	for _, node := range plan.nodes {
		if old := plan.localNodes[node.ID]; old.InboundPort != 0 && old.InboundPort != node.InboundPort {
			if _, err := tx.ExecContext(ctx, "UPDATE proxy_nodes SET inbound_port=NULL WHERE id=?", node.ID); err != nil {
				return err
			}
		}
	}
	for _, node := range plan.nodes {
		if err := saveRecord(ctx, tx, "proxy_nodes", nodeColumns, "check_revision=check_revision+1,check_status='untested',check_error='',checked_at=NULL,node_ip='',location='',country_code='',latency=0,upstream_ip='',upstream_location='',upstream_country_code='',upstream_latency=0,upstream_error=''", node.ID, plan.localNodes[node.ID].ID != 0, node.values(models.NullablePort(node.InboundPort))); err != nil {
			return err
		}
	}
	if settings := plan.settings; settings != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE settings SET global_upstream_enabled=?,global_upstream_type=?,global_upstream_config=?,global_upstream_revision=global_upstream_revision+1,global_upstream_ip='',global_upstream_location='',global_upstream_country_code='',global_upstream_latency=0,global_upstream_error='',updated_at=CURRENT_TIMESTAMP WHERE singleton_key=1`, settings.GlobalUpstreamEnabled, settings.GlobalUpstreamType, settings.GlobalUpstreamConfig); err != nil {
			return err
		}
		if settings.NodeListColumnWidths != nil {
			widths, err := json.Marshal(settings.NodeListColumnWidths)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE settings SET node_list_column_widths=? WHERE singleton_key=1", string(widths)); err != nil {
				return err
			}
		}
	}
	if plan.auth != nil {
		if err := plan.applyAuth(ctx, tx, dialect); err != nil {
			return err
		}
	}
	if dialect == appdb.DialectPostgres {
		for _, item := range []struct {
			table string
			added int
		}{{"node_groups", plan.Result.Summary.Groups.Added}, {"proxy_nodes", plan.Result.Summary.Nodes.Added}, {"admin_sessions", plan.Result.Summary.Auth.SessionsAdded}} {
			if item.added == 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, "LOCK TABLE "+item.table+" IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
			query := fmt.Sprintf(`SELECT setval(pg_get_serial_sequence('%[1]s','id'),GREATEST(MAX(id),pg_sequence_last_value(pg_get_serial_sequence('%[1]s','id')::regclass)),true) FROM %[1]s`, item.table)
			if _, err := tx.ExecContext(ctx, query); err != nil {
				return err
			}
		}
	}
	return nil
}

func (plan *RestorePlan) applyAuth(ctx context.Context, tx *sql.Tx, dialect appdb.Dialect) error {
	auth := plan.auth
	query := `SELECT admin_password,admin_password_env_fingerprint,auth_generation FROM settings WHERE singleton_key=1`
	if dialect == appdb.DialectMySQL || dialect == appdb.DialectPostgres {
		query += " FOR UPDATE"
	}
	var localHash, fingerprint string
	var generation int64
	if err := tx.QueryRowContext(ctx, query).Scan(&localHash, &fingerprint, &generation); err != nil {
		return err
	}
	now := time.Now()
	changed := localHash != auth.AdminPassword
	if changed {
		generation = max(generation, auth.Generation)
		if generation == math.MaxInt64 {
			return problem(CodeInvalidRequest, "认证代数已达上限，无法恢复管理员密码")
		}
		generation++
		if _, err := tx.ExecContext(ctx, "DELETE FROM admin_sessions"); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, "DELETE FROM admin_sessions WHERE expires_at<=? OR auth_generation<>?", now.Unix(), generation); err != nil {
		return err
	}
	if changed || fingerprint != auth.AdminPasswordEnvFingerprint {
		if _, err := tx.ExecContext(ctx, `UPDATE settings SET admin_password=?,admin_password_env_fingerprint=?,auth_generation=?,updated_at=CURRENT_TIMESTAMP WHERE singleton_key=1`, auth.AdminPassword, auth.AdminPasswordEnvFingerprint, generation); err != nil {
			return err
		}
	}
	plan.Result.Summary.Auth.PasswordUpdated = changed
	if changed {
		plan.Result.Warnings = append(plan.Result.Warnings, "若部署环境配置了不同的 ADMIN_PASSWORD，重启时可能会覆盖恢复后的密码")
	}
	for _, session := range auth.Sessions {
		if session.ExpiresAt <= now.Unix() || session.Generation != auth.Generation {
			continue
		}
		var exists int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM admin_sessions WHERE token_hash=?", session.TokenHash).Scan(&exists)
		if err == nil {
			plan.Result.Summary.Auth.SessionsDeduped++
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if session.CreatedAt.IsZero() {
			session.CreatedAt = now.UTC()
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO admin_sessions (token_hash,auth_generation,expires_at,user_agent,ip,created_at) VALUES (?,?,?,?,?,?)`, session.TokenHash, generation, session.ExpiresAt, limitCharacters(session.UserAgent, 512), limitCharacters(session.IP, 128), session.CreatedAt); err != nil {
			return err
		}
		plan.Result.Summary.Auth.SessionsAdded++
	}
	return nil
}

func limitCharacters(value string, maximum int) string {
	if utf8.RuneCountInString(value) <= maximum {
		return value
	}
	return string([]rune(value)[:maximum])
}
