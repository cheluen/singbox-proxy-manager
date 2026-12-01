package backup

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestProtocolSecretsAndRequiredFields(t *testing.T) {
	for _, test := range []struct {
		protocol string
		secrets  []string
		required []string
	}{
		{"ss", []string{"password"}, []string{"password"}}, {"trojan", []string{"password"}, []string{"password"}}, {"anytls", []string{"password"}, []string{"password"}},
		{"vless", []string{"uuid"}, []string{"uuid"}}, {"vmess", []string{"uuid"}, []string{"uuid"}}, {"tuic", []string{"uuid", "password"}, []string{"uuid", "password"}},
		{"hy2", []string{"password", "obfs_password", "salamander_password"}, []string{"password", "obfs_password"}}, {"socks5", []string{"password"}, []string{"password"}}, {"socks5h", []string{"password"}, []string{"password"}}, {"http", []string{"password"}, []string{"password"}},
		{"wireguard", []string{"private_key", "pre_shared_key"}, []string{"private_key"}}, {"ssh", []string{"password", "private_key", "private_key_passphrase"}, []string{"password/private_key/private_key_path"}},
	} {
		t.Run(test.protocol, func(t *testing.T) {
			const secret = "凭据片段"
			headers := object{"Host": "example.test", "User-Agent": "代理管理", "Accept": "*/*", "Content-Type": "application/json"}
			for _, name := range strings.Fields("Authorization Proxy-Authorization Cookie Set-Cookie X-API-Key Api-Key ApiKey X-Auth-Token Auth-Token Access-Token Token X-Token Secret X-Secret X-Custom-AuTh-Id ClientTOKEN X-SharedSecret ClientKey TestCookie X-Passphrase X-CredentialId MySessionId X-Signature CF-Access-Client-Id X-JWT X-Assertion X-Goog-IAP-JWT-Assertion") {
				headers[name] = []string{secret}
			}
			fields := object{"server": "example.test", "username": "name", "headers": headers, "transport_options": object{"headers": headers}, "tls_options": object{"key": []string{secret}, "server_name": "example.test"}}
			for _, key := range test.secrets {
				fields[key] = secret
			}
			switch test.protocol {
			case "hy2":
				fields["obfs"] = object{"type": "salamander", "password": secret}
			case "wireguard":
				fields["peer_public_key"] = "public"
				fields["peers"] = []object{{"public_key": "first", "pre_shared_key": secret}, {"public_key": "second"}}
			case "ssh":
				fields["user"] = "administrator"
				fields["host_key"] = []string{"public"}
			}
			original, _ := json.Marshal(fields)
			stripped, err := MergePreservedSecrets(test.protocol, string(original), "")
			if err != nil || strings.Contains(stripped, secret) || !strings.Contains(stripped, "User-Agent") || !strings.Contains(stripped, "server_name") {
				t.Fatalf("脱敏失败 %v", err)
			}
			if missing := MissingRequiredSecretFields(test.protocol, stripped); !reflect.DeepEqual(missing, test.required) {
				t.Fatalf("缺失字段 %v", missing)
			}
			restored, err := MergePreservedSecrets(test.protocol, stripped, string(original))
			if err != nil {
				t.Fatal(err)
			}
			var before, after object
			json.Unmarshal(original, &before)
			json.Unmarshal([]byte(restored), &after)
			if !reflect.DeepEqual(before, after) {
				t.Fatal("凭据合并改变了普通字段或遗漏凭据")
			}
		})
	}
	local := `{"peers":[{"public_key":"a","pre_shared_key":"first"},{"public_key":"b","pre_shared_key":"second"}]}`
	merged, err := MergePreservedSecrets("wireguard", `{"peers":[{"public_key":"b"},{"public_key":"c"}]}`, local)
	if err != nil || !strings.Contains(merged, "second") || strings.Contains(merged, "first") {
		t.Fatal("WireGuard peer 未按公钥匹配")
	}
	keyPath := `{"private_key_path":"/path/key"}`
	if stripped, err := MergePreservedSecrets("ssh", keyPath, ""); err != nil || stripped != keyPath || len(MissingRequiredSecretFields("ssh", stripped)) != 0 {
		t.Fatal("SSH 私钥路径应保留")
	}
}
