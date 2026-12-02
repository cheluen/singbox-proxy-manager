package services

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"sb-proxy/backend/models"
)

func TestExpandBatchImportSourcesFetchesSubscriptionsWithBoundedConcurrency(t *testing.T) {
	useLoopbackSubscriptionClientForTest(t)

	var mu sync.Mutex
	active := 0
	maximumActive := 0
	started := make(chan struct{}, 20)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		active++
		if active > maximumActive {
			maximumActive = active
		}
		mu.Unlock()
		started <- struct{}{}

		select {
		case <-release:
		case <-r.Context().Done():
			return
		}

		mu.Lock()
		active--
		mu.Unlock()
		_, _ = fmt.Fprintf(w, "socks5://127.0.0.1:1080#node%s", strings.TrimPrefix(r.URL.Path, "/"))
	}))
	t.Cleanup(server.Close)

	urls := make([]string, 10)
	for index := range urls {
		urls[index] = fmt.Sprintf("%s/%02d", server.URL, index)
	}
	type expansionResult struct {
		items    []ImportItem
		failures []ImportFailure
		err      error
	}
	done := make(chan expansionResult, 1)
	go func() {
		items, failures, err := ExpandBatchImportSourcesWithType(
			context.Background(),
			[]string{strings.Join(urls, "\n")},
			BatchImportSourceSubscription,
		)
		done <- expansionResult{items: items, failures: failures, err: err}
	}()

	for count := 0; count < 2; count++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			close(release)
			result := <-done
			t.Fatalf("subscription fetches remained serial: %+v", result)
		}
	}
	close(release)
	result := <-done
	if result.err != nil || len(result.failures) != 0 || len(result.items) != len(urls) {
		t.Fatalf("unexpected concurrent expansion result: items=%d failures=%+v err=%v", len(result.items), result.failures, result.err)
	}
	mu.Lock()
	observedMaximum := maximumActive
	mu.Unlock()
	if observedMaximum < 2 || observedMaximum > batchImportFetchConcurrency {
		t.Fatalf("unexpected maximum subscription concurrency: got %d want 2..%d", observedMaximum, batchImportFetchConcurrency)
	}
	for index, item := range result.items {
		wantSuffix := fmt.Sprintf("#node%02d", index)
		if !strings.HasSuffix(item.Link, wantSuffix) {
			t.Fatalf("result order changed at index %d: link=%q want suffix=%q", index, item.Link, wantSuffix)
		}
	}
}

func TestExpandBatchImportSourcesStopsWhenRequestIsCancelled(t *testing.T) {
	useLoopbackSubscriptionClientForTest(t)

	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(started)
		<-request.Context().Done()
	}))
	t.Cleanup(server.Close)

	ctx, cancel := context.WithCancel(context.Background())
	type expansionResult struct {
		items    []ImportItem
		failures []ImportFailure
		err      error
	}
	done := make(chan expansionResult, 1)
	go func() {
		items, failures, err := ExpandBatchImportSourcesWithType(
			ctx,
			[]string{server.URL},
			BatchImportSourceSubscription,
		)
		done <- expansionResult{items: items, failures: failures, err: err}
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("subscription request did not start")
	}
	cancel()

	select {
	case result := <-done:
		if result.err != nil || len(result.items) != 0 || len(result.failures) != 1 {
			t.Fatalf("unexpected cancellation result: items=%d failures=%+v err=%v", len(result.items), result.failures, result.err)
		}
		if !strings.Contains(result.failures[0].Error, context.Canceled.Error()) {
			t.Fatalf("cancellation cause was lost: %+v", result.failures)
		}
	case <-time.After(time.Second):
		t.Fatal("batch import ignored request cancellation")
	}
}

func useLoopbackSubscriptionClientForTest(t *testing.T) {
	t.Helper()
	previous := subscriptionHTTPClient
	subscriptionHTTPClient = &http.Client{Timeout: subscriptionFetchTimeout}
	t.Cleanup(func() { subscriptionHTTPClient = previous })
}

func TestSubscriptionFailureDiagnostics(t *testing.T) {
	const pathToken, queryToken = "fixturePathMarker", "fixtureQueryMarker"
	sources := []string{"", "http://127.0.0.1/" + pathToken + "?key=" + queryToken, "http://localhost/" + pathToken + "?key=" + queryToken}
	for _, mode := range []BatchImportSourceType{BatchImportSourceAuto, BatchImportSourceSubscription} {
		_, failures, err := ExpandBatchImportSourcesWithType(t.Context(), sources, mode)
		if err != nil || len(failures) != 2 {
			t.Fatalf("%s: expected two failures, %v", mode, err)
		}
		for index, failure := range failures {
			if strings.Contains(failure.Error+failure.Source, pathToken) || strings.Contains(failure.Error+failure.Source, queryToken) || !strings.Contains(failure.Source, fmt.Sprintf("input %d", index+2)) || !strings.Contains(failure.Error, "subscription target") {
				t.Errorf("%s input %d lacks safe contextual diagnostic", mode, index+2)
			}
		}
	}
	if _, err := fetchSubscription(t.Context(), "https://example.invalid/"+pathToken+"%zz?key="+queryToken); err == nil || strings.Contains(err.Error(), pathToken) || strings.Contains(err.Error(), queryToken) || !strings.Contains(err.Error(), "invalid URL escape") {
		t.Error("malformed request disclosed the source")
	}
}

func TestSubscriptionRedirectAndStatusDiagnostics(t *testing.T) {
	useLoopbackSubscriptionClientForTest(t)
	const marker = "fixtureRedirectMarker"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" {
			http.Error(w, marker, http.StatusBadGateway)
			return
		}
		w.Header().Set("Location", "/"+marker+"%zz")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()
	if _, err := fetchSubscription(t.Context(), server.URL+"/status"); err == nil || !strings.Contains(err.Error(), "502") || strings.Contains(err.Error(), marker) {
		t.Error("missing safe subscription HTTP status")
	}
	if _, err := fetchSubscription(t.Context(), server.URL+"/"+marker); err == nil || strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), "redirect") {
		t.Error("invalid redirect diagnostic")
	}
	server.Close()
	if _, err := fetchSubscription(t.Context(), server.URL+"/"+marker+"?key="+marker); err == nil || strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), "connection refused") {
		t.Error("dial failure lost its safe transport cause")
	}
}

func TestExpandBatchImportSources_Base64Subscription(t *testing.T) {
	src := "trojan://pass123@example.com:443#A\nvless://00000000-0000-0000-0000-000000000000@example.com:443?security=tls&type=ws&path=%2Fws&host=example.com#B\n"
	encoded := base64.StdEncoding.EncodeToString([]byte(src))

	items, failures, err := ExpandBatchImportSourcesWithType(context.Background(), []string{encoded}, BatchImportSourceAuto)
	if err != nil {
		t.Fatalf("ExpandBatchImportSources: %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("unexpected failures: %+v", failures)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	if items[0].Link == "" || items[1].Link == "" {
		t.Fatalf("expected link items, got %+v", items)
	}
}

func TestShareLinkImportItemsCarryParsedConfiguration(t *testing.T) {
	for _, link := range []string{
		"trojan://import-secret@example.com:443#Parsed%20Trojan",
		"socks5://user:pass@example.com:1080#Parsed%20SOCKS",
		"http://user:pass@example.com:8080?proxy=1#Parsed%20HTTP",
		"vless://00000000-0000-0000-0000-000000000000@example.com:443?security=tls&type=ws&path=%2Fws#Parsed%20VLESS",
	} {
		t.Run(link, func(t *testing.T) {
			config, proxyType, name, err := ParseShareLink(link)
			if err != nil {
				t.Fatal(err)
			}
			want, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			for _, source := range []string{link, base64.StdEncoding.EncodeToString([]byte(link + "\n"))} {
				items, failures, err := ExpandBatchImportSourcesWithType(context.Background(), []string{source}, BatchImportSourceAuto)
				if err != nil || len(failures) != 0 || len(items) != 1 {
					t.Fatalf("展开失败：items=%d failures=%+v err=%v", len(items), failures, err)
				}
				item := items[0]
				got, err := json.Marshal(item.Config)
				if err != nil || string(got) != string(want) || item.Type != proxyType || item.Name != name || item.Link != link {
					t.Fatalf("解析结果没有完整传递：item=%+v err=%v", item, err)
				}
			}
		})
	}
}

func TestExpandBatchImportSources_ClashMetaYAML(t *testing.T) {
	yaml := `
proxies:
  - name: "SS1"
    type: ss
    server: ss.example.com
    port: 8388
    cipher: aes-128-gcm
    password: "pass"
  - name: "VLESS1"
    type: vless
    server: vless.example.com
    port: 443
    uuid: "11111111-1111-1111-1111-111111111111"
    tls: true
    servername: example.com
    network: ws
    ws-opts:
      path: /ws
      headers:
        Host: example.com
  - name: "HY2"
    type: hysteria2
    server: hy2.example.com
    port: 443
    password: "p"
    up: "30 Mbps"
    down: "200 Mbps"
    hop-interval: 30
    alpn: [h3]
    skip-cert-verify: true
  - name: "TUIC"
    type: tuic
    server: tuic.example.com
    port: 443
    uuid: "22222222-2222-2222-2222-222222222222"
    password: "pp"
    heartbeat-interval: 10000
    alpn: [h3]
    reduce-rtt: true
    disable-sni: true
    skip-cert-verify: true
  - name: "AnyTLS"
    type: anytls
    server: anytls.example.com
    port: 443
    password: "pw"
    idle-session-check-interval: 30
    idle-session-timeout: 30
    min-idle-session: 5
    alpn: [h2, http/1.1]
    skip-cert-verify: true
  - name: "HTTP1"
    type: http
    server: http.example.com
    port: 8080
    tls: false
    username: u
    password: p
  - name: "SOCKS1"
    type: socks5
    server: socks.example.com
    port: 1080
    username: u
    password: p
`

	items, failures, err := ExpandBatchImportSourcesWithType(context.Background(), []string{yaml}, BatchImportSourceAuto)
	if err != nil {
		t.Fatalf("ExpandBatchImportSources: %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("unexpected failures: %+v", failures)
	}
	if len(items) != 7 {
		t.Fatalf("expected 7 items, got %d", len(items))
	}

	var foundHY2, foundAnyTLS, foundTUIC bool
	for _, item := range items {
		switch item.Type {
		case "hy2":
			foundHY2 = true
			cfg, ok := item.Config.(models.Hysteria2Config)
			if !ok {
				t.Fatalf("hy2 config type mismatch: %T", item.Config)
			}
			if cfg.HopInterval != "30s" {
				t.Fatalf("expected hop_interval=30s, got %q", cfg.HopInterval)
			}
		case "anytls":
			foundAnyTLS = true
			cfg, ok := item.Config.(models.AnyTLSConfig)
			if !ok {
				t.Fatalf("anytls config type mismatch: %T", item.Config)
			}
			if cfg.IdleSessionCheckInterval != "30s" || cfg.IdleSessionTimeout != "30s" {
				t.Fatalf("unexpected anytls durations: check=%q timeout=%q", cfg.IdleSessionCheckInterval, cfg.IdleSessionTimeout)
			}
		case "tuic":
			foundTUIC = true
			cfg, ok := item.Config.(models.TUICConfig)
			if !ok {
				t.Fatalf("tuic config type mismatch: %T", item.Config)
			}
			if cfg.Heartbeat != "10s" {
				t.Fatalf("expected heartbeat=10s, got %q", cfg.Heartbeat)
			}
			if !cfg.ZeroRTTHandshake {
				t.Fatalf("expected zero_rtt_handshake=true")
			}
		}
	}

	if !foundHY2 || !foundAnyTLS || !foundTUIC {
		t.Fatalf("expected hy2/anytls/tuic items, got %+v", items)
	}
}

func TestExpandBatchImportSources_SubscriptionURL(t *testing.T) {
	useLoopbackSubscriptionClientForTest(t)
	sub := "trojan://pass123@example.com:443#A\nvless://00000000-0000-0000-0000-000000000000@example.com:443?security=tls#B\n"
	encoded := base64.StdEncoding.EncodeToString([]byte(sub))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sub" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(encoded))
	}))
	t.Cleanup(srv.Close)

	items, failures, err := ExpandBatchImportSourcesWithType(context.Background(), []string{srv.URL + "/sub"}, BatchImportSourceAuto)
	if err != nil {
		t.Fatalf("ExpandBatchImportSources: %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("unexpected failures: %+v", failures)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
}

func TestExpandBatchImportSources_ClashMetaYAMLWireGuard(t *testing.T) {
	yaml := `
proxies:
  - name: "WARP"
    type: wireguard
    server: engage.cloudflareclient.com
    port: 2408
    ip: 172.16.0.2
    ipv6: "2606:4700:110:8765::2"
    private-key: private-key
    public-key: peer-public-key
    allowed-ips: ["0.0.0.0/0", "::/0"]
    reserved: [162, 104, 222]
    mtu: 1280
    udp: true
    dialer-proxy: warp-selector
`

	items, failures, err := ExpandBatchImportSourcesWithType(context.Background(), []string{yaml}, BatchImportSourceAuto)
	if err != nil {
		t.Fatalf("ExpandBatchImportSources: %v", err)
	}
	if len(failures) != 0 {
		t.Fatalf("unexpected failures: %+v", failures)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}

	item := items[0]
	if item.Type != "wireguard" {
		t.Fatalf("unexpected type: %+v", item)
	}
	cfg, ok := item.Config.(models.WireGuardConfig)
	if !ok {
		t.Fatalf("wireguard config type mismatch: %T", item.Config)
	}
	if cfg.Server != "engage.cloudflareclient.com" || cfg.ServerPort != 2408 {
		t.Fatalf("unexpected endpoint: %+v", cfg)
	}
	if len(cfg.LocalAddress) != 2 || cfg.LocalAddress[0] != "172.16.0.2/32" {
		t.Fatalf("unexpected local addresses: %+v", cfg.LocalAddress)
	}
	if len(cfg.AllowedIPs) != 2 || cfg.Network != "udp" {
		t.Fatalf("unexpected wireguard config: %+v", cfg)
	}
	if len(cfg.Reserved) != 3 || cfg.Reserved[2] != 222 {
		t.Fatalf("unexpected reserved bytes: %+v", cfg.Reserved)
	}
	if cfg.Detour != "warp-selector" {
		t.Fatalf("unexpected detour: %+v", cfg)
	}
}

func TestExpandBatchImportSources_ClashPayloadPlaintextAndBase64(t *testing.T) {
	yaml := `payload:
  - name: "Payload-SS"
    type: ss
    server: ss.example.com
    port: 8388
    cipher: aes-128-gcm
    password: secret
`
	encoded := base64.StdEncoding.EncodeToString([]byte(yaml))

	plainItems, plainFailures, plainErr := ExpandBatchImportSourcesWithType(context.Background(), []string{yaml}, BatchImportSourceAuto)
	if plainErr != nil || len(plainFailures) != 0 || len(plainItems) != 1 {
		t.Fatalf("plaintext payload import failed: items=%+v failures=%+v err=%v", plainItems, plainFailures, plainErr)
	}

	b64Items, b64Failures, b64Err := ExpandBatchImportSourcesWithType(context.Background(), []string{encoded}, BatchImportSourceAuto)
	if b64Err != nil || len(b64Failures) != 0 || len(b64Items) != 1 {
		t.Fatalf("base64 payload import failed: items=%+v failures=%+v err=%v", b64Items, b64Failures, b64Err)
	}

	if !reflect.DeepEqual(plainItems, b64Items) {
		t.Fatalf("plaintext and base64 payload items differ: plain=%+v b64=%+v", plainItems, b64Items)
	}
	if plainItems[0].Type != "ss" || plainItems[0].Name != "Payload-SS" {
		t.Fatalf("unexpected imported item: %+v", plainItems[0])
	}
}
