package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

type object = map[string]any

func configObject(config string) (object, error) {
	if config == "" {
		return object{}, nil
	}
	if !json.Valid([]byte(config)) {
		return nil, errors.New("配置不是有效 JSON")
	}
	decoder := json.NewDecoder(strings.NewReader(config))
	decoder.UseNumber()
	var fields object
	if err := decoder.Decode(&fields); err != nil || fields == nil {
		return nil, errors.New("配置必须是 JSON 对象")
	}
	return fields, nil
}

func field(fields object, name string) any {
	for key, value := range fields {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return nil
}

func sensitiveHeader(name string) bool {
	name = strings.ToLower(name)
	for _, part := range []string{"auth", "token", "secret", "key", "cookie", "pass", "cred", "session", "sig", "cf-access-", "jwt", "assertion"} {
		if strings.Contains(name, part) {
			return true
		}
	}
	return false
}

func transferFields(incoming, existing object, sensitive func(string) bool) {
	for name := range incoming {
		if sensitive(strings.ToLower(name)) {
			delete(incoming, name)
		}
	}
	for name, value := range existing {
		if sensitive(strings.ToLower(name)) {
			incoming[name] = value
		}
	}
}

func named(fields ...string) func(string) bool {
	return func(name string) bool { return slices.Contains(fields, name) }
}

func transferNested(incoming, existing object, path []string, sensitive func(string) bool) error {
	if len(path) == 0 {
		transferFields(incoming, existing, sensitive)
		return nil
	}
	local, _ := field(existing, path[0]).(object)
	found := false
	for key, value := range incoming {
		if !strings.EqualFold(key, path[0]) || value == nil {
			continue
		}
		found = true
		child, ok := value.(object)
		if !ok {
			if path[0] == "obfs" {
				continue
			}
			return fmt.Errorf("配置字段 %s 必须是对象", path[0])
		}
		if err := transferNested(child, local, path[1:], sensitive); err != nil {
			return err
		}
	}
	if !found && len(local) > 0 {
		child := object{}
		if err := transferNested(child, local, path[1:], sensitive); err != nil {
			return err
		}
		if len(child) > 0 {
			incoming[path[0]] = child
		}
	}
	return nil
}

func transferPeerSecrets(incoming, existing object) error {
	peersByKey := map[string]object{}
	localPeers, _ := field(existing, "peers").([]any)
	for _, value := range localPeers {
		peer, _ := value.(object)
		if key, _ := field(peer, "public_key").(string); key != "" {
			peersByKey[key] = peer
		}
	}
	for name, value := range incoming {
		if !strings.EqualFold(name, "peers") || value == nil {
			continue
		}
		peers, ok := value.([]any)
		if !ok {
			return errors.New("WireGuard peers 必须为数组")
		}
		for _, value := range peers {
			peer, ok := value.(object)
			if !ok {
				return errors.New("WireGuard peer 必须为对象")
			}
			key, _ := field(peer, "public_key").(string)
			transferFields(peer, peersByKey[key], named("pre_shared_key"))
		}
	}
	return nil
}

func MergePreservedSecrets(protocol, incomingConfig, existingConfig string) (string, error) {
	incoming, err := configObject(incomingConfig)
	if err != nil || incomingConfig == "" {
		return incomingConfig, err
	}
	existing, err := configObject(existingConfig)
	if err != nil {
		return "", err
	}
	var sensitive []string
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "vless", "vmess":
		sensitive = []string{"uuid"}
	case "ss", "trojan", "anytls", "socks5", "socks5h", "http":
		sensitive = []string{"password"}
	case "hy2":
		sensitive = []string{"password", "obfs_password", "salamander_password"}
		if err := transferNested(incoming, existing, []string{"obfs"}, named("password")); err != nil {
			return "", err
		}
	case "tuic":
		sensitive = []string{"uuid", "password"}
	case "wireguard":
		sensitive = []string{"private_key", "pre_shared_key"}
		if err := transferPeerSecrets(incoming, existing); err != nil {
			return "", err
		}
	case "ssh":
		sensitive = []string{"password", "private_key", "private_key_passphrase"}
	case "direct", "loadbalance", "urltest", "failover":
	case "":
		if len(incoming) != 0 {
			return "", errors.New("配置缺少协议类型，无法脱敏")
		}
	default:
		return "", errors.New("未知协议，无法脱敏")
	}
	transferFields(incoming, existing, named(sensitive...))
	for _, path := range [][]string{{"headers"}, {"transport_options", "headers"}} {
		if err := transferNested(incoming, existing, path, sensitiveHeader); err != nil {
			return "", err
		}
	}
	if err := transferNested(incoming, existing, []string{"tls_options"}, named("key")); err != nil {
		return "", err
	}
	data, err := json.Marshal(incoming)
	return string(data), err
}

func hasSecret(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed) != ""
	case []any:
		return slices.ContainsFunc(typed, hasSecret)
	}
	return false
}

func MissingRequiredSecretFields(protocol, config string) []string {
	fields, _ := configObject(config)
	var required []string
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "ss", "trojan", "anytls", "hy2":
		required = []string{"password"}
	case "vless", "vmess":
		required = []string{"uuid"}
	case "tuic":
		required = []string{"uuid", "password"}
	case "wireguard":
		required = []string{"private_key"}
	case "socks5", "socks5h", "http":
		if hasSecret(field(fields, "username")) {
			required = []string{"password"}
		}
	case "ssh":
		if !hasSecret(field(fields, "password")) && !hasSecret(field(fields, "private_key")) && !hasSecret(field(fields, "private_key_path")) {
			return []string{"password/private_key/private_key_path"}
		}
	}
	missing := slices.DeleteFunc(required, func(key string) bool { return hasSecret(field(fields, key)) })
	if strings.EqualFold(protocol, "hy2") {
		obfs := field(fields, "obfs")
		kind, _ := obfs.(string)
		options, _ := obfs.(object)
		if options != nil {
			kind, _ = field(options, "type").(string)
		}
		if strings.EqualFold(kind, "salamander") && !hasSecret(field(options, "password")) && !hasSecret(field(fields, "obfs_password")) && !hasSecret(field(fields, "salamander_password")) {
			missing = append(missing, "obfs_password")
		}
	}
	return missing
}
