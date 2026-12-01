package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	appdb "sb-proxy/backend/database"
	"sb-proxy/backend/models"
	"sb-proxy/internal/version"
)

type ExportOptions struct {
	Modules         []string
	IncludeKeys     bool
	AcknowledgeRisk bool
}

type Exported struct {
	Filename  string   `json:"filename"`
	Created   string   `json:"created"`
	App       string   `json:"app"`
	Keys      bool     `json:"keys"`
	Modules   []string `json:"modules"`
	SizeBytes int      `json:"size_bytes"`
	Counts    Counts   `json:"counts"`
	Content   string   `json:"content,omitempty"`
}

func Export(ctx context.Context, db *sql.DB, passphrase string, opts ExportOptions) (*Exported, error) {
	if err := validatePassphrase(passphrase); err != nil {
		return nil, err
	}
	if err := validateModules(opts.Modules); err != nil {
		return nil, err
	}
	if err := validateRisk(opts.Modules, opts.IncludeKeys, opts.AcknowledgeRisk); err != nil {
		return nil, err
	}
	var txOptions *sql.TxOptions
	if appdb.DialectFor(db) == appdb.DialectPostgres {
		txOptions = &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	}
	tx, err := db.BeginTx(ctx, txOptions)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	bundle := Bundle{Version: formatVersion, Created: now.Format(time.RFC3339), App: version.Version(), Keys: opts.IncludeKeys, Modules: opts.Modules}
	if slices.Contains(opts.Modules, Groups) {
		if bundle.Groups, err = readGroups(ctx, tx); err != nil {
			return nil, err
		}
		for index := range bundle.Groups {
			group := &bundle.Groups[index]
			if err := exportConfig(group.UpstreamType, &group.UpstreamConfig, bundle.Keys, "node_groups.upstream_config", group.ID); err != nil {
				return nil, err
			}
			if !bundle.Keys && group.SubscriptionURL != "" {
				group.HadSubscriptionURL, group.SubscriptionURL = true, ""
			}
		}
	}
	if slices.Contains(opts.Modules, Nodes) {
		if bundle.Nodes, err = readNodes(ctx, tx); err != nil {
			return nil, err
		}
		for index := range bundle.Nodes {
			node := &bundle.Nodes[index]
			if err := exportConfig(node.Type, &node.Config, bundle.Keys, "proxy_nodes.config", node.ID); err != nil {
				return nil, err
			}
			if err := exportConfig(node.UpstreamType, &node.UpstreamConfig, bundle.Keys, "proxy_nodes.upstream_config", node.ID); err != nil {
				return nil, err
			}
			if !bundle.Keys {
				node.Password = ""
				node.SubscriptionKey = ""
			}
		}
	}
	if slices.Contains(opts.Modules, Settings) {
		if bundle.Settings, err = readSettings(ctx, tx, bundle.Keys); err != nil {
			return nil, err
		}
	}
	if slices.Contains(opts.Modules, Auth) {
		if bundle.Auth, err = readAuth(ctx, tx, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	content, err := encrypt(bundle, passphrase)
	if err != nil {
		return nil, err
	}
	return &Exported{DefaultFilename(now), bundle.Created, bundle.App, bundle.Keys, bundle.Modules, len(content), bundle.Inspect().Counts, string(content)}, nil
}

func exportConfig(protocol string, config *string, keys bool, column string, id int) error {
	if *config == "" && protocol == "" && column != "proxy_nodes.config" {
		return nil
	}
	corrupt := func() error {
		return problem(CodeCorruptedSourceData, fmt.Sprintf("%s（ID %d）配置损坏，已中止导出", column, id))
	}
	if _, err := (models.ProxyDefinition{Type: protocol, Config: *config}).ParseConfig(); err != nil || column != "proxy_nodes.config" && models.IsPolicy(protocol) {
		return corrupt()
	}
	var err error
	if keys {
		_, err = configObject(*config)
	} else {
		*config, err = MergePreservedSecrets(protocol, *config, "")
	}
	if err != nil {
		return corrupt()
	}
	return nil
}

const groupColumns = "name,sort_order,allocate_port,preserve_inbound_ports,start_port,upstream_enabled,upstream_type,upstream_config,subscription_url,subscription_auto_update,subscription_interval_minutes"
const nodeColumns = "group_id,name,remark,type,config,sort_order,enabled,inbound_port,inbound_mode,inbound_port_pinned,username,password,tcp_reuse_enabled,upstream_mode,upstream_type,upstream_config,subscription_key,subscription_name"

func (group *GroupRecord) values() []any {
	return []any{&group.Name, &group.SortOrder, &group.AllocatePort, &group.PreserveInboundPorts, &group.StartPort, &group.UpstreamEnabled, &group.UpstreamType, &group.UpstreamConfig, &group.SubscriptionURL, &group.SubscriptionAutoUpdate, &group.SubscriptionIntervalMinutes}
}

func (node *NodeRecord) values(port any) []any {
	return []any{&node.GroupID, &node.Name, &node.Remark, &node.Type, &node.Config, &node.SortOrder, &node.Enabled, port, &node.InboundMode, &node.InboundPortPinned, &node.Username, &node.Password, &node.TCPReuseEnabled, &node.UpstreamMode, &node.UpstreamType, &node.UpstreamConfig, &node.SubscriptionKey, &node.SubscriptionName}
}

func readGroups(ctx context.Context, tx *sql.Tx) ([]GroupRecord, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+groupColumns+",id FROM node_groups ORDER BY sort_order,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var groups []GroupRecord
	for rows.Next() {
		var group GroupRecord
		if err := rows.Scan(append(group.values(), &group.ID)...); err != nil {
			return nil, err
		}
		groups = append(groups, group)
	}
	return groups, rows.Err()
}

func readNodes(ctx context.Context, tx *sql.Tx) ([]NodeRecord, error) {
	columns := strings.Replace(nodeColumns, ",inbound_port,", ",COALESCE(inbound_port,0),", 1)
	rows, err := tx.QueryContext(ctx, "SELECT "+columns+",id FROM proxy_nodes ORDER BY group_id,sort_order,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nodes []NodeRecord
	for rows.Next() {
		var node NodeRecord
		if err := rows.Scan(append(node.values(&node.InboundPort), &node.ID)...); err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	return nodes, rows.Err()
}

func readSettings(ctx context.Context, tx *sql.Tx, keys bool) (*SettingsRecord, error) {
	var settings SettingsRecord
	var widths sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT global_upstream_enabled,global_upstream_type,global_upstream_config,node_list_column_widths FROM settings WHERE singleton_key=1`).Scan(&settings.GlobalUpstreamEnabled, &settings.GlobalUpstreamType, &settings.GlobalUpstreamConfig, &widths)
	if err != nil {
		return nil, err
	}
	if err := exportConfig(settings.GlobalUpstreamType, &settings.GlobalUpstreamConfig, keys, "settings.global_upstream_config", 1); err != nil {
		return nil, err
	}
	settings.NodeListColumnWidths = map[string]int{}
	if widths.Valid && widths.String != "" {
		if err := json.Unmarshal([]byte(widths.String), &settings.NodeListColumnWidths); err != nil || settings.NodeListColumnWidths == nil {
			return nil, problem(CodeCorruptedSourceData, "settings.node_list_column_widths 配置损坏，已中止导出")
		}
	}
	return &settings, nil
}

func readAuth(ctx context.Context, tx *sql.Tx, now time.Time) (*AuthRecord, error) {
	var auth AuthRecord
	err := tx.QueryRowContext(ctx, `SELECT admin_password,admin_password_env_fingerprint,auth_generation FROM settings WHERE singleton_key=1`).Scan(&auth.AdminPassword, &auth.AdminPasswordEnvFingerprint, &auth.Generation)
	if err != nil {
		return nil, err
	}
	if auth.AdminPassword != "" && !validAdminHash(auth.AdminPassword) {
		return nil, problem(CodeCorruptedSourceData, "管理员密码哈希损坏，已中止导出")
	}
	rows, err := tx.QueryContext(ctx, `SELECT token_hash,auth_generation,expires_at,user_agent,ip,created_at FROM admin_sessions WHERE expires_at>? AND auth_generation=? ORDER BY id`, now.Unix(), auth.Generation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var session SessionRecord
		if err := rows.Scan(&session.TokenHash, &session.Generation, &session.ExpiresAt, &session.UserAgent, &session.IP, &session.CreatedAt); err != nil {
			return nil, err
		}
		auth.Sessions = append(auth.Sessions, session)
	}
	return &auth, rows.Err()
}
