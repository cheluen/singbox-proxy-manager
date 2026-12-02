package services

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"sb-proxy/backend/models"
)

func TestParseTrojanLink(t *testing.T) {
	link := "trojan://pass123@example.com:443?type=ws&host=example.com&path=%2Fws&sni=sni.example.com&alpn=h2,http/1.1&insecure=1&fp=firefox#TestName"

	cfg, typ, name, err := ParseShareLink(link)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if typ != "trojan" {
		t.Fatalf("expected trojan type, got %s", typ)
	}
	if name != "TestName" {
		t.Fatalf("unexpected name: %s", name)
	}

	trojanCfg, ok := cfg.(models.TrojanConfig)
	if !ok {
		t.Fatalf("unexpected config type %T", cfg)
	}
	if trojanCfg.Server != "example.com" || trojanCfg.ServerPort != 443 || trojanCfg.Password != "pass123" {
		t.Fatalf("server/port/password mismatch: %+v", trojanCfg)
	}
	if trojanCfg.Network != "ws" || trojanCfg.Path != "/ws" || trojanCfg.Host != "example.com" {
		t.Fatalf("transport fields mismatch: %+v", trojanCfg)
	}
	if trojanCfg.SNI != "sni.example.com" || !trojanCfg.Insecure {
		t.Fatalf("tls fields mismatch: %+v", trojanCfg)
	}
	if len(trojanCfg.ALPN) != 2 || trojanCfg.ALPN[0] != "h2" {
		t.Fatalf("alpn parse mismatch: %+v", trojanCfg.ALPN)
	}
	if trojanCfg.Fingerprint != "firefox" {
		t.Fatalf("fingerprint parse mismatch: %+v", trojanCfg)
	}
}

func TestGenerateTrojanOutbound(t *testing.T) {
	rawCfg := models.TrojanConfig{
		Server:      "node.example.com",
		ServerPort:  443,
		Password:    "pwd",
		Network:     "ws",
		Path:        "/ws",
		Host:        "h.example.com",
		SNI:         "sni.example.com",
		ALPN:        []string{"h2"},
		Fingerprint: "firefox",
		Insecure:    true,
		Headers: map[string]string{
			"X-Test": "1",
		},
	}
	svc := &SingBoxService{}
	out, err := svc.generateTrojanOutbound(&rawCfg, "trojan-out")
	if err != nil {
		t.Fatalf("generate Trojan outbound: %v", err)
	}
	if out.Type != "trojan" || out.Tag != "trojan-out" {
		t.Fatalf("unexpected outbound meta: %+v", out)
	}
	tls, ok := out.Extra["tls"].(map[string]interface{})
	if !ok || tls["server_name"] != "sni.example.com" || tls["insecure"] != true {
		t.Fatalf("tls not set correctly: %+v", tls)
	}
	if utls, ok := tls["utls"].(map[string]interface{}); !ok || utls["fingerprint"] != "firefox" {
		t.Fatalf("utls not set correctly: %+v", utls)
	}
	transport, ok := out.Extra["transport"].(map[string]interface{})
	if !ok || transport["type"] != "ws" || transport["path"] != "/ws" {
		t.Fatalf("transport missing: %+v", transport)
	}
	headers, ok := transport["headers"].(map[string]string)
	if !ok {
		if h2, ok2 := transport["headers"].(map[string]interface{}); ok2 {
			if h2["Host"] != "h.example.com" {
				t.Fatalf("headers missing host: %+v", h2)
			}
		} else {
			t.Fatalf("headers missing: %+v", transport["headers"])
		}
	} else if headers["Host"] != "h.example.com" {
		t.Fatalf("headers host mismatch: %+v", headers)
	}
}

func TestParseSSLink_Base64FullForm(t *testing.T) {
	decoded := "aes-128-gcm:pwd@example.com:443"
	encoded := base64.RawURLEncoding.EncodeToString([]byte(decoded))
	link := "ss://" + encoded + "#SS-Full"

	cfg, typ, name, err := ParseShareLink(link)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if typ != "ss" {
		t.Fatalf("expected ss type, got %s", typ)
	}
	if name != "SS-Full" {
		t.Fatalf("unexpected name: %s", name)
	}

	ssCfg, ok := cfg.(models.SSConfig)
	if !ok {
		t.Fatalf("unexpected config type %T", cfg)
	}
	if ssCfg.Server != "example.com" || ssCfg.ServerPort != 443 {
		t.Fatalf("server/port mismatch: %+v", ssCfg)
	}
	if ssCfg.Method != "aes-128-gcm" || ssCfg.Password != "pwd" {
		t.Fatalf("method/password mismatch: %+v", ssCfg)
	}
}

func TestGenerateVLESSOutboundSplitsALPN(t *testing.T) {
	rawCfg := models.VLESSConfig{
		Server:     "node.example.com",
		ServerPort: 443,
		UUID:       "00000000-0000-0000-0000-000000000000",
		Security:   "tls",
		SNI:        "sni.example.com",
		ALPN:       "h2,http/1.1",
	}
	svc := &SingBoxService{}
	out, err := svc.generateVLESSOutbound(&rawCfg, "vless-out")
	if err != nil {
		t.Fatalf("generate VLESS outbound: %v", err)
	}
	tls, ok := out.Extra["tls"].(map[string]interface{})
	if !ok {
		t.Fatalf("tls missing: %+v", out.Extra["tls"])
	}
	alpn, ok := tls["alpn"].([]string)
	if !ok {
		t.Fatalf("unexpected alpn type: %T", tls["alpn"])
	}
	if len(alpn) != 2 || alpn[0] != "h2" || alpn[1] != "http/1.1" {
		t.Fatalf("unexpected alpn value: %+v", alpn)
	}
}

func TestGenerateVMessOutboundSplitsALPN(t *testing.T) {
	rawCfg := models.VMESSConfig{
		Server:     "node.example.com",
		ServerPort: 443,
		UUID:       "00000000-0000-0000-0000-000000000000",
		TLS:        "tls",
		SNI:        "sni.example.com",
		ALPN:       "h2,http/1.1",
	}
	svc := &SingBoxService{}
	out, err := svc.generateVMESSOutbound(&rawCfg, "vmess-out")
	if err != nil {
		t.Fatalf("generate VMess outbound: %v", err)
	}
	tls, ok := out.Extra["tls"].(map[string]interface{})
	if !ok {
		t.Fatalf("tls missing: %+v", out.Extra["tls"])
	}
	alpn, ok := tls["alpn"].([]string)
	if !ok {
		t.Fatalf("unexpected alpn type: %T", tls["alpn"])
	}
	if len(alpn) != 2 || alpn[0] != "h2" || alpn[1] != "http/1.1" {
		t.Fatalf("unexpected alpn value: %+v", alpn)
	}
}

func TestParseWireGuardLink(t *testing.T) {
	link := "wireguard://private-key@engage.cloudflareclient.com:2408?publickey=peer-public-key&ip=172.16.0.2/32&ipv6=2606:4700:110:8765::2/128&allowedips=0.0.0.0/0,::/0&reserved=162,104,222&mtu=1280&workers=2&detour=warp-selector&domain_resolver=local&domain_resolver_strategy=prefer_ipv4&udp_fragment=1#WARP"

	cfg, typ, name, err := ParseShareLink(link)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if typ != "wireguard" {
		t.Fatalf("expected wireguard type, got %s", typ)
	}
	if name != "WARP" {
		t.Fatalf("unexpected name: %s", name)
	}

	wgCfg, ok := cfg.(models.WireGuardConfig)
	if !ok {
		t.Fatalf("unexpected config type %T", cfg)
	}
	if wgCfg.Server != "engage.cloudflareclient.com" || wgCfg.ServerPort != 2408 {
		t.Fatalf("unexpected endpoint: %+v", wgCfg)
	}
	if len(wgCfg.LocalAddress) != 2 || wgCfg.LocalAddress[0] != "172.16.0.2/32" {
		t.Fatalf("unexpected local addresses: %+v", wgCfg.LocalAddress)
	}
	if len(wgCfg.AllowedIPs) != 2 || wgCfg.AllowedIPs[1] != "::/0" {
		t.Fatalf("unexpected allowed ips: %+v", wgCfg.AllowedIPs)
	}
	if len(wgCfg.Reserved) != 3 || wgCfg.Reserved[0] != 162 || wgCfg.Reserved[2] != 222 {
		t.Fatalf("unexpected reserved bytes: %+v", wgCfg.Reserved)
	}
	if wgCfg.DomainResolver != "local" || wgCfg.DomainResolverStrategy != "prefer_ipv4" {
		t.Fatalf("unexpected domain resolver fields: %+v", wgCfg)
	}
	if wgCfg.UDPFragment == nil || !*wgCfg.UDPFragment {
		t.Fatalf("expected udp_fragment=true")
	}
}

func TestGenerateWireGuardOutboundUsesPeersWhenAllowedIPsPresent(t *testing.T) {
	udpFragment := true
	rawCfg := models.WireGuardConfig{
		DialerOptions:          models.DialerOptions{Detour: "warp-selector", DomainResolver: "local", UDPFragment: &udpFragment},
		Server:                 "engage.cloudflareclient.com",
		ServerPort:             2408,
		LocalAddress:           []string{"172.16.0.2/32", "2606:4700:110:8765::2/128"},
		PrivateKey:             "private-key",
		PeerPublicKey:          "peer-public-key",
		AllowedIPs:             []string{"0.0.0.0/0", "::/0"},
		Reserved:               []uint8{162, 104, 222},
		MTU:                    1280,
		Workers:                2,
		DomainResolverStrategy: "prefer_ipv4",
	}
	svc := &SingBoxService{}
	out, err := svc.generateWireGuardEndpoint(&rawCfg, "wireguard-out")
	if err != nil {
		t.Fatalf("generate WireGuard endpoint: %v", err)
	}
	if out.Type != "wireguard" || out.Tag != "wireguard-out" {
		t.Fatalf("unexpected endpoint meta: %+v", out)
	}

	peers, ok := out.Extra["peers"].([]map[string]interface{})
	if !ok || len(peers) != 1 {
		t.Fatalf("expected one synthesized peer, got %#v", out.Extra["peers"])
	}
	if peers[0]["public_key"] != "peer-public-key" {
		t.Fatalf("unexpected peer config: %#v", peers[0])
	}
	if peers[0]["address"] != "engage.cloudflareclient.com" || peers[0]["port"] != 2408 {
		t.Fatalf("peer must use endpoint-format address/port keys: %#v", peers[0])
	}

	domainResolver, ok := out.Extra["domain_resolver"].(map[string]interface{})
	if !ok || domainResolver["server"] != "local" || domainResolver["strategy"] != "prefer_ipv4" {
		t.Fatalf("unexpected domain_resolver: %#v", out.Extra["domain_resolver"])
	}
	if out.Extra["udp_fragment"] != true {
		t.Fatalf("expected udp_fragment=true, got %#v", out.Extra["udp_fragment"])
	}
}

func TestBuildWireGuardShareLinkRoundTrip(t *testing.T) {
	udpFragment := true
	config := models.WireGuardConfig{
		DialerOptions: models.DialerOptions{
			Detour: "warp-selector", DomainResolver: "local", RoutingMark: "0x10", UDPFragment: &udpFragment,
		},
		Server:                 "engage.cloudflareclient.com",
		ServerPort:             2408,
		LocalAddress:           []string{"172.16.0.2/32", "2606:4700:110:8765::2/128"},
		PrivateKey:             "private-key",
		PeerPublicKey:          "peer-public-key",
		AllowedIPs:             []string{"0.0.0.0/0", "::/0"},
		Reserved:               []uint8{162, 104, 222},
		MTU:                    1280,
		Workers:                2,
		DomainResolverStrategy: "prefer_ipv4",
	}
	cfgBytes, _ := json.Marshal(config)

	node := models.ProxyNode{
		Name:   "WARP",
		Type:   "wireguard",
		Config: string(cfgBytes),
	}

	link, err := BuildShareLink(node)
	if err != nil {
		t.Fatalf("BuildShareLink failed: %v", err)
	}

	parsedCfg, typ, name, err := ParseShareLink(link)
	if err != nil {
		t.Fatalf("ParseShareLink failed: %v", err)
	}
	if typ != "wireguard" || name != "WARP" {
		t.Fatalf("unexpected round-trip metadata: type=%s name=%s", typ, name)
	}
	wgCfg := parsedCfg.(models.WireGuardConfig)
	if wgCfg.Detour != "warp-selector" || wgCfg.RoutingMark != "0x10" {
		t.Fatalf("unexpected round-trip cfg: %+v", wgCfg)
	}
	if len(wgCfg.Reserved) != 3 || wgCfg.Reserved[1] != 104 {
		t.Fatalf("unexpected round-trip reserved bytes: %+v", wgCfg.Reserved)
	}
}

func TestParseAndExportSOCKS5HLink(t *testing.T) {
	link := "socks5h://user:pass@example.com:1080#RemoteDNS"
	cfg, typ, name, err := ParseShareLink(link)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if typ != "socks5h" || name != "RemoteDNS" {
		t.Fatalf("unexpected metadata: type=%s name=%s", typ, name)
	}
	socksCfg, ok := cfg.(models.SOCKS5Config)
	if !ok {
		t.Fatalf("unexpected config type %T", cfg)
	}
	if socksCfg.Server != "example.com" || socksCfg.ServerPort != 1080 || socksCfg.Username != "user" || socksCfg.Password != "pass" {
		t.Fatalf("unexpected socks5h config: %+v", socksCfg)
	}

	cfgBytes, _ := json.Marshal(socksCfg)
	exported, err := BuildShareLink(models.ProxyNode{Name: name, Type: typ, Config: string(cfgBytes)})
	if err != nil {
		t.Fatalf("export failed: %v", err)
	}
	if !strings.HasPrefix(exported, "socks5h://") {
		t.Fatalf("expected socks5h scheme, got %s", exported)
	}
}

func TestGenerateSOCKS5HOutboundUsesSingBoxSocksType(t *testing.T) {
	rawCfg := models.SOCKS5Config{Server: "proxy.example.com", ServerPort: 1080, Username: "u", Password: "p"}
	svc := &SingBoxService{}
	out, err := svc.generateOutboundFromConfig("socks5h", &rawCfg, "socks5h-out")
	if err != nil {
		t.Fatalf("generate SOCKS5H outbound: %v", err)
	}
	if out.Type != "socks" || out.Tag != "socks5h-out" || out.Server != "proxy.example.com" || out.Port != 1080 {
		t.Fatalf("unexpected outbound: %+v", out)
	}
	if out.Extra["version"] != "5" || out.Extra["username"] != "u" || out.Extra["password"] != "p" {
		t.Fatalf("unexpected socks extra: %+v", out.Extra)
	}
}

func TestParseWireGuardLinkPreservesSchemeInFragmentAndAlias(t *testing.T) {
	link := "wireguard://private-key@engage.cloudflareclient.com:2408?publickey=peer-public-key&ip=172.16.0.2/32#wg://办公室"
	_, typ, name, err := ParseShareLink(link)
	if err != nil {
		t.Fatalf("parse wireguard link with wg:// fragment failed: %v", err)
	}
	if typ != "wireguard" || name != "wg://办公室" {
		t.Fatalf("got type=%q name=%q, want wireguard / wg://办公室", typ, name)
	}

	aliasLink := "wg://private-key@engage.cloudflareclient.com:2408?publickey=peer-public-key&ip=172.16.0.2/32#正常名称"
	cfg, typ, name, err := ParseShareLink(aliasLink)
	if err != nil {
		t.Fatalf("parse wg:// link failed: %v", err)
	}
	if typ != "wireguard" || name != "正常名称" {
		t.Fatalf("got type=%q name=%q, want wireguard / 正常名称", typ, name)
	}
	wgCfg := cfg.(models.WireGuardConfig)
	if wgCfg.Server != "engage.cloudflareclient.com" || wgCfg.ServerPort != 2408 || wgCfg.PrivateKey != "private-key" || wgCfg.PeerPublicKey != "peer-public-key" {
		t.Fatalf("unexpected wg:// parsed config: %+v", wgCfg)
	}
}

func TestParseWireGuardLinkReusesCommonDialerOptions(t *testing.T) {
	query := url.Values{
		"publickey":                {"peer-public-key"},
		"ip":                       {"172.16.0.2/32"},
		"interface-name":           {"wg0"},
		"detour":                   {"upstream-proxy"},
		"bind_interface":           {"eth0"},
		"inet4_bind_address":       {"192.0.2.10"},
		"inet6_bind_address":       {"2001:db8::10"},
		"protect_path":             {"/tmp/protect.sock"},
		"routing_mark":             {"0x12"},
		"reuse_addr":               {"1"},
		"netns":                    {"ns0"},
		"connect_timeout":          {"5"},
		"tcp_fast_open":            {"true"},
		"tcp_multi_path":           {"yes"},
		"udp_fragment":             {"0"},
		"network_strategy":         {"fallback"},
		"network_type":             {"wifi,cellular"},
		"fallback_network_type":    {"ethernet"},
		"fallback_delay":           {"2"},
		"domain_strategy":          {"prefer_ipv4"},
		"domain_resolver":          {"local"},
		"domain_resolver_strategy": {"prefer_ipv6"},
		"domain_resolver_options":  {`{"server":"stale","disable_cache":true}`},
	}
	link := "wireguard://private-key@engage.cloudflareclient.com:2408?" + query.Encode() + "#WG-Dialer"
	parsed, _, _, err := ParseShareLink(link)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	cfg := parsed.(models.WireGuardConfig)
	if cfg.InterfaceName != "wg0" || cfg.BindInterface != "eth0" {
		t.Fatalf("interface/bind mismatch: interface=%q bind=%q", cfg.InterfaceName, cfg.BindInterface)
	}
	if cfg.Detour != "upstream-proxy" || cfg.Inet4BindAddress != "192.0.2.10" || cfg.Inet6BindAddress != "2001:db8::10" ||
		cfg.ProtectPath != "/tmp/protect.sock" || cfg.RoutingMark != "0x12" || !cfg.ReuseAddr || cfg.NetNS != "ns0" ||
		cfg.ConnectTimeout != "5s" || !cfg.TCPFastOpen || !cfg.TCPMultiPath || cfg.NetworkStrategy != "fallback" ||
		!reflect.DeepEqual([]string(cfg.NetworkType), []string{"wifi", "cellular"}) ||
		!reflect.DeepEqual([]string(cfg.FallbackNetworkType), []string{"ethernet"}) ||
		cfg.FallbackDelay != "2s" || cfg.DomainStrategy != "prefer_ipv4" {
		t.Fatalf("common dialer options mismatch: %+v", cfg.DialerOptions)
	}
	if cfg.UDPFragment == nil || *cfg.UDPFragment {
		t.Fatalf("expected udp_fragment=false, got %v", cfg.UDPFragment)
	}
	if cfg.DomainResolver != "local" || cfg.DomainResolverStrategy != "prefer_ipv6" || cfg.DomainResolverOptions["disable_cache"] != true {
		t.Fatalf("domain resolver fields mismatch: resolver=%v strategy=%q options=%+v", cfg.DomainResolver, cfg.DomainResolverStrategy, cfg.DomainResolverOptions)
	}

	// Ensure interface-name alone never leaks into BindInterface for WireGuard.
	ifaceOnlyLink := "wireguard://private-key@engage.cloudflareclient.com:2408?publickey=peer-public-key&ip=172.16.0.2/32&interface-name=wg1"
	ifaceOnlyParsed, _, _, err := ParseShareLink(ifaceOnlyLink)
	if err != nil {
		t.Fatalf("parse interface-name only failed: %v", err)
	}
	ifaceOnlyCfg := ifaceOnlyParsed.(models.WireGuardConfig)
	if ifaceOnlyCfg.InterfaceName != "wg1" || ifaceOnlyCfg.BindInterface != "" {
		t.Fatalf("interface-name leaked into BindInterface: interface=%q bind=%q", ifaceOnlyCfg.InterfaceName, ifaceOnlyCfg.BindInterface)
	}

	// Preserve WireGuard-specific domain resolver error messages.
	if _, _, _, err := ParseShareLink("wireguard://private-key@engage.cloudflareclient.com:2408?publickey=peer&ip=10.0.0.2/32&domain_resolver=%7B"); err == nil || err.Error() != "invalid wireguard domain resolver JSON" {
		t.Fatalf("unexpected domain_resolver error: %v", err)
	}
	if _, _, _, err := ParseShareLink("wireguard://private-key@engage.cloudflareclient.com:2408?publickey=peer&ip=10.0.0.2/32&domain_resolver_options=%7B"); err == nil || err.Error() != "invalid wireguard domain resolver options JSON" {
		t.Fatalf("unexpected domain_resolver_options error: %v", err)
	}
}
