package backup

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"sb-proxy/backend/models"
	"sb-proxy/backend/services"
)

func (plan *RestorePlan) prepareNodes(ctx context.Context, tx *sql.Tx, bundle *Bundle, groups map[int]GroupRecord) error {
	local, err := readNodes(ctx, tx)
	if err != nil {
		return err
	}
	for _, node := range local {
		plan.localNodes[node.ID] = node
	}
	tlsReady := false
	if slices.ContainsFunc(bundle.Nodes, func(node NodeRecord) bool {
		return strings.EqualFold(strings.TrimSpace(node.InboundMode), models.InboundModeHTTPS)
	}) {
		var cert, key string
		if err := tx.QueryRowContext(ctx, "SELECT inbound_tls_cert_path,inbound_tls_key_path FROM settings WHERE singleton_key=1").Scan(&cert, &key); err != nil {
			return err
		}
		tlsReady = services.ResolveInboundTLS(cert, key).Ready
	}
	projected := maps.Clone(plan.localNodes)
	seen := map[int]bool{}
	var policies []NodeRecord
	missingByID := map[int][]string{}
	disabledByID := map[int]bool{}
	for _, node := range bundle.Nodes {
		if seen[node.ID] {
			return problem(CodeCorruptedFile, "备份中存在重复节点 ID")
		}
		seen[node.ID] = true
		if _, exists := groups[node.GroupID]; !exists {
			plan.Result.skip(Nodes, node.ID, node.Name, fmt.Errorf("本机缺少目标分组 %d", node.GroupID))
			continue
		}
		wasEnabled := node.Enabled
		missing, err := prepareNode(&node, plan.localNodes[node.ID], bundle.Keys, tlsReady)
		if err != nil {
			plan.Result.skip(Nodes, node.ID, node.Name, err)
			continue
		}
		projected[node.ID] = node
		missingByID[node.ID], disabledByID[node.ID] = missing, wasEnabled && !node.Enabled
		if models.IsPolicy(node.Type) {
			policies = append(policies, node)
		} else {
			plan.nodes = append(plan.nodes, node)
		}
	}
	for _, node := range policies {
		pruned, err := resolvePolicy(&node, projected, groups)
		if err != nil {
			plan.Result.skip(Nodes, node.ID, node.Name, err)
			continue
		}
		if pruned {
			plan.Result.Warnings = append(plan.Result.Warnings, fmt.Sprintf("策略节点 %d 已清理失效的成员引用", node.ID))
		}
		plan.nodes = append(plan.nodes, node)
	}
	for _, node := range plan.nodes {
		plan.Result.missing(Nodes, node.ID, node.Name, missingByID[node.ID], disabledByID[node.ID])
		plan.Result.Summary.Nodes.count(plan.localNodes[node.ID].ID != 0)
	}
	return plan.allocatePorts(groups)
}

func prepareNode(node *NodeRecord, local NodeRecord, keys, tlsReady bool) ([]string, error) {
	if node.ID <= 0 || strings.TrimSpace(node.Name) == "" || node.InboundPort < 0 || node.InboundPort > 65535 {
		return nil, errors.New("节点 ID、名称或入站端口无效")
	}
	var err error
	node.InboundMode, err = models.NormalizeInboundMode(node.InboundMode)
	if err != nil {
		return nil, errors.New("入站模式无效")
	}
	if node.InboundMode == models.InboundModeHTTPS && !tlsReady {
		return nil, errors.New("本机缺少有效 HTTPS 入站证书")
	}
	node.UpstreamMode, err = models.NormalizeUpstreamMode(node.UpstreamMode)
	if err != nil || node.UpstreamMode == models.UpstreamModeCustom && node.UpstreamType == "" {
		return nil, errors.New("上游模式或类型无效")
	}
	node.Type = strings.ToLower(strings.TrimSpace(node.Type))
	if !keys {
		node.Password = local.Password
		if node.SubscriptionKey == "" {
			node.SubscriptionKey = local.SubscriptionKey
		}
		if node.Username == "" && node.Password != "" {
			node.Username = local.Username
		}
	}
	for _, check := range []struct {
		value string
		limit int
	}{{node.Name, 255}, {node.Remark, 1024}, {node.Type, 64}, {node.Username, 255}, {node.Password, 255}, {node.UpstreamType, 64}, {node.SubscriptionKey, 64}, {node.SubscriptionName, 255}} {
		if utf8.RuneCountInString(check.value) > check.limit {
			return nil, errors.New("节点字段超过数据库长度限制")
		}
	}
	if strings.ContainsAny(node.Username, "+\r\n") || strings.ContainsAny(node.Password, "\r\n") || node.Password != "" && node.Username == "" {
		return nil, errors.New("入站凭据格式无效")
	}
	node.Config, err = restoreConfig(node.Type, node.Config, local.Type, local.Config, keys)
	if err != nil {
		return nil, err
	}
	if _, err := (models.ProxyDefinition{Type: node.Type, Config: node.Config}).ParseConfig(); err != nil {
		return nil, errors.New("节点协议配置无效")
	}
	if err := checkFiles(node.Type, node.Config); err != nil {
		return nil, err
	}
	var missing []string
	if !keys {
		missing = MissingRequiredSecretFields(node.Type, node.Config)
		for index := range missing {
			missing[index] = "config." + missing[index]
		}
		if node.Username != "" && node.Password == "" {
			missing = append(missing, "password")
		}
	}
	upstreamMissing, err := restoreUpstream(node.UpstreamType, &node.UpstreamConfig, local.UpstreamType, local.UpstreamConfig, keys, "upstream_config")
	if err != nil {
		return nil, err
	}
	if err := checkFiles(node.UpstreamType, node.UpstreamConfig); err != nil {
		return nil, err
	}
	if len(missing) > 0 || len(upstreamMissing) > 0 && node.UpstreamMode == models.UpstreamModeCustom {
		node.Enabled = false
	}
	return append(missing, upstreamMissing...), nil
}

func checkFiles(protocol, config string) error {
	fields, err := configObject(config)
	if err != nil {
		return err
	}
	var paths []any
	if strings.EqualFold(protocol, "ssh") {
		paths = append(paths, field(fields, "private_key_path"))
	}
	tls, _ := field(fields, "tls_options").(object)
	ech, _ := field(tls, "ech").(object)
	paths = append(paths, field(tls, "certificate_path"), field(tls, "key_path"), field(ech, "config_path"))
	for _, value := range paths {
		if value == nil {
			continue
		}
		path, ok := value.(string)
		if !ok {
			return errors.New("本机文件路径格式无效")
		}
		if path != "" {
			if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("本机缺少所需文件 %q", path)
			}
		}
	}
	return nil
}

func (plan *RestorePlan) disableDependents(ctx context.Context, tx *sql.Tx, groups map[int]GroupRecord, blockedGroups map[int]bool, blockedGlobal bool) error {
	dependency := func(node NodeRecord) string {
		if !node.Enabled || models.IsPolicy(node.Type) {
			return ""
		}
		switch node.UpstreamMode {
		case models.UpstreamModeGroup, models.UpstreamModeGlobal:
			if blockedGroups[node.GroupID] {
				return fmt.Sprintf("分组 %d 上游", node.GroupID)
			}
			if node.UpstreamMode == models.UpstreamModeGlobal && blockedGlobal && !groups[node.GroupID].UpstreamEnabled {
				return "全局上游"
			}
		}
		return ""
	}
	changed := map[int]bool{}
	warn := func(id int, upstream string) {
		plan.Result.Warnings = append(plan.Result.Warnings, fmt.Sprintf("节点 %d 依赖的%s不可用，已自动禁用节点以防止绕过上游", id, upstream))
	}
	for index := range plan.nodes {
		node := &plan.nodes[index]
		changed[node.ID] = true
		if upstream := dependency(*node); upstream != "" {
			node.Enabled = false
			warn(node.ID, upstream)
		}
	}
	if !slices.Contains(plan.Result.ModulesApplied, Nodes) {
		local, err := readNodes(ctx, tx)
		if err != nil {
			return err
		}
		for _, node := range local {
			plan.localNodes[node.ID] = node
		}
	}
	plan.disabledLocal = map[int]bool{}
	for _, id := range slices.Sorted(maps.Keys(plan.localNodes)) {
		if changed[id] {
			continue
		}
		if upstream := dependency(plan.localNodes[id]); upstream != "" {
			plan.disabledLocal[id] = true
			warn(id, upstream)
		}
	}
	return nil
}

func resolvePolicy(node *NodeRecord, nodes map[int]NodeRecord, groups map[int]GroupRecord) (bool, error) {
	parsed, err := (models.ProxyDefinition{Type: node.Type, Config: node.Config}).ParseConfig()
	if err != nil {
		return false, errors.New("策略配置无效")
	}
	policy := parsed.(*models.PolicyConfig)
	if len(policy.MemberIDs) == 0 && len(policy.MemberSources) == 0 {
		return false, errors.New("策略缺少成员")
	}
	sources := policy.MemberSources
	if len(sources) == 0 {
		for _, id := range policy.MemberIDs {
			sources = append(sources, models.PolicyMemberSource{Type: models.PolicyMemberSourceNode, ID: id})
		}
	}
	policy.MemberIDs, policy.MemberSources = []int{}, nil
	seen := map[int]bool{}
	add := func(id int) {
		if !seen[id] {
			policy.MemberIDs = append(policy.MemberIDs, id)
			seen[id] = true
		}
	}
	var kept []models.PolicyMemberSource
	pruned, hasGroup := false, false
	for _, source := range sources {
		if source.Type == models.PolicyMemberSourceGroup {
			if _, exists := groups[source.ID]; !exists {
				pruned = true
				continue
			}
			hasGroup = true
			var members []NodeRecord
			for _, member := range nodes {
				if member.GroupID == source.ID && member.ID != node.ID && !models.IsPolicy(member.Type) {
					members = append(members, member)
				}
			}
			slices.SortFunc(members, func(left, right NodeRecord) int {
				return cmp.Or(cmp.Compare(left.SortOrder, right.SortOrder), cmp.Compare(left.ID, right.ID))
			})
			for _, member := range members {
				add(member.ID)
			}
		} else {
			member, exists := nodes[source.ID]
			if !exists {
				pruned = true
				continue
			}
			if member.ID == node.ID || models.IsPolicy(member.Type) {
				return false, fmt.Errorf("策略不能嵌套引用节点 %d", member.ID)
			}
			add(member.ID)
		}
		kept = append(kept, source)
	}
	if hasGroup {
		policy.MemberSources = kept
	}
	encoded, err := json.Marshal(policy)
	node.Config = string(encoded)
	return pruned, err
}

func (plan *RestorePlan) allocatePorts(groups map[int]GroupRecord) error {
	owners := map[int]int{}
	for _, node := range plan.localNodes {
		if node.InboundPort > 0 && !plan.clearGroupPorts[node.GroupID] {
			owners[node.InboundPort] = node.ID
		}
	}
	for _, node := range plan.nodes {
		if old := plan.localNodes[node.ID]; old.InboundPort != node.InboundPort || !groups[node.GroupID].AllocatePort {
			delete(owners, old.InboundPort)
		}
	}
	managerPort, err := strconv.Atoi(strings.TrimSpace(os.Getenv("PORT")))
	if err != nil || managerPort <= 0 || managerPort > 65535 {
		managerPort = 30000
	}
	owners[managerPort] = -1
	for _, node := range plan.nodes {
		if groups[node.GroupID].AllocatePort && node.InboundPort != 0 && owners[node.InboundPort] == 0 {
			owners[node.InboundPort] = node.ID
		}
	}
	for index := range plan.nodes {
		node := &plan.nodes[index]
		port := node.InboundPort
		group := groups[node.GroupID]
		if !group.AllocatePort {
			node.InboundPort, node.InboundPortPinned = 0, false
			if port != 0 {
				plan.Result.Warnings = append(plan.Result.Warnings, fmt.Sprintf("节点 %d 所在分组关闭端口分配，已清除端口 %d", node.ID, port))
			}
		} else if port != 0 && owners[port] != node.ID {
			candidate := max(group.StartPort, port+1)
			for candidate <= 65535 && owners[candidate] != 0 {
				candidate++
			}
			if candidate > 65535 {
				candidate = group.StartPort
				for candidate <= 65535 && owners[candidate] != 0 {
					candidate++
				}
			}
			if candidate > 65535 {
				return problem(CodeInvalidRequest, fmt.Sprintf("分组 %d 没有可用的入站端口", group.ID))
			}
			node.InboundPort, owners[candidate] = candidate, node.ID
			plan.Result.Warnings = append(plan.Result.Warnings, fmt.Sprintf("节点 %d 端口 %d 冲突，已分配 %d", node.ID, port, candidate))
		}
	}
	return nil
}
