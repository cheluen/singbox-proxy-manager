package services

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"sb-proxy/backend/models"
)

const dispatchTag = "internal-policy-dispatch-in"

type connectionUpstream struct {
	label  string
	source string
}

type runtimeWiring struct {
	hash                                         string
	controller, scheduler, dispatch, manager     int
	controllerSecret, policySecret, memberSecret string
	nodes                                        map[int]models.ProxyNode
	upstreams                                    map[int]connectionUpstream
	policies                                     map[int]*models.PolicyConfig
	settings                                     models.Settings
	redactSecrets                                *strings.Replacer
	managerHosts                                 map[string]bool
}

type liveFeatures struct {
	mu         sync.RWMutex
	wiring     *runtimeWiring
	dispatcher *policyDispatcher
	epoch      uint64
	beforeStop func()
	observer   *Observability
}

var allocateLoopbackPort = defaultAllocateLoopbackPort

func defaultAllocateLoopbackPort(occupied map[int]bool) (int, error) {
	for {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		candidate := listener.Addr().(*net.TCPAddr).Port
		_ = listener.Close()
		if !occupied[candidate] {
			occupied[candidate] = true
			return candidate, nil
		}
	}
}

func allocateValidationPort(occupied map[int]bool, next *int) (int, error) {
	for range 65535 {
		candidate := *next
		*next++
		if *next > 65535 {
			*next = 1
		}
		if !occupied[candidate] {
			occupied[candidate] = true
			return candidate, nil
		}
	}
	return 0, fmt.Errorf("no unused loopback port available")
}

func newWiring(nodes []models.ProxyNode, settings models.Settings) (*runtimeWiring, error) {
	w, err := newRuntimeWiring(nodes, settings)
	if err != nil {
		return nil, err
	}
	w.initRuntimeMetadata(nodes)
	return w, nil
}

func newValidationWiring(nodes []models.ProxyNode, settings models.Settings) (*runtimeWiring, error) {
	return buildWiring(nodes, settings, false)
}

func newRuntimeWiring(nodes []models.ProxyNode, settings models.Settings) (*runtimeWiring, error) {
	return buildWiring(nodes, settings, true)
}

func buildWiring(nodes []models.ProxyNode, settings models.Settings, runtime bool) (*runtimeWiring, error) {
	w := &runtimeWiring{nodes: make(map[int]models.ProxyNode, len(nodes)), policies: map[int]*models.PolicyConfig{}, settings: settings}
	managerPort, _ := strconv.Atoi(os.Getenv("PORT"))
	if managerPort == 0 {
		managerPort = 30000
	}
	w.manager = managerPort
	occupied := map[int]bool{managerPort: true}
	for _, node := range nodes {
		w.nodes[node.ID] = node
		occupied[node.InboundPort] = true
		if node.Enabled && models.IsPolicy(node.Type) {
			parsed, err := node.ParseConfig()
			if err != nil {
				return nil, err
			}
			w.policies[node.ID] = parsed.(*models.PolicyConfig)
		}
	}
	ports := []*int{&w.controller}
	if len(w.policies) > 0 {
		ports = append(ports, &w.scheduler, &w.dispatch)
	}
	if !runtime {
		nextPort := 20000
		for _, port := range ports {
			candidate, err := allocateValidationPort(occupied, &nextPort)
			if err != nil {
				return nil, err
			}
			*port = candidate
		}
		w.controllerSecret = "validation-controller-secret"
		w.policySecret = "validation-policy-secret"
		w.memberSecret = "validation-member-secret"
		return w, nil
	}
	if len(w.policies) > 0 {
		w.managerHosts = map[string]bool{}
		if name, err := os.Hostname(); err == nil {
			w.managerHosts[normalizedTarget(name)] = true
		}
		addresses, err := net.InterfaceAddrs()
		if err != nil {
			return nil, fmt.Errorf("list local policy control addresses: %w", err)
		}
		for _, address := range addresses {
			if prefix, ok := address.(*net.IPNet); ok {
				w.managerHosts[prefix.IP.String()] = true
			}
		}
	}
	for _, port := range ports {
		candidate, err := allocateLoopbackPort(occupied)
		if err != nil {
			return nil, err
		}
		*port = candidate
	}
	var secrets [96]byte
	if _, err := rand.Read(secrets[:]); err != nil {
		return nil, err
	}
	w.controllerSecret = hex.EncodeToString(secrets[:32])
	w.policySecret = hex.EncodeToString(secrets[32:64])
	w.memberSecret = hex.EncodeToString(secrets[64:])
	return w, nil
}

func (w *runtimeWiring) initRuntimeMetadata(nodes []models.ProxyNode) {
	if w == nil {
		return
	}
	secretSet := map[string]bool{}
	addSecrets := func(values []string) {
		for _, value := range values {
			if value != "" {
				secretSet[value] = true
			}
		}
	}
	addSecrets(appendIPCheckConfigCredentials(nil, w.settings.GlobalUpstreamConfig))
	for _, group := range w.settings.GroupUpstreams {
		addSecrets(appendIPCheckConfigCredentials(nil, group.Config))
	}
	for _, node := range nodes {
		addSecrets(appendIPCheckConfigCredentials([]string{node.Password}, node.Config, node.UpstreamConfig))
	}
	w.upstreams = make(map[int]connectionUpstream, len(w.nodes))
	for nodeID, node := range w.nodes {
		source, upstream := w.settings.EffectiveUpstream(node)
		var display connectionUpstream
		switch source {
		case models.UpstreamModeGlobal, models.UpstreamModeGroup, models.UpstreamModeCustom:
			display = connectionUpstream{label: source + ": " + upstream.Type, source: source}
		case models.UpstreamModeLegacy:
			var legacy struct {
				Detour string `json:"detour"`
			}
			if json.Unmarshal([]byte(node.Config), &legacy) == nil && legacy.Detour != "" && legacy.Detour != "direct" {
				display = connectionUpstream{label: legacy.Detour, source: source}
				if upstreamID, ok := tagID(legacy.Detour, "node-", "-out"); ok {
					display.label = w.nodes[upstreamID].Name
				}
			}
		}
		w.upstreams[nodeID] = display
	}
	addSecrets([]string{w.policySecret, w.memberSecret, w.controllerSecret})
	secretList := make([]string, 0, len(secretSet))
	for secret := range secretSet {
		secretList = append(secretList, secret)
	}
	sort.Slice(secretList, func(i, j int) bool { return len(secretList[i]) > len(secretList[j]) })
	replacements := make([]string, 0, len(secretList)*2)
	for _, secret := range secretList {
		replacements = append(replacements, secret, "[redacted]")
	}
	w.redactSecrets = strings.NewReplacer(replacements...)
}

func loopback(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

func (w *runtimeWiring) addControls(config *SingBoxConfig) {
	config.Experimental = map[string]any{"clash_api": map[string]string{"external_controller": loopback(w.controller), "secret": w.controllerSecret}}
	if len(w.policies) == 0 {
		return
	}
	members := map[int]bool{}
	for _, policy := range w.policies {
		for _, id := range policy.MemberIDs {
			if member, ok := w.nodes[id]; ok && member.Enabled && !models.IsPolicy(member.Type) {
				members[id] = true
			}
		}
	}
	ids := make([]int, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	in := InboundConfig{Type: "socks", Tag: dispatchTag, Listen: "127.0.0.1", Port: w.dispatch}
	for _, id := range ids {
		username := fmt.Sprintf("member-%d", id)
		in.Users = append(in.Users, InboundUser{Username: username, Password: w.memberSecret})
		config.Route.Rules = append(config.Route.Rules, RouteRule{Inbound: []string{dispatchTag}, Outbound: fmt.Sprintf("node-%d-out", id), Extra: map[string]any{"auth_user": []string{username}}})
	}
	if len(in.Users) == 0 {
		in.Users = []InboundUser{{Username: "inactive", Password: w.memberSecret}}
	}
	config.Route.Rules = append(config.Route.Rules, RouteRule{Inbound: []string{dispatchTag}, Extra: map[string]any{"action": "reject"}})
	config.Inbounds = append(config.Inbounds, in)
}

func (s *SingBoxService) policyStatus(node models.ProxyNode) *models.PolicyStatus {
	if !models.IsPolicy(node.Type) {
		return nil
	}
	s.features.mu.RLock()
	dispatcher := s.features.dispatcher
	s.features.mu.RUnlock()
	if dispatcher != nil {
		if state := dispatcher.status(node.ID); state != nil {
			return state
		}
	}
	return &models.PolicyStatus{Effective: []int{}, Health: []models.MemberHealth{}, Warnings: []string{"policy is inactive"}}
}

func (s *SingBoxService) WithPolicyStatus(node models.ProxyNode) models.ProxyNode {
	node.PolicyStatus = s.policyStatus(node)
	return node
}

func (s *SingBoxService) startFeatures() error {
	s.features.mu.Lock()
	defer s.features.mu.Unlock()
	w := s.features.wiring
	if w != nil && len(w.policies) > 0 {
		var logEvent func(LogEvent)
		if observer := s.features.observer; observer != nil {
			logEvent = observer.record
		}
		dispatcher, err := startPolicyDispatcher(w, logEvent)
		if err != nil {
			return err
		}
		s.features.dispatcher = dispatcher
	}
	s.features.epoch++
	return nil
}

func (s *SingBoxService) stopFeatures() {
	s.features.mu.Lock()
	dispatcher := s.features.dispatcher
	s.features.dispatcher = nil
	s.features.mu.Unlock()
	if dispatcher != nil {
		dispatcher.close()
	}
}

func (s *SingBoxService) CheckPolicyIP(ctx context.Context, id int, check upstreamIPChecker) (*IPInfo, error) {
	s.features.mu.RLock()
	w := s.features.wiring
	running := s.features.dispatcher != nil
	s.features.mu.RUnlock()
	if w == nil || !running || w.policies[id] == nil {
		return nil, fmt.Errorf("policy is inactive")
	}
	return check(ctx, loopback(w.scheduler), fmt.Sprintf("policy-%d", id), w.policySecret)
}
