package backup

import (
	"cmp"
	"maps"
	"slices"

	"sb-proxy/backend/models"
)

func (plan *RestorePlan) RuntimeState(localNodes []models.ProxyNode, settings models.Settings) ([]models.ProxyNode, models.Settings, map[int]bool) {
	groupOrder, groupIDs := map[int]int{}, map[int]bool{}
	for _, group := range plan.localGroups {
		groupOrder[group.ID], groupIDs[group.ID] = group.SortOrder, true
	}
	settings.GroupUpstreams = maps.Clone(settings.GroupUpstreams)
	if settings.GroupUpstreams == nil {
		settings.GroupUpstreams = map[int]models.GroupUpstream{}
	}
	for _, group := range plan.groups {
		groupOrder[group.ID], groupIDs[group.ID] = group.SortOrder, true
		settings.GroupUpstreams[group.ID] = models.GroupUpstream{Enabled: group.UpstreamEnabled, ProxyDefinition: models.ProxyDefinition{Type: group.UpstreamType, Config: group.UpstreamConfig}}
	}
	if next := plan.settings; next != nil {
		settings.GlobalUpstreamEnabled, settings.GlobalUpstreamType, settings.GlobalUpstreamConfig = next.GlobalUpstreamEnabled, next.GlobalUpstreamType, next.GlobalUpstreamConfig
	}
	byID := make(map[int]models.ProxyNode, len(localNodes))
	for _, node := range localNodes {
		if plan.clearGroupPorts[node.GroupID] {
			node.InboundPort, node.InboundPortPinned = 0, false
		}
		if plan.disabledLocal[node.ID] {
			node.Enabled = false
		}
		byID[node.ID] = node
	}
	for _, node := range plan.nodes {
		byID[node.ID] = models.ProxyNode{ID: node.ID, GroupID: node.GroupID, Name: node.Name, Remark: node.Remark, Type: node.Type, Config: node.Config, SortOrder: node.SortOrder, Enabled: node.Enabled, InboundPort: node.InboundPort, InboundMode: node.InboundMode, InboundPortPinned: node.InboundPortPinned, Username: node.Username, Password: node.Password, TCPReuseEnabled: node.TCPReuseEnabled, UpstreamMode: node.UpstreamMode, UpstreamType: node.UpstreamType, UpstreamConfig: node.UpstreamConfig}
	}
	nodes := slices.Collect(maps.Values(byID))
	slices.SortFunc(nodes, func(left, right models.ProxyNode) int {
		return cmp.Or(cmp.Compare(groupOrder[left.GroupID], groupOrder[right.GroupID]), cmp.Compare(left.GroupID, right.GroupID), cmp.Compare(left.SortOrder, right.SortOrder), cmp.Compare(left.ID, right.ID))
	})
	return nodes, settings, groupIDs
}
