package mcp

import (
	"fmt"
	"strings"
)

const DefaultMaxOutputChars = 32768

func IsNodeAllowed(host HostEntry, allowedNodes []string) bool {
	if len(allowedNodes) == 0 {
		return true
	}
	hostID := strings.ToLower(strings.TrimSpace(host.ID))
	hostName := strings.ToLower(strings.TrimSpace(host.Name))
	for _, raw := range allowedNodes {
		item := strings.ToLower(strings.TrimSpace(raw))
		if item == "" {
			continue
		}
		if hostID == item || (hostName != "" && hostName == item) {
			return true
		}
	}
	return false
}

func FilterAllowedNodes(hosts []HostEntry, policy *SecurityPolicy) []HostEntry {
	if policy == nil || len(policy.AllowedNodes) == 0 {
		return hosts
	}
	out := make([]HostEntry, 0, len(hosts))
	for _, h := range hosts {
		if IsNodeAllowed(h, policy.AllowedNodes) {
			out = append(out, h)
		}
	}
	return out
}

func ResolveTargetNode(input string, hosts []HostEntry, policy *SecurityPolicy) (string, *HostEntry, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", nil, fmt.Errorf("Target node identifier is required.")
	}

	hasAllowlist := policy != nil && len(policy.AllowedNodes) > 0
	permitted := hosts
	if hasAllowlist {
		permitted = FilterAllowedNodes(hosts, policy)
	}

	// 1. Exact ID match
	for i := range permitted {
		if permitted[i].ID == trimmed {
			h := permitted[i]
			return h.ID, &h, nil
		}
	}

	// 2. Case-insensitive exact ID or Name match
	inputLower := strings.ToLower(trimmed)
	var exactCi []HostEntry
	for _, h := range permitted {
		if strings.ToLower(h.ID) == inputLower || (h.Name != "" && strings.ToLower(h.Name) == inputLower) {
			exactCi = append(exactCi, h)
		}
	}
	if len(exactCi) == 1 {
		h := exactCi[0]
		return h.ID, &h, nil
	}
	if len(exactCi) > 1 {
		return "", nil, fmt.Errorf(`Ambiguous node identifier "%s": matches multiple nodes (%s).`, trimmed, formatHostMatches(exactCi))
	}

	// 3. Prefix match on ID or Name
	var prefix []HostEntry
	for _, h := range permitted {
		if strings.HasPrefix(strings.ToLower(h.ID), inputLower) || (h.Name != "" && strings.HasPrefix(strings.ToLower(h.Name), inputLower)) {
			prefix = append(prefix, h)
		}
	}
	if len(prefix) == 1 {
		h := prefix[0]
		return h.ID, &h, nil
	}
	if len(prefix) > 1 {
		return "", nil, fmt.Errorf(`Ambiguous node identifier "%s": matches multiple nodes (%s).`, trimmed, formatHostMatches(prefix))
	}

	if hasAllowlist {
		return "", nil, fmt.Errorf(`Access denied: node "%s" is not in the allowed nodes list.`, trimmed)
	}
	return "", nil, fmt.Errorf(`Node "%s" not found.`, trimmed)
}

func formatHostMatches(hosts []HostEntry) string {
	parts := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if h.Name != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", h.ID, h.Name))
		} else {
			parts = append(parts, h.ID)
		}
	}
	return strings.Join(parts, ", ")
}

func CheckToolPermission(name string, policy *SecurityPolicy) (*ToolDefinition, error) {
	tool, ok := GetToolByName(name)
	if !ok {
		return nil, fmt.Errorf("Unknown tool: %s", name)
	}
	if policy != nil && policy.ReadOnly && !tool.ReadOnly {
		return nil, fmt.Errorf(`Permission denied: tool "%s" is disabled in read-only mode.`, name)
	}
	return tool, nil
}

func TruncateText(text string, maxChars, baseOffset int) (string, bool, int, int) {
	effectiveMax := maxChars
	if effectiveMax <= 0 {
		effectiveMax = DefaultMaxOutputChars
	}
	offset := baseOffset
	if offset < 0 {
		offset = 0
	}
	runes := []rune(text)
	total := len(runes)
	if total <= effectiveMax {
		return text, false, total, 0
	}
	shown := effectiveMax
	nextOffset := offset + shown
	sliced := string(runes[:shown])
	out := fmt.Sprintf("%s\n...[TRUNCATED: showing %d of %d chars. Use offset=%d to read more]", sliced, shown, total, nextOffset)
	return out, true, total, nextOffset
}
