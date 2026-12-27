package terminal

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tonyogo/gt-hub/internal/protocol"
)

const OfflineHostTTL = 24 * time.Hour

var validPaneIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)

type ManagedHost struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Hostname  string `json:"hostname"`
	IP        string `json:"ip"`
	Platform  string `json:"platform"`
	Status    string `json:"status"`
	LastSeen  int64  `json:"lastSeen"`
	StartTime *int64 `json:"startTime,omitempty"`
	Type      string `json:"type"`
	MachineID string `json:"machineId,omitempty"`
	Version   string `json:"version,omitempty"`
}

func cloneManagedHost(h *ManagedHost) ManagedHost {
	cp := *h
	if h.StartTime != nil {
		v := *h.StartTime
		cp.StartTime = &v
	}
	return cp
}

type RegisterAgentOpts struct {
	HostID    string
	Name      string
	Hostname  string
	IP        string
	Platform  string
	MachineID string
	Version   string
	StartTime *int64
	AgentPeer PeerConn
}

type HostManager struct {
	mu           sync.RWMutex
	hosts        map[string]*ManagedHost
	lastSeenMap  map[string]*atomic.Int64
	sessions     map[string]*TerminalSession
	paneSessions map[string]*TerminalSession
	rpc          *RPCDispatcher
	stopCh       chan struct{}
	closeOnce    sync.Once
}

func NormalizePaneID(paneID string) string {
	trimmed := strings.TrimSpace(paneID)
	if !validPaneIDRe.MatchString(trimmed) {
		return "main"
	}
	return trimmed
}

func NewHostManager(rpc *RPCDispatcher) *HostManager {
	if rpc == nil {
		rpc = NewRPCDispatcher()
	}
	hm := &HostManager{
		hosts:        make(map[string]*ManagedHost),
		lastSeenMap:  make(map[string]*atomic.Int64),
		sessions:     make(map[string]*TerminalSession),
		paneSessions: make(map[string]*TerminalSession),
		rpc:          rpc,
		stopCh:       make(chan struct{}),
	}
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-hm.stopCh:
				return
			case <-ticker.C:
				hm.PruneOfflineHosts(OfflineHostTTL)
			}
		}
	}()
	return hm
}

func (hm *HostManager) Close() {
	hm.closeOnce.Do(func() {
		close(hm.stopCh)
	})
	hm.mu.Lock()
	sessions := make([]*TerminalSession, 0, len(hm.sessions)+len(hm.paneSessions))
	for _, s := range hm.sessions {
		sessions = append(sessions, s)
	}
	for _, s := range hm.paneSessions {
		sessions = append(sessions, s)
	}
	hm.sessions = make(map[string]*TerminalSession)
	hm.paneSessions = make(map[string]*TerminalSession)
	hm.mu.Unlock()

	for _, s := range sessions {
		s.Destroy()
	}
}

func (hm *HostManager) resolveCanonicalHostIDLocked(input string) string {
	target := strings.TrimSpace(input)
	if target == "" {
		return ""
	}
	if _, ok := hm.hosts[target]; ok {
		return target
	}

	var byName []*ManagedHost
	for _, h := range hm.hosts {
		if h.Name == target {
			byName = append(byName, h)
		}
	}
	if len(byName) > 0 {
		for _, h := range byName {
			if h.Status == "online" {
				return h.ID
			}
		}
		return byName[0].ID
	}

	if len(target) >= 4 {
		lower := strings.ToLower(target)
		var byPrefix []*ManagedHost
		for _, h := range hm.hosts {
			if strings.HasPrefix(strings.ToLower(h.ID), lower) {
				byPrefix = append(byPrefix, h)
			}
		}
		if len(byPrefix) == 1 {
			return byPrefix[0].ID
		}
		if len(byPrefix) > 1 {
			for _, h := range byPrefix {
				if h.Status == "online" {
					return h.ID
				}
			}
		}
	}

	return ""
}

func (hm *HostManager) ResolveCanonicalHostID(input string) string {
	hm.mu.RLock()
	defer hm.mu.RUnlock()
	return hm.resolveCanonicalHostIDLocked(input)
}

func (hm *HostManager) destroyHostResourcesLocked(id string, toDestroy *[]*TerminalSession) {
	if s, ok := hm.sessions[id]; ok {
		delete(hm.sessions, id)
		*toDestroy = append(*toDestroy, s)
	}
	prefix := id + "::"
	for k, ps := range hm.paneSessions {
		if strings.HasPrefix(k, prefix) {
			delete(hm.paneSessions, k)
			*toDestroy = append(*toDestroy, ps)
		}
	}
	delete(hm.hosts, id)
	delete(hm.lastSeenMap, id)
}

func (hm *HostManager) setHostLastSeenLocked(id string, host *ManagedHost, now int64) {
	if host != nil {
		host.LastSeen = now
	}
	if ptr := hm.lastSeenMap[id]; ptr != nil {
		ptr.Store(now)
	} else {
		p := &atomic.Int64{}
		p.Store(now)
		hm.lastSeenMap[id] = p
	}
}

func (hm *HostManager) syncHostLastSeenLocked(id string, host *ManagedHost) {
	if host == nil {
		return
	}
	if ptr := hm.lastSeenMap[id]; ptr != nil {
		if v := ptr.Load(); v > host.LastSeen {
			host.LastSeen = v
		}
	}
}

func (hm *HostManager) PruneOfflineHosts(maxAge time.Duration) []string {
	now := time.Now().UnixMilli()
	maxAgeMs := maxAge.Milliseconds()
	var prunedIDs []string
	var toDestroy []*TerminalSession

	hm.mu.Lock()
	for id, host := range hm.hosts {
		hm.syncHostLastSeenLocked(id, host)
		if host.Status != "offline" {
			continue
		}
		sess := hm.sessions[id]
		if sess != nil {
			if p := sess.AgentPeer(); p != nil && p.IsOpen() {
				host.Status = "online"
				hm.setHostLastSeenLocked(id, host, now)
				continue
			}
		}
		age := now - host.LastSeen
		if maxAgeMs <= 0 || age >= maxAgeMs {
			prunedIDs = append(prunedIDs, id)
			hm.destroyHostResourcesLocked(id, &toDestroy)
		}
	}
	hm.mu.Unlock()

	for _, id := range prunedIDs {
		hm.rpc.CancelForHost(id, "")
	}
	for _, s := range toDestroy {
		s.Destroy()
	}
	return prunedIDs
}

func compareNaturalFold(a, b string) int {
	la := strings.ToLower(a)
	lb := strings.ToLower(b)
	ia, ib := 0, 0
	for ia < len(la) && ib < len(lb) {
		ca, cb := la[ia], lb[ib]
		if ca >= '0' && ca <= '9' && cb >= '0' && cb <= '9' {
			ja, jb := ia, ib
			for ja < len(la) && la[ja] >= '0' && la[ja] <= '9' {
				ja++
			}
			for jb < len(lb) && lb[jb] >= '0' && lb[jb] <= '9' {
				jb++
			}
			na, _ := strconv.Atoi(la[ia:ja])
			nb, _ := strconv.Atoi(lb[ib:jb])
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			ia, ib = ja, jb
			continue
		}
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
		ia++
		ib++
	}
	if len(la) != len(lb) {
		if len(la) < len(lb) {
			return -1
		}
		return 1
	}
	return 0
}

func (hm *HostManager) GetHosts() []ManagedHost {
	hm.PruneOfflineHosts(OfflineHostTTL)

	now := time.Now().UnixMilli()
	hm.mu.Lock()
	list := make([]ManagedHost, 0, len(hm.hosts))
	for id, host := range hm.hosts {
		hm.syncHostLastSeenLocked(id, host)
		if host.Status == "offline" {
			if sess := hm.sessions[id]; sess != nil {
				if p := sess.AgentPeer(); p != nil && p.IsOpen() {
					host.Status = "online"
					hm.setHostLastSeenLocked(id, host, now)
				}
			}
		}
		list = append(list, cloneManagedHost(host))
	}
	hm.mu.Unlock()

	sort.Slice(list, func(i, j int) bool {
		if list[i].Status != list[j].Status {
			return list[i].Status == "online"
		}
		return compareNaturalFold(list[i].Name, list[j].Name) < 0
	})
	return list
}

func (hm *HostManager) GetHost(hostIDOrName string) *ManagedHost {
	now := time.Now().UnixMilli()
	hm.mu.Lock()
	defer hm.mu.Unlock()
	canonicalID := hm.resolveCanonicalHostIDLocked(hostIDOrName)
	if canonicalID == "" {
		return nil
	}
	host := hm.hosts[canonicalID]
	if host == nil {
		return nil
	}
	hm.syncHostLastSeenLocked(canonicalID, host)
	if host.Status == "offline" {
		if sess := hm.sessions[canonicalID]; sess != nil {
			if p := sess.AgentPeer(); p != nil && p.IsOpen() {
				host.Status = "online"
				hm.setHostLastSeenLocked(canonicalID, host, now)
			}
		}
	}
	cp := cloneManagedHost(host)
	return &cp
}

func (hm *HostManager) GetSession(hostIDOrName, paneID string) *TerminalSession {
	if strings.TrimSpace(hostIDOrName) == "" {
		return nil
	}
	normalizedPane := NormalizePaneID(paneID)
	now := time.Now().UnixMilli()

	hm.mu.Lock()
	defer hm.mu.Unlock()
	canonicalID := hm.resolveCanonicalHostIDLocked(hostIDOrName)
	if canonicalID == "" {
		return nil
	}
	host := hm.hosts[canonicalID]
	sess := hm.sessions[canonicalID]
	if host != nil && sess != nil {
		if p := sess.AgentPeer(); p != nil && p.IsOpen() {
			if host.Status != "online" {
				host.Status = "online"
				hm.setHostLastSeenLocked(canonicalID, host, now)
			}
			if normalizedPane == "main" {
				return sess
			}
		}
	}
	if host == nil || host.Status != "online" {
		return nil
	}
	if normalizedPane == "main" {
		return sess
	}
	paneKey := canonicalID + "::" + normalizedPane
	paneSess := hm.paneSessions[paneKey]
	if paneSess == nil {
		var agentPeer PeerConn
		if sess != nil {
			agentPeer = sess.AgentPeer()
		}
		paneSess = NewTerminalSession(canonicalID, agentPeer, normalizedPane)
		hm.paneSessions[paneKey] = paneSess
	}
	return paneSess
}

func (hm *HostManager) IsAgentOnline(agentIdentifier string) bool {
	return hm.GetAgentPeer(agentIdentifier) != nil
}

func (hm *HostManager) GetAgentPeer(agentIdentifier string) PeerConn {
	if agentIdentifier == "" {
		return nil
	}
	hm.mu.RLock()
	defer hm.mu.RUnlock()
	canonicalID := hm.resolveCanonicalHostIDLocked(agentIdentifier)
	if canonicalID == "" {
		return nil
	}
	host := hm.hosts[canonicalID]
	if host == nil || host.Status != "online" {
		return nil
	}
	sess := hm.sessions[canonicalID]
	if sess == nil {
		return nil
	}
	p := sess.AgentPeer()
	if p != nil && p.IsOpen() {
		return p
	}
	return nil
}

func (hm *HostManager) RegisterAgent(meta RegisterAgentOpts) (*ManagedHost, error) {
	id := strings.TrimSpace(meta.HostID)
	if id == "" {
		return nil, fmt.Errorf("hostId is required")
	}
	targetName := strings.TrimSpace(meta.Name)
	if targetName == "" {
		targetName = strings.TrimSpace(meta.Hostname)
	}
	if targetName == "" {
		targetName = id
	}
	machineID := strings.TrimSpace(meta.MachineID)
	if machineID == "" {
		machineID = id
	}

	var toDestroy []*TerminalSession
	var prunedIDs []string
	var oldPeer PeerConn
	var paneSessionsToUpdate []*TerminalSession

	hm.mu.Lock()
	// 1. Machine ID uniqueness against online nodes
	for existingID, existingHost := range hm.hosts {
		if existingHost.MachineID != machineID {
			continue
		}
		var existingPeer PeerConn
		if sess := hm.sessions[existingID]; sess != nil {
			existingPeer = sess.AgentPeer()
		}
		if existingHost.Status == "online" && existingPeer != nil && existingPeer.IsOpen() && existingPeer != meta.AgentPeer {
			if existingID != id {
				hm.mu.Unlock()
				return nil, fmt.Errorf("Conflict: Machine (%s) already has an active agent '%s' (ID: %s) connected to this Hub. Each machine can only have ONE agent per Hub.", machineID, existingHost.Name, existingID)
			}
		} else if existingHost.Status == "offline" && existingID != id {
			prunedIDs = append(prunedIDs, existingID)
			hm.destroyHostResourcesLocked(existingID, &toDestroy)
		}
	}

	// 2. Name conflict against online nodes
	for existingID, existingHost := range hm.hosts {
		if existingID == id || existingHost.Name != targetName {
			continue
		}
		if existingHost.Status == "online" {
			hm.mu.Unlock()
			return nil, fmt.Errorf("Conflict: Host name '%s' is already in use by active node '%s'", targetName, existingID)
		}
		prunedIDs = append(prunedIDs, existingID)
		hm.destroyHostResourcesLocked(existingID, &toDestroy)
	}

	now := time.Now().UnixMilli()
	host := hm.hosts[id]
	if host == nil {
		st := now
		if meta.StartTime != nil {
			st = *meta.StartTime
		}
		hostname := meta.Hostname
		if hostname == "" {
			hostname = id
		}
		ip := meta.IP
		if ip == "" {
			ip = "127.0.0.1"
		}
		platform := meta.Platform
		if platform == "" {
			platform = "linux"
		}
		host = &ManagedHost{
			ID:        id,
			Name:      targetName,
			Hostname:  hostname,
			IP:        ip,
			Platform:  platform,
			Status:    "online",
			LastSeen:  now,
			StartTime: &st,
			Type:      "agent",
			MachineID: machineID,
			Version:   meta.Version,
		}
		hm.hosts[id] = host
		hm.setHostLastSeenLocked(id, host, now)
	} else {
		wasOffline := host.Status == "offline"
		host.Status = "online"
		hm.setHostLastSeenLocked(id, host, now)
		host.Name = targetName
		host.MachineID = machineID
		if meta.StartTime != nil {
			st := *meta.StartTime
			host.StartTime = &st
		} else if wasOffline || host.StartTime == nil {
			st := now
			host.StartTime = &st
		}
		if meta.Hostname != "" {
			host.Hostname = meta.Hostname
		}
		if meta.IP != "" {
			host.IP = meta.IP
		}
		if meta.Platform != "" {
			host.Platform = meta.Platform
		}
		if meta.Version != "" {
			host.Version = meta.Version
		}
	}

	sess := hm.sessions[id]
	superseded := false
	if sess == nil {
		sess = NewTerminalSession(id, meta.AgentPeer, "main")
		hm.sessions[id] = sess
	} else {
		cur := sess.AgentPeer()
		if cur != nil && cur != meta.AgentPeer {
			oldPeer = cur
			superseded = true
		}
		prefix := id + "::"
		for k, ps := range hm.paneSessions {
			if strings.HasPrefix(k, prefix) {
				paneSessionsToUpdate = append(paneSessionsToUpdate, ps)
			}
		}
	}
	hostCopy := cloneManagedHost(host)
	hm.mu.Unlock()

	for _, pid := range prunedIDs {
		hm.rpc.CancelForHost(pid, "")
	}
	for _, s := range toDestroy {
		s.Destroy()
	}
	if oldPeer != nil && oldPeer.IsOpen() {
		_ = oldPeer.Close(1000, "Superseded by new agent connection")
	}
	sess.UpdateAgentPeer(meta.AgentPeer)
	if superseded {
		hm.rpc.CancelForHost(id, "")
	}
	for _, ps := range paneSessionsToUpdate {
		ps.UpdateAgentPeer(meta.AgentPeer)
	}

	return &hostCopy, nil
}

func (hm *HostManager) IsCurrentAgentPeer(hostID string, peer PeerConn) bool {
	if peer == nil {
		return false
	}
	hm.mu.RLock()
	canonicalID := hm.resolveCanonicalHostIDLocked(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	sess := hm.sessions[canonicalID]
	hm.mu.RUnlock()
	if sess == nil {
		return false
	}
	return sess.AgentPeer() == peer
}

func (hm *HostManager) UnregisterAgent(hostID string, closingPeer PeerConn) {
	now := time.Now().UnixMilli()
	var mainToNotify *TerminalSession
	var panesToDestroy []*TerminalSession
	var canonicalID string

	hm.mu.Lock()
	canonicalID = hm.resolveCanonicalHostIDLocked(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	sess := hm.sessions[canonicalID]
	if closingPeer != nil && sess != nil {
		cur := sess.AgentPeer()
		if cur != nil && cur != closingPeer {
			hm.mu.Unlock()
			return
		}
	}

	if host := hm.hosts[canonicalID]; host != nil && host.Type == "agent" {
		host.Status = "offline"
		hm.setHostLastSeenLocked(canonicalID, host, now)
	}
	if sess != nil && (closingPeer == nil || sess.AgentPeer() == closingPeer) {
		mainToNotify = sess
	}

	prefix := canonicalID + "::"
	for k, ps := range hm.paneSessions {
		if strings.HasPrefix(k, prefix) {
			if closingPeer == nil || ps.AgentPeer() == closingPeer {
				delete(hm.paneSessions, k)
				panesToDestroy = append(panesToDestroy, ps)
			}
		}
	}
	hm.mu.Unlock()

	if mainToNotify != nil {
		mainToNotify.NotifyAgentDisconnected()
		mainToNotify.UpdateAgentPeer(nil)
		hm.rpc.CancelForHost(canonicalID, fmt.Sprintf("Agent %s disconnected; RPC cancelled", canonicalID))
	}
	for _, ps := range panesToDestroy {
		ps.NotifyAgentDisconnected()
		ps.UpdateAgentPeer(nil)
		ps.Destroy()
	}
}

func (hm *HostManager) TouchAgent(hostID string, peer PeerConn, meta *RegisterAgentOpts) {
	now := time.Now().UnixMilli()
	hm.mu.Lock()
	canonicalID := hm.resolveCanonicalHostIDLocked(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	host := hm.hosts[canonicalID]
	if host == nil {
		hm.mu.Unlock()
		if peer != nil {
			opts := RegisterAgentOpts{HostID: canonicalID, AgentPeer: peer}
			if meta != nil {
				opts = *meta
				opts.HostID = canonicalID
				opts.AgentPeer = peer
			}
			_, _ = hm.RegisterAgent(opts)
		}
		return
	}

	sess := hm.sessions[canonicalID]
	var curPeer PeerConn
	if sess != nil {
		curPeer = sess.AgentPeer()
	}
	if sess != nil && curPeer != nil && curPeer != peer && curPeer.IsOpen() {
		hm.mu.Unlock()
		if peer != nil && peer.IsOpen() {
			_ = peer.Close(1000, "Superseded by newer connection")
		}
		return
	}

	wasOffline := host.Status != "online"
	hm.setHostLastSeenLocked(canonicalID, host, now)
	if meta != nil && meta.StartTime != nil {
		st := *meta.StartTime
		host.StartTime = &st
	} else if wasOffline || host.StartTime == nil {
		st := now
		host.StartTime = &st
	}
	if meta != nil && meta.Version != "" {
		host.Version = meta.Version
	}
	if wasOffline {
		host.Status = "online"
	}

	var panesToUpdate []*TerminalSession
	needPeerUpdate := sess != nil && peer != nil && curPeer != peer
	if needPeerUpdate {
		prefix := canonicalID + "::"
		for k, ps := range hm.paneSessions {
			if strings.HasPrefix(k, prefix) {
				panesToUpdate = append(panesToUpdate, ps)
			}
		}
	}
	hm.mu.Unlock()

	if needPeerUpdate {
		sess.UpdateAgentPeer(peer)
		for _, ps := range panesToUpdate {
			ps.UpdateAgentPeer(peer)
		}
	}
}

func (hm *HostManager) HandleAgentData(hostID string, data []byte) {
	now := time.Now().UnixMilli()
	hm.mu.RLock()
	canonicalID := hm.resolveCanonicalHostIDLocked(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	sess := hm.sessions[canonicalID]
	host := hm.hosts[canonicalID]
	ls := hm.lastSeenMap[canonicalID]
	isOnline := host != nil && host.Status == "online"
	if isOnline && ls != nil {
		ls.Store(now)
	}
	hm.mu.RUnlock()

	if isOnline {
		if sess != nil {
			sess.HandleData(data)
		}
		return
	}

	hm.mu.Lock()
	canonicalID = hm.resolveCanonicalHostIDLocked(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	sess = hm.sessions[canonicalID]
	if h := hm.hosts[canonicalID]; h != nil {
		h.Status = "online"
		hm.setHostLastSeenLocked(canonicalID, h, now)
	}
	hm.mu.Unlock()

	if sess != nil {
		sess.HandleData(data)
	}
}

func (hm *HostManager) HandleAgentHistorySync(hostID, history string) {
	now := time.Now().UnixMilli()
	hm.mu.Lock()
	canonicalID := hm.resolveCanonicalHostIDLocked(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	sess := hm.sessions[canonicalID]
	if host := hm.hosts[canonicalID]; host != nil {
		host.Status = "online"
		hm.setHostLastSeenLocked(canonicalID, host, now)
	}
	hm.mu.Unlock()

	if sess != nil {
		sess.HandleHistorySync(history)
	}
}

func (hm *HostManager) DestroyPaneSession(hostIDOrName, paneID string, notifyAgent bool) bool {
	normalizedPane := NormalizePaneID(paneID)
	if normalizedPane == "main" {
		return false
	}

	hm.mu.Lock()
	canonicalID := hm.resolveCanonicalHostIDLocked(hostIDOrName)
	if canonicalID == "" {
		hm.mu.Unlock()
		return false
	}
	paneKey := canonicalID + "::" + normalizedPane
	paneSess := hm.paneSessions[paneKey]
	if paneSess != nil {
		delete(hm.paneSessions, paneKey)
	}
	var agentPeer PeerConn
	if paneSess != nil {
		agentPeer = paneSess.AgentPeer()
	} else if mainSess := hm.sessions[canonicalID]; mainSess != nil {
		agentPeer = mainSess.AgentPeer()
	}
	hm.mu.Unlock()

	if notifyAgent && agentPeer != nil && agentPeer.IsOpen() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = agentPeer.SendControl(ctx, map[string]any{
			"type":   "cmd_stream_kill",
			"taskId": "pane-" + normalizedPane,
			"signal": "SIGTERM",
		}, canonicalID)
		cancel()
	}
	if paneSess != nil {
		paneSess.Destroy()
		return true
	}
	return agentPeer != nil && agentPeer.IsOpen()
}

func (hm *HostManager) HandleAgentPaneData(hostID, paneID string, data []byte) {
	normalizedPane := NormalizePaneID(paneID)
	if normalizedPane == "main" {
		hm.HandleAgentData(hostID, data)
		return
	}
	now := time.Now().UnixMilli()
	hm.mu.RLock()
	canonicalID := hm.resolveCanonicalHostIDLocked(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	paneKey := canonicalID + "::" + normalizedPane
	sess := hm.paneSessions[paneKey]
	host := hm.hosts[canonicalID]
	ls := hm.lastSeenMap[canonicalID]
	isOnline := sess != nil && host != nil && host.Status == "online"
	if isOnline && ls != nil {
		ls.Store(now)
	}
	hm.mu.RUnlock()

	if isOnline {
		sess.HandleData(data)
		return
	}

	hm.mu.Lock()
	canonicalID = hm.resolveCanonicalHostIDLocked(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	paneKey = canonicalID + "::" + normalizedPane
	sess = hm.paneSessions[paneKey]
	if sess == nil {
		var agentPeer PeerConn
		if mainSess := hm.sessions[canonicalID]; mainSess != nil {
			agentPeer = mainSess.AgentPeer()
		}
		sess = NewTerminalSession(canonicalID, agentPeer, normalizedPane)
		hm.paneSessions[paneKey] = sess
	}
	if h := hm.hosts[canonicalID]; h != nil {
		h.Status = "online"
		hm.setHostLastSeenLocked(canonicalID, h, now)
	}
	hm.mu.Unlock()

	sess.HandleData(data)
}

func (hm *HostManager) HandleAgentPaneHistorySync(hostID, paneID, history string) {
	normalizedPane := NormalizePaneID(paneID)
	if normalizedPane == "main" {
		hm.HandleAgentHistorySync(hostID, history)
		return
	}
	now := time.Now().UnixMilli()
	hm.mu.Lock()
	canonicalID := hm.resolveCanonicalHostIDLocked(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	paneKey := canonicalID + "::" + normalizedPane
	sess := hm.paneSessions[paneKey]
	if sess == nil {
		var agentPeer PeerConn
		if mainSess := hm.sessions[canonicalID]; mainSess != nil {
			agentPeer = mainSess.AgentPeer()
		}
		sess = NewTerminalSession(canonicalID, agentPeer, normalizedPane)
		hm.paneSessions[paneKey] = sess
	}
	if host := hm.hosts[canonicalID]; host != nil {
		host.Status = "online"
		hm.setHostLastSeenLocked(canonicalID, host, now)
	}
	hm.mu.Unlock()

	sess.HandleHistorySync(history)
}

func (hm *HostManager) HandleAgentPaneExit(hostID, paneID string, exitCode int) {
	normalizedPane := NormalizePaneID(paneID)
	if normalizedPane == "main" {
		return
	}
	hm.mu.Lock()
	canonicalID := hm.resolveCanonicalHostIDLocked(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	paneKey := canonicalID + "::" + normalizedPane
	sess := hm.paneSessions[paneKey]
	if sess != nil {
		delete(hm.paneSessions, paneKey)
	}
	hm.mu.Unlock()

	if sess != nil {
		sess.NotifyPaneExited(exitCode)
		sess.Destroy()
	}
}

func (hm *HostManager) HandleAgentRPCResponse(resp map[string]any) {
	hm.rpc.ResolveFileRPC(resp)
}

func (hm *HostManager) HandleAgentCmdRPCResponse(resp map[string]any) {
	hm.rpc.ResolveCmdRPC(resp)
}

func (hm *HostManager) ClearPendingRPCForHost(hostID, reason string) {
	canonicalID := hm.ResolveCanonicalHostID(hostID)
	if canonicalID == "" {
		canonicalID = hostID
	}
	hm.rpc.CancelForHost(canonicalID, reason)
}

func (hm *HostManager) SendControlToAgent(hostIDOrName string, payload map[string]any) error {
	canonicalID := hm.ResolveCanonicalHostID(hostIDOrName)
	if canonicalID == "" {
		return fmt.Errorf("Agent %q is offline or unavailable", hostIDOrName)
	}
	peer := hm.GetAgentPeer(canonicalID)
	if peer == nil || !peer.IsOpen() {
		return fmt.Errorf("Agent %q is offline or unavailable", hostIDOrName)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return peer.SendControl(ctx, payload, canonicalID)
}

func (hm *HostManager) SendCmdRPC(ctx context.Context, hostIDOrName string, payload map[string]any, timeout time.Duration) map[string]any {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return map[string]any{"success": false, "error": err.Error()}
		}
	}
	canonicalID := hm.ResolveCanonicalHostID(hostIDOrName)
	if canonicalID == "" {
		return map[string]any{"success": false, "error": fmt.Sprintf("Agent %q is offline or unavailable", hostIDOrName)}
	}
	peer := hm.GetAgentPeer(canonicalID)
	if peer == nil || !peer.IsOpen() {
		return map[string]any{"success": false, "error": fmt.Sprintf("Agent %q is offline or unavailable", hostIDOrName)}
	}

	reqID, ch, cancel := hm.rpc.CreateCmdRPC(canonicalID, timeout)
	defer cancel()

	rpcPayload := make(map[string]any, len(payload)+2)
	for k, v := range payload {
		rpcPayload[k] = v
	}
	rpcPayload["type"] = "cmd_exec"
	rpcPayload["reqId"] = reqID

	sendCtx, sendCancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := peer.SendControl(sendCtx, rpcPayload, canonicalID)
	sendCancel()
	if err != nil {
		return map[string]any{"success": false, "error": err.Error()}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case res := <-ch:
		return res
	case <-ctx.Done():
		return map[string]any{"success": false, "error": ctx.Err().Error()}
	}
}

func (hm *HostManager) SendFileRPC(ctx context.Context, hostIDOrName, action, targetPath string, params map[string]any, rawUpload []byte, timeout time.Duration) map[string]any {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return map[string]any{"success": false, "error": err.Error()}
		}
	}
	canonicalID := hm.ResolveCanonicalHostID(hostIDOrName)
	if canonicalID == "" {
		return map[string]any{"success": false, "error": fmt.Sprintf("Agent %q is offline or unavailable", hostIDOrName)}
	}
	peer := hm.GetAgentPeer(canonicalID)
	if peer == nil || !peer.IsOpen() {
		return map[string]any{"success": false, "error": fmt.Sprintf("Agent %q is offline or unavailable", hostIDOrName)}
	}

	reqID, ch, cancel := hm.rpc.CreateFileRPC(canonicalID, timeout)
	defer cancel()

	caps := peer.Caps()
	if action == "upload_chunk" && caps.BinaryFile {
		restParams := make(map[string]any, len(params))
		for k, v := range params {
			if k == "rawBuffer" || k == "data" {
				continue
			}
			restParams[k] = v
		}
		pkt, err := protocol.EncodeBinaryJSONBufferPacket(
			protocol.MsgFileChunkReq,
			reqID,
			map[string]any{
				"action": action,
				"path":   targetPath,
				"params": restParams,
			},
			rawUpload,
		)
		if err != nil {
			return map[string]any{"success": false, "error": err.Error()}
		}
		sendCtx, sendCancel := context.WithTimeout(context.Background(), 15*time.Second)
		err = peer.SendBinary(sendCtx, pkt)
		sendCancel()
		if err != nil {
			return map[string]any{"success": false, "error": err.Error()}
		}
	} else {
		rpcPayload := map[string]any{
			"type":   "file_rpc",
			"reqId":  reqID,
			"action": action,
			"path":   targetPath,
			"params": params,
		}
		sendCtx, sendCancel := context.WithTimeout(context.Background(), 15*time.Second)
		err := peer.SendControl(sendCtx, rpcPayload, canonicalID)
		sendCancel()
		if err != nil {
			return map[string]any{"success": false, "error": err.Error()}
		}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case res := <-ch:
		return res
	case <-ctx.Done():
		return map[string]any{"success": false, "error": ctx.Err().Error()}
	}
}
