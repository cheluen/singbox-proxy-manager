package backup

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	Groups   = "groups"
	Nodes    = "nodes"
	Settings = "settings"
	Auth     = "auth"

	CodeNotBackupFile               = "not_backup_file"
	CodeCorruptedFile               = "corrupted_file"
	CodeUnsupportedVersion          = "unsupported_version"
	CodeInvalidPassphraseOrTampered = "invalid_passphrase_or_tampered"
	CodeCorruptedSourceData         = "corrupted_source_data"
	CodeInvalidRequest              = "invalid_request"
)

type BackupError struct {
	Code    string `json:"code"`
	Message string `json:"error"`
}

func (err *BackupError) Error() string { return err.Message }

func problem(code, message string) *BackupError { return &BackupError{Code: code, Message: message} }

func validatePassphrase(passphrase string) error {
	if strings.TrimSpace(passphrase) == "" {
		return problem(CodeInvalidRequest, "备份口令不能为空")
	}
	return nil
}

func validateModules(modules []string) error {
	if len(modules) == 0 {
		return problem(CodeInvalidRequest, "请至少选择一个备份模块")
	}
	for index, module := range modules {
		if !slices.Contains([]string{Groups, Nodes, Settings, Auth}, module) || slices.Contains(modules[:index], module) {
			return problem(CodeInvalidRequest, "备份模块未知或重复")
		}
	}
	return nil
}

func validateRisk(modules []string, keys, acknowledged bool) error {
	if slices.Contains(modules, Auth) {
		if !keys {
			return problem(CodeInvalidRequest, "认证模块需要包含敏感凭据")
		}
		if !acknowledged {
			return problem(CodeInvalidRequest, "请先确认备份管理员凭据与会话的风险")
		}
	}
	return nil
}

type Bundle struct {
	Version  int             `json:"version"`
	Created  string          `json:"created"`
	App      string          `json:"app"`
	Keys     bool            `json:"keys"`
	Modules  []string        `json:"modules"`
	Groups   []GroupRecord   `json:"groups,omitempty"`
	Nodes    []NodeRecord    `json:"nodes,omitempty"`
	Settings *SettingsRecord `json:"settings,omitempty"`
	Auth     *AuthRecord     `json:"auth,omitempty"`
}

type GroupRecord struct {
	ID                          int    `json:"id"`
	Name                        string `json:"name"`
	SortOrder                   int    `json:"sort_order"`
	AllocatePort                bool   `json:"allocate_port"`
	PreserveInboundPorts        bool   `json:"preserve_inbound_ports"`
	StartPort                   int    `json:"start_port"`
	UpstreamEnabled             bool   `json:"upstream_enabled"`
	UpstreamType                string `json:"upstream_type"`
	UpstreamConfig              string `json:"upstream_config"`
	SubscriptionURL             string `json:"subscription_url"`
	HadSubscriptionURL          bool   `json:"had_subscription_url,omitempty"`
	SubscriptionAutoUpdate      bool   `json:"subscription_auto_update"`
	SubscriptionIntervalMinutes int    `json:"subscription_interval_minutes"`
}

type NodeRecord struct {
	ID                int    `json:"id"`
	GroupID           int    `json:"group_id"`
	Name              string `json:"name"`
	Remark            string `json:"remark"`
	Type              string `json:"type"`
	Config            string `json:"config"`
	SortOrder         int    `json:"sort_order"`
	Enabled           bool   `json:"enabled"`
	InboundPort       int    `json:"inbound_port"`
	InboundMode       string `json:"inbound_mode"`
	InboundPortPinned bool   `json:"inbound_port_pinned"`
	Username          string `json:"username"`
	Password          string `json:"password"`
	TCPReuseEnabled   bool   `json:"tcp_reuse_enabled"`
	UpstreamMode      string `json:"upstream_mode"`
	UpstreamType      string `json:"upstream_type"`
	UpstreamConfig    string `json:"upstream_config"`
	SubscriptionKey   string `json:"subscription_key,omitempty"`
	SubscriptionName  string `json:"subscription_name,omitempty"`
}

type SettingsRecord struct {
	GlobalUpstreamEnabled bool           `json:"global_upstream_enabled"`
	GlobalUpstreamType    string         `json:"global_upstream_type"`
	GlobalUpstreamConfig  string         `json:"global_upstream_config"`
	NodeListColumnWidths  map[string]int `json:"node_list_column_widths"`
}

type AuthRecord struct {
	AdminPassword               string          `json:"admin_password"`
	AdminPasswordEnvFingerprint string          `json:"admin_password_env_fingerprint"`
	Generation                  int64           `json:"auth_generation"`
	Sessions                    []SessionRecord `json:"sessions,omitempty"`
	SessionsGzip                []byte          `json:"sessions_gzip,omitempty"`
}

type SessionRecord struct {
	TokenHash  string    `json:"token_hash"`
	Generation int64     `json:"auth_generation"`
	ExpiresAt  int64     `json:"expires_at"`
	UserAgent  string    `json:"user_agent"`
	IP         string    `json:"ip"`
	CreatedAt  time.Time `json:"created_at"`
}

type Counts struct {
	Groups       int `json:"groups"`
	Nodes        int `json:"nodes"`
	Settings     int `json:"settings"`
	AuthPassword int `json:"auth_password"`
	AuthSessions int `json:"auth_sessions"`
}

type Inspection struct {
	Version         int      `json:"version"`
	EnvelopeVersion int      `json:"envelope_version"`
	Created         string   `json:"created"`
	App             string   `json:"app"`
	Keys            bool     `json:"keys"`
	Modules         []string `json:"modules"`
	Counts          Counts   `json:"counts"`
}

func (bundle Bundle) Inspect() Inspection {
	counts := Counts{Groups: len(bundle.Groups), Nodes: len(bundle.Nodes)}
	if bundle.Settings != nil {
		counts.Settings = 1
	}
	if bundle.Auth != nil {
		if bundle.Auth.AdminPassword != "" {
			counts.AuthPassword = 1
		}
		counts.AuthSessions = len(bundle.Auth.Sessions)
	}
	return Inspection{bundle.Version, formatVersion, bundle.Created, bundle.App, bundle.Keys, bundle.Modules, counts}
}

func (bundle Bundle) Selected(modules []string, acknowledged bool) ([]string, error) {
	if modules == nil {
		modules = bundle.Modules
	}
	if err := validateModules(modules); err != nil {
		return nil, err
	}
	var ordered []string
	for _, module := range []string{Groups, Nodes, Settings, Auth} {
		if slices.Contains(modules, module) {
			if !slices.Contains(bundle.Modules, module) {
				return nil, problem(CodeInvalidRequest, fmt.Sprintf("备份中没有 %s 模块", module))
			}
			ordered = append(ordered, module)
		}
	}
	return ordered, validateRisk(ordered, bundle.Keys, acknowledged)
}

type Changes struct {
	Added    int `json:"added"`
	Replaced int `json:"replaced"`
	Skipped  int `json:"skipped"`
}

type Summary struct {
	Groups   Changes `json:"groups"`
	Nodes    Changes `json:"nodes"`
	Settings struct {
		Updated        bool     `json:"updated"`
		PreservedLocal []string `json:"preserved_local"`
	} `json:"settings"`
	Auth struct {
		PasswordUpdated bool `json:"password_updated"`
		SessionsAdded   int  `json:"sessions_added"`
		SessionsDeduped int  `json:"sessions_deduped"`
	} `json:"auth"`
}

type Skipped struct {
	Module string `json:"module"`
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type MissingCredentials struct {
	Module       string   `json:"module"`
	ID           int      `json:"id"`
	Name         string   `json:"name"`
	Fields       []string `json:"fields"`
	AutoDisabled bool     `json:"auto_disabled"`
}

type Result struct {
	BackupVersion      int                  `json:"backup_version"`
	BackupCreated      string               `json:"backup_created"`
	BackupApp          string               `json:"backup_app"`
	BackupKeys         bool                 `json:"backup_keys"`
	ModulesApplied     []string             `json:"modules_applied"`
	Summary            Summary              `json:"summary"`
	Skipped            []Skipped            `json:"skipped"`
	MissingCredentials []MissingCredentials `json:"missing_credentials"`
	Warnings           []string             `json:"warnings"`
	BackupPaths        []string             `json:"backup_paths"`
}
