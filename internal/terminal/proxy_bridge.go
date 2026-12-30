package terminal

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/Tonyogo/gt-hub/internal/agent"
	"github.com/Tonyogo/gt-hub/internal/protocol"
	"github.com/Tonyogo/gt-hub/internal/security"
)

var (
	cliStreamCongestionHighWaterBytes int64 = 6 * 1024 * 1024
	httpDownstreamPauseBytes                = 1 * 1024 * 1024
	httpDownstreamResumeBytes               = 512 * 1024
	httpDownstreamMaxBufferedBytes          = 8 * 1024 * 1024
)

const (
	proxyMaxChunkBytes                 = protocol.DefaultProxyChunkBytes
	maxDataChannelsPerHost             = 16
	dataChannelHeartbeatInterval       = 30 * time.Second
	dataChannelHeartbeatTimeout        = 75 * time.Second
	egressCacheTTL                     = 60 * time.Second
	egressRequestTimeout               = 8 * time.Second
	egressMaxBodyBytes                 = 16 * 1024
	proxyRPCTimeoutDefault             = 10 * time.Second
	proxyHighWaterMarkBytes            = 512 * 1024
	proxyControlReserveBytes     int64 = 512 * 1024
)

func proxyChunkSize(peer PeerConn) int {
	if peer == nil {
		return protocol.DefaultProxyChunkBytes
	}
	n := peer.Caps().MaxProxyChunk
	if n <= protocol.DefaultProxyChunkBytes {
		return protocol.DefaultProxyChunkBytes
	}
	if n >= protocol.MaxProxyChunkBytes {
		return protocol.MaxProxyChunkBytes
	}
	return n
}

var hopByHopHeaders = map[string]bool{
	"connection":          true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
	"proxy-connection":    true,
}

type EgressIPInfo struct {
	IP        string `json:"ip"`
	Loc       string `json:"loc,omitempty"`
	Colo      string `json:"colo,omitempty"`
	Source    string `json:"source"`
	CheckedAt int64  `json:"checkedAt"`
}

func ParseCloudflareTrace(text string) (ip, loc, colo string) {
	for _, rawLine := range strings.Split(text, "\n") {
		rawLine = strings.TrimRight(rawLine, "\r")
		eq := strings.IndexByte(rawLine, '=')
		if eq == -1 {
			continue
		}
		key := strings.TrimSpace(rawLine[:eq])
		val := strings.TrimSpace(rawLine[eq+1:])
		if val == "" {
			continue
		}
		switch key {
		case "ip":
			if net.ParseIP(val) != nil {
				ip = val
			}
		case "loc":
			loc = val
		case "colo":
			colo = val
		}
	}
	return ip, loc, colo
}

func ParseIpifyJSON(text string) string {
	var parsed struct {
		IP string `json:"ip"`
	}
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		return ""
	}
	candidate := strings.TrimSpace(parsed.IP)
	if candidate != "" && net.ParseIP(candidate) != nil {
		return candidate
	}
	return ""
}

func StripProxySessionCookie(cookieHeader string) string {
	if cookieHeader == "" {
		return ""
	}
	parts := strings.Split(cookieHeader, ";")
	retained := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" || strings.HasPrefix(trimmed, "gt_proxy_session=") {
			continue
		}
		retained = append(retained, trimmed)
	}
	return strings.Join(retained, "; ")
}

type HTTPProxyOpts struct {
	HostID                string
	TargetURL             string
	TimeoutMs             int
	Insecure              bool
	PreserveCustomHeaders bool
	HubSecretKey          string
}

type TCPStreamConsumer struct {
	OnConnected func()
	OnData      func(payload []byte)
	OnRawFrame  func(raw []byte, payloadLen int)
	OnClose     func(errorMsg, code string)
}

type LocalTCPStreamHandle struct {
	StreamID          string
	Write             func(chunk []byte) bool
	WriteStatus       func(chunk []byte) (accepted bool, highWater bool)
	WriteWait         func(ctx context.Context, chunk []byte) bool
	IsOpen            func() bool
	GetBufferedAmount func() int64
	Close             func()
}

type agentDataChannel struct {
	peer         PeerConn
	hostID       string
	sessionID    string
	channelID    string
	mu           sync.Mutex
	tcpStreams   map[string]bool
	httpRequests map[string]bool
	disconnected bool
}

type activeHTTPRequestState struct {
	reqID       string
	hostID      string
	agentPeer   PeerConn
	dataChannel *agentDataChannel

	headersCh  chan struct{}
	headersErr chan error

	mu               sync.Mutex
	cond             *sync.Cond
	headersReceived  bool
	statusCode       int
	statusMsg        string
	respHeaders      http.Header
	chunks           [][]byte
	bufferedBytes    int
	downstreamPaused bool
	desiredPaused    bool
	lastSentPaused   bool
	flowSeq          uint64
	flowWorkerActive bool
	ended            bool
	endErr           error
	closed           bool
	closedAtomic     atomic.Bool
	uploadCancel     context.CancelFunc
}

type activeTCPStreamState struct {
	streamID    string
	hostID      string
	consumer    TCPStreamConsumer
	cliPeer     PeerConn
	agentPeer   PeerConn
	dataChannel *agentDataChannel
	closed      atomic.Bool

	rateMu      sync.Mutex
	rateBucket  int64
	curBucketB  int64
	prevBucketB int64
	totalDownB  int64
}

func (s *activeTCPStreamState) recordDownstream(n int64, nowMs int64) {
	bucket := nowMs / 2000
	s.rateMu.Lock()
	if bucket != s.rateBucket {
		if bucket == s.rateBucket+1 {
			s.prevBucketB = s.curBucketB
		} else {
			s.prevBucketB = 0
		}
		s.curBucketB = 0
		s.rateBucket = bucket
	}
	s.curBucketB += n
	s.totalDownB += n
	s.rateMu.Unlock()
}

func (s *activeTCPStreamState) recentDownstream(nowMs int64) (recent, total int64) {
	bucket := nowMs / 2000
	s.rateMu.Lock()
	if bucket != s.rateBucket {
		if bucket == s.rateBucket+1 {
			s.prevBucketB = s.curBucketB
		} else {
			s.prevBucketB = 0
		}
		s.curBucketB = 0
		s.rateBucket = bucket
	}
	recent = s.prevBucketB + s.curBucketB
	total = s.totalDownB
	s.rateMu.Unlock()
	return recent, total
}

type portListRPCResult struct {
	success bool
	status  int
	ports   []agent.ListeningPortInfo
	errMsg  string
}

type pingRPCResult struct {
	success        bool
	status         int
	hubAgentRttMs  int64
	agentTimestamp int64
	errMsg         string
}

type probeRPCResult struct {
	success bool
	status  int
	results []agent.TargetProbeResult
	errMsg  string
}

type egressCacheEntry struct {
	info      *EgressIPInfo
	expiresAt time.Time
}

type tcpStreamMapKey struct {
	hostID   string
	streamID string
}

type ProxyBridge struct {
	hm *HostManager

	// Strict lock hierarchy: pb.mu -> pb.httpMu -> pb.tcpMu -> ch.mu.
	// pb.mu guards control-plane & data-channel state; httpMu and tcpMu allow
	// concurrent RLock lookups on the data plane.
	mu                   sync.Mutex
	hubSecretKey         string
	dataHBInterval       time.Duration
	dataHBTimeout        time.Duration
	hostProxyDataSession map[string]string
	hostDataChannels     map[string]map[*agentDataChannel]bool
	egressCache          map[string]egressCacheEntry

	httpMu             sync.RWMutex
	activeHTTPRequests map[string]*activeHTTPRequestState
	hostToHTTPRequests map[string]map[string]bool

	tcpMu            sync.RWMutex
	activeTCPStreams map[tcpStreamMapKey]*activeTCPStreamState
	hostToTCPStreams map[string]map[string]bool
	cliToTCPStreams  map[PeerConn]map[string]string

	pendingPortListRPCs map[string]struct {
		hostID string
		ch     chan portListRPCResult
	}
	pendingPingRPCs map[string]struct {
		hostID  string
		startAt time.Time
		ch      chan pingRPCResult
	}
	pendingProbeRPCs map[string]struct {
		hostID string
		ch     chan probeRPCResult
	}
}

func NewProxyBridge(hm *HostManager) *ProxyBridge {
	return &ProxyBridge{
		hm:                   hm,
		activeHTTPRequests:   make(map[string]*activeHTTPRequestState),
		hostToHTTPRequests:   make(map[string]map[string]bool),
		activeTCPStreams:     make(map[tcpStreamMapKey]*activeTCPStreamState),
		hostToTCPStreams:     make(map[string]map[string]bool),
		cliToTCPStreams:      make(map[PeerConn]map[string]string),
		hostProxyDataSession: make(map[string]string),
		hostDataChannels:     make(map[string]map[*agentDataChannel]bool),
		egressCache:          make(map[string]egressCacheEntry),
		pendingPortListRPCs: make(map[string]struct {
			hostID string
			ch     chan portListRPCResult
		}),
		pendingPingRPCs: make(map[string]struct {
			hostID  string
			startAt time.Time
			ch      chan pingRPCResult
		}),
		pendingProbeRPCs: make(map[string]struct {
			hostID string
			ch     chan probeRPCResult
		}),
	}
}

func (pb *ProxyBridge) SetHubSecretKey(key string) {
	pb.mu.Lock()
	pb.hubSecretKey = key
	pb.mu.Unlock()
}

func newRandomProxyID(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%d-%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

func (pb *ProxyBridge) resolveCanonicalHost(hostID string) string {
	if pb.hm == nil {
		return hostID
	}
	if cid := pb.hm.ResolveCanonicalHostID(hostID); cid != "" {
		return cid
	}
	return hostID
}

func (pb *ProxyBridge) RegisterAgentSession(hostID, sessionID string) {
	canonicalHostID := pb.resolveCanonicalHost(hostID)

	pb.mu.Lock()
	var toClose []*agentDataChannel
	if set := pb.hostDataChannels[canonicalHostID]; set != nil {
		for ch := range set {
			if sessionID == "" || ch.sessionID != sessionID {
				toClose = append(toClose, ch)
			}
		}
	}
	if sessionID != "" {
		pb.hostProxyDataSession[canonicalHostID] = sessionID
	} else {
		delete(pb.hostProxyDataSession, canonicalHostID)
		if canonicalHostID != hostID {
			delete(pb.hostProxyDataSession, hostID)
		}
	}
	pb.mu.Unlock()

	for _, ch := range toClose {
		pb.handleAgentDataChannelDisconnected(ch)
		_ = ch.peer.Close(websocket.StatusGoingAway, "Agent session superseded")
	}
}

func (pb *ProxyBridge) GetDataChannelCount(hostID string) int {
	canonicalHostID := pb.resolveCanonicalHost(hostID)
	pb.mu.Lock()
	defer pb.mu.Unlock()

	activeSess := pb.hostProxyDataSession[canonicalHostID]
	set := pb.hostDataChannels[canonicalHostID]
	if set == nil {
		return 0
	}
	count := 0
	for ch := range set {
		ch.mu.Lock()
		disc := ch.disconnected
		ch.mu.Unlock()
		if !disc && ch.peer.IsOpen() && (activeSess == "" || ch.sessionID == activeSess) {
			count++
		}
	}
	return count
}

func (pb *ProxyBridge) selectAgentChannelLocked(hostID string) *agentDataChannel {
	canonicalHostID := pb.resolveCanonicalHost(hostID)
	activeSess := pb.hostProxyDataSession[canonicalHostID]
	set := pb.hostDataChannels[canonicalHostID]
	if len(set) == 0 {
		return nil
	}

	var best *agentDataChannel
	bestLoad := int(^uint(0) >> 1)
	bestBuffered := int64(^uint64(0) >> 1)

	for ch := range set {
		ch.mu.Lock()
		disc := ch.disconnected
		load := len(ch.tcpStreams) + len(ch.httpRequests)
		ch.mu.Unlock()
		if disc || !ch.peer.IsOpen() {
			continue
		}
		if activeSess != "" && ch.sessionID != activeSess {
			continue
		}
		buffered := ch.peer.BufferedAmount()
		if load < bestLoad || (load == bestLoad && buffered < bestBuffered) {
			best = ch
			bestLoad = load
			bestBuffered = buffered
		}
	}
	return best
}

// HandleAgentDataConnection manages an /api/terminal/agent-data-ws peer connection.
func (pb *ProxyBridge) HandleAgentDataConnection(ctx context.Context, conn PeerConn, r *http.Request) {
	if conn == nil || r == nil {
		return
	}
	q := r.URL.Query()
	rawHostID := strings.TrimSpace(q.Get("hostId"))
	if rawHostID == "" {
		rawHostID = strings.TrimSpace(q.Get("id"))
	}
	sessionID := strings.TrimSpace(q.Get("sessionId"))
	channelID := strings.TrimSpace(q.Get("channelId"))
	if channelID == "" {
		channelID = "0"
	}

	canonicalHostID := pb.resolveCanonicalHost(rawHostID)

	pb.mu.Lock()
	expectedSess := pb.hostProxyDataSession[canonicalHostID]
	online := pb.hm != nil && pb.hm.IsAgentOnline(canonicalHostID)
	var stale []*agentDataChannel
	if set := pb.hostDataChannels[canonicalHostID]; len(set) > 0 {
		for existing := range set {
			existing.mu.Lock()
			disc := existing.disconnected
			existing.mu.Unlock()
			if disc || !existing.peer.IsOpen() || (expectedSess != "" && existing.sessionID != expectedSess) {
				stale = append(stale, existing)
			}
		}
		for _, s := range stale {
			delete(set, s)
		}
		if len(set) == 0 {
			delete(pb.hostDataChannels, canonicalHostID)
		}
	}
	existingCount := len(pb.hostDataChannels[canonicalHostID])
	if rawHostID == "" || canonicalHostID == "" || !online || sessionID == "" || expectedSess != sessionID || existingCount >= maxDataChannelsPerHost {
		pb.mu.Unlock()
		for _, s := range stale {
			pb.handleAgentDataChannelDisconnected(s)
			_ = s.peer.Close(websocket.StatusGoingAway, "Stale data channel evicted")
		}
		_ = conn.Close(websocket.StatusPolicyViolation, "Invalid, expired, or capped proxy data session")
		return
	}

	ch := &agentDataChannel{
		peer:         conn,
		hostID:       canonicalHostID,
		sessionID:    sessionID,
		channelID:    channelID,
		tcpStreams:   make(map[string]bool),
		httpRequests: make(map[string]bool),
	}
	if pb.hostDataChannels[canonicalHostID] == nil {
		pb.hostDataChannels[canonicalHostID] = make(map[*agentDataChannel]bool)
	}
	pb.hostDataChannels[canonicalHostID][ch] = true
	pb.mu.Unlock()

	for _, s := range stale {
		pb.handleAgentDataChannelDisconnected(s)
		_ = s.peer.Close(websocket.StatusGoingAway, "Stale data channel evicted")
	}

	defer pb.handleAgentDataChannelDisconnected(ch)

	hbInterval := pb.dataHBInterval
	if hbInterval <= 0 {
		hbInterval = dataChannelHeartbeatInterval
	}
	hbTimeout := pb.dataHBTimeout
	if hbTimeout <= 0 {
		hbTimeout = dataChannelHeartbeatTimeout
	}
	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixMilli())
	hbDone := make(chan struct{})
	defer close(hbDone)
	go func() {
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-hbDone:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				idle := time.Since(time.UnixMilli(lastActivity.Load()))
				if idle > hbTimeout {
					_ = conn.Close(websocket.StatusGoingAway, "Data channel heartbeat timeout")
					return
				}
				if idle >= hbInterval {
					_ = conn.SendControl(ctx, map[string]any{"type": "ping"}, canonicalHostID)
				}
			}
		}
	}()

	reader, ok := conn.(interface {
		ReadMessage(context.Context) (bool, []byte, error)
	})
	if !ok {
		<-ctx.Done()
		return
	}

	for {
		isBinary, data, err := reader.ReadMessage(ctx)
		if err != nil {
			return
		}
		lastActivity.Store(time.Now().UnixMilli())
		pb.dispatchAgentDataMessage(canonicalHostID, conn, isBinary, data)
	}
}

func (pb *ProxyBridge) dispatchAgentDataMessage(canonicalHostID string, conn PeerConn, isBinary bool, data []byte) {
	if isBinary {
		if len(data) == 0 {
			return
		}
		firstByte := data[0]
		if firstByte == protocol.MsgControlJSON {
			if ctrl, ok := protocol.DecodeControlJSONPacket(data); ok {
				if t, _ := ctrl["type"].(string); t == "ping" {
					_ = conn.SendControl(context.Background(), map[string]any{"type": "pong"}, canonicalHostID)
				} else {
					pb.HandleAgentControlMessage(canonicalHostID, ctrl)
				}
			}
			return
		}
		if firstByte == protocol.MsgProxyTCPData || firstByte == protocol.MsgProxyHTTPResBody || firstByte == protocol.MsgProxyHTTPReqBody {
			if pkt, ok := protocol.DecodeBinaryPacket(data); ok {
				pb.HandleAgentBinaryFrame(canonicalHostID, pkt)
			}
		}
		return
	}

	msgStr := string(data)
	if strings.HasPrefix(msgStr, protocol.WSPrefixJSON) {
		var ctrl map[string]any
		if err := json.Unmarshal([]byte(msgStr[len(protocol.WSPrefixJSON):]), &ctrl); err != nil {
			return
		}
		if t, _ := ctrl["type"].(string); t == "ping" {
			_ = conn.SendControl(context.Background(), map[string]any{"type": "pong"}, canonicalHostID)
		} else if t != "" {
			pb.HandleAgentControlMessage(canonicalHostID, ctrl)
		}
	}
}

func (pb *ProxyBridge) handleAgentDataChannelDisconnected(ch *agentDataChannel) {
	ch.mu.Lock()
	if ch.disconnected {
		ch.mu.Unlock()
		return
	}
	ch.disconnected = true
	streamIDs := make([]string, 0, len(ch.tcpStreams))
	for id := range ch.tcpStreams {
		streamIDs = append(streamIDs, id)
	}
	reqIDs := make([]string, 0, len(ch.httpRequests))
	for id := range ch.httpRequests {
		reqIDs = append(reqIDs, id)
	}
	ch.tcpStreams = make(map[string]bool)
	ch.httpRequests = make(map[string]bool)
	ch.mu.Unlock()

	pb.mu.Lock()
	if set := pb.hostDataChannels[ch.hostID]; set != nil {
		delete(set, ch)
		if len(set) == 0 {
			delete(pb.hostDataChannels, ch.hostID)
		}
	}
	pb.mu.Unlock()

	for _, streamID := range streamIDs {
		state := pb.removeTCPStreamIfChannel(ch.hostID, streamID, ch)
		if state != nil && state.consumer.OnClose != nil {
			state.consumer.OnClose("Proxy data channel disconnected", "ECONNRESET")
		}
	}

	for _, reqID := range reqIDs {
		state := pb.removeHTTPRequestIfChannel(reqID, ch)
		if state != nil {
			state.finish(&proxyUpstreamError{status: http.StatusBadGateway, code: "ECONNRESET", msg: "Proxy data channel disconnected unexpectedly"})
		}
	}
}

func (pb *ProxyBridge) removeTCPStreamIfChannel(hostID, streamID string, ch *agentDataChannel) *activeTCPStreamState {
	pb.tcpMu.Lock()
	defer pb.tcpMu.Unlock()
	key := tcpStreamMapKey{hostID: hostID, streamID: streamID}
	state := pb.activeTCPStreams[key]
	if state == nil || state.dataChannel != ch {
		return nil
	}
	pb.cleanupTCPStreamLocked(hostID, streamID)
	return state
}

func (pb *ProxyBridge) removeHTTPRequestIfChannel(reqID string, ch *agentDataChannel) *activeHTTPRequestState {
	pb.httpMu.Lock()
	defer pb.httpMu.Unlock()
	state := pb.activeHTTPRequests[reqID]
	if state == nil || state.dataChannel != ch {
		return nil
	}
	pb.cleanupHTTPRequestLocked(reqID, state)
	return state
}

func (pb *ProxyBridge) getTCPStreamLocked(hostID, streamID string) *activeTCPStreamState {
	if streamID == "" {
		return nil
	}
	if direct := pb.activeTCPStreams[tcpStreamMapKey{hostID: hostID, streamID: streamID}]; direct != nil && direct.hostID == hostID {
		return direct
	}
	canonicalHostID := pb.resolveCanonicalHost(hostID)
	if canonicalHostID != hostID {
		if direct := pb.activeTCPStreams[tcpStreamMapKey{hostID: canonicalHostID, streamID: streamID}]; direct != nil {
			if direct.hostID == canonicalHostID || direct.hostID == hostID {
				return direct
			}
		}
	}
	return nil
}

func (pb *ProxyBridge) cleanupTCPStreamLocked(hostID, streamID string) {
	key := tcpStreamMapKey{hostID: hostID, streamID: streamID}
	state := pb.activeTCPStreams[key]
	if state == nil {
		return
	}
	state.closed.Store(true)
	delete(pb.activeTCPStreams, key)
	if state.dataChannel != nil {
		state.dataChannel.mu.Lock()
		delete(state.dataChannel.tcpStreams, streamID)
		state.dataChannel.mu.Unlock()
	}
	if set := pb.hostToTCPStreams[state.hostID]; set != nil {
		delete(set, streamID)
		if len(set) == 0 {
			delete(pb.hostToTCPStreams, state.hostID)
		}
	}
	if state.cliPeer != nil {
		if cliSet := pb.cliToTCPStreams[state.cliPeer]; cliSet != nil {
			delete(cliSet, streamID)
		}
	}
}

func (pb *ProxyBridge) cleanupHTTPRequestLocked(reqID string, state *activeHTTPRequestState) {
	state.closedAtomic.Store(true)
	if state.dataChannel != nil {
		state.dataChannel.mu.Lock()
		delete(state.dataChannel.httpRequests, reqID)
		state.dataChannel.mu.Unlock()
	}
	delete(pb.activeHTTPRequests, reqID)
	if set := pb.hostToHTTPRequests[state.hostID]; set != nil {
		delete(set, reqID)
		if len(set) == 0 {
			delete(pb.hostToHTTPRequests, state.hostID)
		}
	}
}

func sendChunkedProxyBinary(peer PeerConn, msgType byte, id string, payload []byte) error {
	if peer == nil {
		return io.ErrClosedPipe
	}
	chunkLimit := proxyChunkSize(peer)
	if len(payload) <= chunkLimit {
		pkt, err := protocol.EncodeBinaryPacket(msgType, id, payload)
		if err != nil {
			return err
		}
		return peer.SendBinary(context.Background(), pkt)
	}
	for offset := 0; offset < len(payload); offset += chunkLimit {
		end := offset + chunkLimit
		if end > len(payload) {
			end = len(payload)
		}
		pkt, err := protocol.EncodeBinaryPacket(msgType, id, payload[offset:end])
		if err != nil {
			return err
		}
		if err := peer.SendBinary(context.Background(), pkt); err != nil {
			return err
		}
	}
	return nil
}

func sendChunkedProxyBinaryWait(ctx context.Context, peer PeerConn, msgType byte, id string, payload []byte) error {
	if peer == nil {
		return io.ErrClosedPipe
	}
	wp, ok := peer.(WaitingPeerConn)
	if !ok {
		return sendChunkedProxyBinary(peer, msgType, id, payload)
	}
	chunkLimit := proxyChunkSize(peer)
	safeID := protocol.ClampPacketID(id)
	for offset := 0; offset < len(payload); offset += chunkLimit {
		end := offset + chunkLimit
		if end > len(payload) {
			end = len(payload)
		}
		seg := payload[offset:end]
		pb := protocol.AcquireProxyFrameBuf()
		hdrLen, err := protocol.WriteBinaryHeader(pb.Buf, msgType, safeID)
		if err != nil {
			pb.Release()
			return err
		}
		copy(pb.Buf[hdrLen:], seg)
		if err := wp.SendBinaryWaitOwned(ctx, pb.Buf[:hdrLen+len(seg)], proxyControlReserveBytes, pb.ReleaseFn()); err != nil {
			pb.Release()
			return err
		}
	}
	return nil
}

func (s *activeHTTPRequestState) scheduleFlowControlLocked() {
	if s.flowWorkerActive || s.agentPeer == nil {
		return
	}
	s.flowWorkerActive = true
	go s.runFlowControlWorker()
}

func (s *activeHTTPRequestState) runFlowControlWorker() {
	for {
		s.mu.Lock()
		if s.closed || s.ended || s.desiredPaused == s.lastSentPaused {
			s.flowWorkerActive = false
			s.mu.Unlock()
			return
		}
		targetPaused := s.desiredPaused
		s.lastSentPaused = targetPaused
		s.flowSeq++
		seq := s.flowSeq
		agentPeer := s.agentPeer
		reqID := s.reqID
		hostID := s.hostID
		s.mu.Unlock()

		if agentPeer != nil && agentPeer.IsOpen() {
			msgType := "proxy_http_resume"
			if targetPaused {
				msgType = "proxy_http_pause"
			}
			_ = agentPeer.SendControl(context.Background(), map[string]any{
				"type":  msgType,
				"reqId": reqID,
				"seq":   seq,
			}, hostID)
		}
	}
}

func (s *activeHTTPRequestState) pushChunk(payload []byte) error {
	return s.pushChunkInternal(payload, true)
}

func (s *activeHTTPRequestState) pushChunkOwned(payload []byte) error {
	return s.pushChunkInternal(payload, false)
}

func (s *activeHTTPRequestState) pushChunkInternal(payload []byte, copyData bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended || s.closed {
		return nil
	}
	if s.bufferedBytes+len(payload) > httpDownstreamMaxBufferedBytes {
		return &proxyUpstreamError{
			status: http.StatusBadGateway,
			code:   "ENOBUFS",
			msg:    "HTTP proxy downstream buffer overflow",
		}
	}
	data := payload
	if copyData {
		cp := make([]byte, len(payload))
		copy(cp, payload)
		data = cp
	}
	s.chunks = append(s.chunks, data)
	s.bufferedBytes += len(data)
	if s.bufferedBytes >= httpDownstreamPauseBytes && !s.downstreamPaused {
		s.downstreamPaused = true
		s.desiredPaused = true
		s.scheduleFlowControlLocked()
	}
	s.cond.Broadcast()
	return nil
}

func (s *activeHTTPRequestState) finish(err error) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	s.endErr = err
	headersReceived := s.headersReceived
	uploadCancel := s.uploadCancel
	s.uploadCancel = nil
	s.cond.Broadcast()
	s.mu.Unlock()
	if uploadCancel != nil {
		uploadCancel()
	}

	if err != nil {
		if !headersReceived {
			select {
			case s.headersErr <- err:
			default:
			}
		}
	} else {
		select {
		case <-s.headersCh:
		default:
			close(s.headersCh)
		}
	}
}

func (s *activeHTTPRequestState) closeReader() {
	s.closedAtomic.Store(true)
	s.mu.Lock()
	s.closed = true
	s.ended = true
	s.chunks = nil
	s.bufferedBytes = 0
	uploadCancel := s.uploadCancel
	s.uploadCancel = nil
	s.cond.Broadcast()
	s.mu.Unlock()
	if uploadCancel != nil {
		uploadCancel()
	}
}

func (s *activeHTTPRequestState) nextChunk() (chunk []byte, more bool, done bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.chunks) == 0 && !s.ended && !s.closed {
		s.cond.Wait()
	}
	if len(s.chunks) > 0 {
		chunk = s.chunks[0]
		s.chunks[0] = nil
		s.chunks = s.chunks[1:]
		if len(s.chunks) == 0 {
			s.chunks = nil
		}
		more = len(s.chunks) > 0
		s.bufferedBytes -= len(chunk)
		if s.bufferedBytes < 0 {
			s.bufferedBytes = 0
		}
		if s.downstreamPaused && s.bufferedBytes < httpDownstreamResumeBytes && !s.closed {
			s.downstreamPaused = false
			s.desiredPaused = false
			s.scheduleFlowControlLocked()
		}
		return chunk, more, false, nil
	}
	if s.endErr != nil {
		return nil, false, true, s.endErr
	}
	return nil, false, true, nil
}

func (pb *ProxyBridge) OpenLocalTCPStream(hostID, targetHost string, targetPort int, consumer TCPStreamConsumer) (*LocalTCPStreamHandle, int, error) {
	trimmedHost := strings.TrimSpace(targetHost)
	if trimmedHost == "" || targetPort < 1 || targetPort > 65535 {
		return nil, http.StatusBadRequest, errors.New("Invalid target host or port")
	}

	canonicalHostID := pb.hm.ResolveCanonicalHostID(hostID)
	host := pb.hm.GetHost(canonicalHostID)
	agentPeer := pb.hm.GetAgentPeer(canonicalHostID)
	if canonicalHostID == "" || host == nil {
		return nil, http.StatusNotFound, fmt.Errorf("Host '%s' not found", hostID)
	}
	if host.Status != "online" || agentPeer == nil || !agentPeer.IsOpen() {
		return nil, http.StatusBadGateway, fmt.Errorf("Agent '%s' is offline", hostID)
	}

	pb.mu.Lock()
	dataChannel := pb.selectAgentChannelLocked(canonicalHostID)
	pb.mu.Unlock()
	targetAgent := agentPeer
	if dataChannel != nil {
		targetAgent = dataChannel.peer
	}

	streamID := newRandomProxyID("lpx")
	key := tcpStreamMapKey{hostID: canonicalHostID, streamID: streamID}
	streamState := &activeTCPStreamState{
		streamID: streamID,
		hostID:   canonicalHostID,
		consumer: consumer,
	}

	pb.tcpMu.Lock()
	for pb.activeTCPStreams[key] != nil {
		streamID = newRandomProxyID("lpx")
		key = tcpStreamMapKey{hostID: canonicalHostID, streamID: streamID}
	}
	streamState.streamID = streamID
	if dataChannel != nil {
		dataChannel.mu.Lock()
		if dataChannel.disconnected {
			dataChannel.mu.Unlock()
			dataChannel = nil
			targetAgent = agentPeer
		} else {
			dataChannel.tcpStreams[streamID] = true
			dataChannel.mu.Unlock()
		}
	}
	streamState.agentPeer = targetAgent
	streamState.dataChannel = dataChannel
	pb.activeTCPStreams[key] = streamState
	if pb.hostToTCPStreams[canonicalHostID] == nil {
		pb.hostToTCPStreams[canonicalHostID] = make(map[string]bool)
	}
	pb.hostToTCPStreams[canonicalHostID][streamID] = true
	pb.tcpMu.Unlock()

	err := targetAgent.SendControl(context.Background(), map[string]any{
		"type":     "proxy_tcp_connect",
		"streamId": streamID,
		"host":     trimmedHost,
		"port":     targetPort,
	}, canonicalHostID)
	if err != nil {
		pb.tcpMu.Lock()
		pb.cleanupTCPStreamLocked(canonicalHostID, streamID)
		pb.tcpMu.Unlock()
		return nil, http.StatusBadGateway, fmt.Errorf("Failed to dispatch proxy connect to agent '%s'", hostID)
	}

	var closeOnce sync.Once
	var closed atomic.Bool

	writeWithStatus := func(chunk []byte) (accepted bool, highWater bool) {
		if closed.Load() || streamState.closed.Load() || !targetAgent.IsOpen() {
			return false, false
		}
		if len(chunk) > 0 {
			if err := sendChunkedProxyBinary(targetAgent, protocol.MsgProxyTCPData, streamID, chunk); err != nil {
				return false, false
			}
		}
		return true, targetAgent.BufferedAmount() >= proxyHighWaterMarkBytes
	}

	handle := &LocalTCPStreamHandle{
		StreamID: streamID,
		Write: func(chunk []byte) bool {
			accepted, highWater := writeWithStatus(chunk)
			return accepted && !highWater
		},
		WriteStatus: writeWithStatus,
		WriteWait: func(ctx context.Context, chunk []byte) bool {
			if closed.Load() || streamState.closed.Load() || !targetAgent.IsOpen() || (ctx != nil && ctx.Err() != nil) {
				return false
			}
			if len(chunk) > 0 {
				if err := sendChunkedProxyBinaryWait(ctx, targetAgent, protocol.MsgProxyTCPData, streamID, chunk); err != nil {
					return false
				}
			}
			return true
		},
		IsOpen: func() bool {
			return !closed.Load() && !streamState.closed.Load() && targetAgent.IsOpen()
		},
		GetBufferedAmount: func() int64 {
			return targetAgent.BufferedAmount()
		},
		Close: func() {
			closeOnce.Do(func() {
				closed.Store(true)
				streamState.closed.Store(true)

				pb.tcpMu.Lock()
				stillActive := pb.activeTCPStreams[key] != nil
				pb.cleanupTCPStreamLocked(canonicalHostID, streamID)
				pb.tcpMu.Unlock()

				if stillActive && targetAgent.IsOpen() {
					_ = targetAgent.SendControl(context.Background(), map[string]any{
						"type":     "proxy_tcp_close",
						"streamId": streamID,
					}, canonicalHostID)
				}
			})
		},
	}
	return handle, 0, nil
}

func (pb *ProxyBridge) HandleHTTPProxyRequest(w http.ResponseWriter, r *http.Request, opts HTTPProxyOpts) {
	canonicalHostID := pb.hm.ResolveCanonicalHostID(opts.HostID)
	host := pb.hm.GetHost(canonicalHostID)
	agentPeer := pb.hm.GetAgentPeer(canonicalHostID)

	if canonicalHostID == "" || host == nil {
		writeProxyJSON(w, http.StatusNotFound, map[string]any{"error": fmt.Sprintf("Host '%s' not found", opts.HostID)})
		return
	}
	if host.Status != "online" || agentPeer == nil || !agentPeer.IsOpen() {
		writeProxyJSON(w, http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("Agent '%s' is offline", opts.HostID)})
		return
	}

	parsedURL, err := url.Parse(opts.TargetURL)
	if err != nil || parsedURL.Host == "" {
		msg := "missing host"
		if err != nil {
			msg = err.Error()
		}
		writeProxyJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("Invalid target URL: %s", msg)})
		return
	}

	reqID := newRandomProxyID("hpx")

	pb.mu.Lock()
	hubSecret := opts.HubSecretKey
	if hubSecret == "" {
		hubSecret = pb.hubSecretKey
	}
	pb.mu.Unlock()

	outboundHeaders := make(map[string]string)
	for key, vals := range r.Header {
		lower := strings.ToLower(key)
		if hopByHopHeaders[lower] {
			continue
		}
		if lower == "x-admin-key" || strings.HasPrefix(lower, "x-gt-") {
			continue
		}
		if lower == "authorization" && hubSecret != "" && len(vals) > 0 {
			authVal := strings.TrimSpace(vals[0])
			if len(authVal) >= 7 && strings.EqualFold(authVal[:7], "bearer ") {
				tok := strings.TrimSpace(authVal[7:])
				if security.SafeCompareSecret(tok, hubSecret) {
					continue
				}
			}
		}
		if lower == "cookie" {
			sanitized := StripProxySessionCookie(strings.Join(vals, "; "))
			if sanitized != "" {
				outboundHeaders["cookie"] = sanitized
			}
			continue
		}
		if len(vals) > 0 {
			outboundHeaders[lower] = strings.Join(vals, ", ")
		}
	}
	outboundHeaders["host"] = parsedURL.Host

	pb.mu.Lock()
	dataChannel := pb.selectAgentChannelLocked(canonicalHostID)
	pb.mu.Unlock()
	targetAgent := agentPeer
	if dataChannel != nil {
		targetAgent = dataChannel.peer
	}

	state := &activeHTTPRequestState{
		reqID:       reqID,
		hostID:      canonicalHostID,
		headersCh:   make(chan struct{}),
		headersErr:  make(chan error, 1),
		respHeaders: make(http.Header),
	}
	state.cond = sync.NewCond(&state.mu)

	pb.httpMu.Lock()
	if dataChannel != nil {
		dataChannel.mu.Lock()
		if dataChannel.disconnected {
			dataChannel.mu.Unlock()
			dataChannel = nil
			targetAgent = agentPeer
		} else {
			dataChannel.httpRequests[reqID] = true
			dataChannel.mu.Unlock()
		}
	}
	state.agentPeer = targetAgent
	state.dataChannel = dataChannel
	pb.activeHTTPRequests[reqID] = state
	if pb.hostToHTTPRequests[canonicalHostID] == nil {
		pb.hostToHTTPRequests[canonicalHostID] = make(map[string]bool)
	}
	pb.hostToHTTPRequests[canonicalHostID][reqID] = true
	pb.httpMu.Unlock()

	defer func() {
		state.closeReader()
		pb.httpMu.Lock()
		pb.cleanupHTTPRequestLocked(reqID, state)
		pb.httpMu.Unlock()
	}()

	method := strings.ToUpper(r.Method)
	if method == "" {
		method = http.MethodGet
	}
	isBodyless := method == http.MethodGet || method == http.MethodHead ||
		(r.ContentLength == 0 && len(r.TransferEncoding) == 0)

	startPayload := map[string]any{
		"type":    "proxy_http_start",
		"reqId":   reqID,
		"method":  method,
		"url":     opts.TargetURL,
		"headers": outboundHeaders,
		"bodyEnd": isBodyless,
	}
	if opts.TimeoutMs > 0 {
		startPayload["timeoutMs"] = opts.TimeoutMs
	}
	if opts.Insecure {
		startPayload["insecure"] = true
	}

	if err := targetAgent.SendControl(r.Context(), startPayload, canonicalHostID); err != nil {
		writeProxyJSON(w, http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("Failed to dispatch proxy request to agent: %s", err.Error())})
		return
	}

	var abortOnce sync.Once
	sendAbort := func() {
		abortOnce.Do(func() {
			if targetAgent.IsOpen() {
				_ = targetAgent.SendControl(context.Background(), map[string]any{
					"type":  "proxy_http_abort",
					"reqId": reqID,
				}, canonicalHostID)
			}
		})
	}

	// Stream request body if present
	if !isBodyless && r.Body != nil {
		uploadCtx, cancelUpload := context.WithCancel(r.Context())
		state.mu.Lock()
		if state.closed || state.ended {
			state.mu.Unlock()
			cancelUpload()
		} else {
			state.uploadCancel = cancelUpload
			state.mu.Unlock()
			defer cancelUpload()
			go func() {
				chunkLimit := proxyChunkSize(targetAgent)
				wp, hasWait := targetAgent.(WaitingPeerConn)
				safeReqID := protocol.ClampPacketID(reqID)
				hdrLen := 2 + len(safeReqID)
				var fallbackBuf []byte
				if !hasWait {
					fallbackBuf = make([]byte, chunkLimit)
				}
				for {
					var n int
					var readErr error
					if hasWait {
						pbBuf := protocol.AcquireProxyFrameBuf()
						n, readErr = r.Body.Read(pbBuf.Buf[hdrLen : hdrLen+chunkLimit])
						if n > 0 {
							if state.closedAtomic.Load() || !targetAgent.IsOpen() || uploadCtx.Err() != nil {
								pbBuf.Release()
								return
							}
							if _, hErr := protocol.WriteBinaryHeader(pbBuf.Buf, protocol.MsgProxyHTTPReqBody, safeReqID); hErr != nil {
								pbBuf.Release()
								return
							}
							if err := wp.SendBinaryWaitOwned(uploadCtx, pbBuf.Buf[:hdrLen+n], proxyControlReserveBytes, pbBuf.ReleaseFn()); err != nil {
								pbBuf.Release()
								return
							}
						} else {
							pbBuf.Release()
						}
					} else {
						n, readErr = r.Body.Read(fallbackBuf)
						if n > 0 {
							for targetAgent.BufferedAmount() > proxyHighWaterMarkBytes {
								if state.closedAtomic.Load() || !targetAgent.IsOpen() || uploadCtx.Err() != nil {
									return
								}
								time.Sleep(5 * time.Millisecond)
							}
							if state.closedAtomic.Load() {
								return
							}
							if err := sendChunkedProxyBinary(targetAgent, protocol.MsgProxyHTTPReqBody, reqID, fallbackBuf[:n]); err != nil {
								return
							}
						}
					}
					if readErr != nil {
						if errors.Is(readErr, io.EOF) {
							if !state.closedAtomic.Load() && targetAgent.IsOpen() {
								_ = targetAgent.SendControl(context.Background(), map[string]any{
									"type":  "proxy_http_req_end",
									"reqId": reqID,
								}, canonicalHostID)
							}
						}
						return
					}
				}
			}()
		}
	}

	// Wait for response headers, timeout, or request cancellation
	headerTimeout := time.Duration(opts.TimeoutMs) * time.Millisecond
	if headerTimeout <= 0 {
		headerTimeout = 60 * time.Second
	}
	headerTimer := time.NewTimer(headerTimeout)
	defer headerTimer.Stop()

	select {
	case <-r.Context().Done():
		sendAbort()
		return
	case <-headerTimer.C:
		sendAbort()
		writeProxyJSON(w, http.StatusGatewayTimeout, map[string]any{
			"error": fmt.Sprintf("Proxy upstream header timeout after %dms", headerTimeout.Milliseconds()),
			"code":  "ETIMEDOUT",
		})
		return
	case err := <-state.headersErr:
		state.mu.Lock()
		received := state.headersReceived
		state.mu.Unlock()
		if !received {
			status := http.StatusBadGateway
			code := ""
			var pe *proxyUpstreamError
			if errors.As(err, &pe) {
				status = pe.status
				code = pe.code
			}
			resp := map[string]any{"error": err.Error()}
			if code != "" {
				resp["code"] = code
			}
			writeProxyJSON(w, status, resp)
			return
		}
	case <-state.headersCh:
	}

	state.mu.Lock()
	for k, vals := range state.respHeaders {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	statusCode := state.statusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	state.mu.Unlock()

	w.WriteHeader(statusCode)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	stopCancel := context.AfterFunc(r.Context(), func() {
		state.closeReader()
		sendAbort()
	})
	defer stopCancel()

	const maxUnflushedBytes = 256 * 1024
	unflushed := 0
	for {
		chunk, more, done, chunkErr := state.nextChunk()
		if len(chunk) > 0 {
			if _, wErr := w.Write(chunk); wErr != nil {
				sendAbort()
				return
			}
			unflushed += len(chunk)
			if flusher != nil && (!more || unflushed >= maxUnflushedBytes) {
				flusher.Flush()
				unflushed = 0
			}
		}
		if chunkErr != nil {
			sendAbort()
			panic(http.ErrAbortHandler)
		}
		if done {
			if flusher != nil && unflushed > 0 {
				flusher.Flush()
			}
			return
		}
	}
}

type proxyUpstreamError struct {
	status int
	code   string
	msg    string
}

func (e *proxyUpstreamError) Error() string { return e.msg }

func writeProxyJSON(w http.ResponseWriter, status int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (pb *ProxyBridge) HandleAgentBinaryFrame(hostID string, pkt protocol.BinaryPacket) bool {
	var canonicalHostID string
	matchesHost := func(entryHostID string) bool {
		if entryHostID == hostID {
			return true
		}
		if canonicalHostID == "" {
			canonicalHostID = pb.resolveCanonicalHost(hostID)
		}
		return entryHostID == canonicalHostID
	}

	switch pkt.MsgType {
	case protocol.MsgProxyHTTPResBody:
		pb.httpMu.RLock()
		state := pb.activeHTTPRequests[pkt.ID]
		pb.httpMu.RUnlock()
		if state != nil && matchesHost(state.hostID) && len(pkt.Payload) > 0 {
			var pushErr error
			if len(pkt.Raw) > 0 {
				pushErr = state.pushChunkOwned(pkt.Payload)
			} else {
				pushErr = state.pushChunk(pkt.Payload)
			}
			if pushErr != nil {
				pb.httpMu.Lock()
				if pb.activeHTTPRequests[pkt.ID] == state {
					pb.cleanupHTTPRequestLocked(pkt.ID, state)
				}
				pb.httpMu.Unlock()
				state.finish(pushErr)
				if state.agentPeer != nil && state.agentPeer.IsOpen() {
					_ = state.agentPeer.SendControl(context.Background(), map[string]any{
						"type":  "proxy_http_abort",
						"reqId": state.reqID,
					}, state.hostID)
				}
			}
		}
		return true

	case protocol.MsgProxyTCPData:
		pb.tcpMu.RLock()
		state := pb.activeTCPStreams[tcpStreamMapKey{hostID: hostID, streamID: pkt.ID}]
		if state == nil {
			if canonicalHostID == "" {
				canonicalHostID = pb.resolveCanonicalHost(hostID)
			}
			if canonicalHostID != hostID {
				state = pb.activeTCPStreams[tcpStreamMapKey{hostID: canonicalHostID, streamID: pkt.ID}]
			}
		}
		var consumer TCPStreamConsumer
		if state != nil && matchesHost(state.hostID) {
			consumer = state.consumer
		}
		pb.tcpMu.RUnlock()
		if consumer.OnRawFrame != nil && len(pkt.Raw) > 0 {
			consumer.OnRawFrame(pkt.Raw, len(pkt.Payload))
		} else if consumer.OnData != nil {
			consumer.OnData(pkt.Payload)
		}
		return true

	case protocol.MsgProxyHTTPReqBody:
		return true
	}
	return false
}

func (pb *ProxyBridge) HandleAgentControlMessage(hostID string, msg map[string]any) bool {
	if msg == nil {
		return false
	}
	typ, _ := msg["type"].(string)
	if typ == "" {
		return false
	}
	var canonicalHostID string
	resolveCanon := func() string {
		if canonicalHostID == "" {
			canonicalHostID = pb.resolveCanonicalHost(hostID)
		}
		return canonicalHostID
	}
	matchesHost := func(entryHostID string) bool {
		if entryHostID == hostID {
			return true
		}
		return entryHostID == resolveCanon()
	}

	switch typ {
	case "proxy_http_headers":
		reqID, _ := msg["reqId"].(string)
		pb.httpMu.RLock()
		state := pb.activeHTTPRequests[reqID]
		pb.httpMu.RUnlock()
		if state != nil && matchesHost(state.hostID) {
			state.mu.Lock()
			if rawHeaders, ok := msg["headers"].(map[string]any); ok {
				for k, v := range rawHeaders {
					lower := strings.ToLower(k)
					if hopByHopHeaders[lower] || v == nil {
						continue
					}
					switch val := v.(type) {
					case string:
						state.respHeaders.Add(k, val)
					case []any:
						for _, item := range val {
							state.respHeaders.Add(k, fmt.Sprintf("%v", item))
						}
					case []string:
						for _, item := range val {
							state.respHeaders.Add(k, item)
						}
					default:
						state.respHeaders.Add(k, fmt.Sprintf("%v", val))
					}
				}
			}
			if sc := toIntAny(msg["statusCode"]); sc > 0 {
				state.statusCode = sc
			} else {
				state.statusCode = http.StatusOK
			}
			if sm, ok := msg["statusMessage"].(string); ok {
				state.statusMsg = sm
			}
			state.headersReceived = true
			select {
			case <-state.headersCh:
			default:
				close(state.headersCh)
			}
			state.mu.Unlock()
		}
		return true

	case "proxy_http_end":
		reqID, _ := msg["reqId"].(string)
		pb.httpMu.Lock()
		state := pb.activeHTTPRequests[reqID]
		if state != nil && matchesHost(state.hostID) {
			pb.cleanupHTTPRequestLocked(reqID, state)
		} else {
			state = nil
		}
		pb.httpMu.Unlock()
		if state != nil {
			errText, _ := msg["error"].(string)
			code, _ := msg["code"].(string)
			if errText != "" {
				status := http.StatusBadGateway
				if code == "ETIMEDOUT" {
					status = http.StatusGatewayTimeout
				} else if code == "EACCES" {
					status = http.StatusForbidden
				}
				state.finish(&proxyUpstreamError{status: status, code: code, msg: errText})
			} else {
				state.finish(nil)
			}
		}
		return true

	case "proxy_tcp_connected":
		streamID, _ := msg["streamId"].(string)
		pb.tcpMu.RLock()
		state := pb.getTCPStreamLocked(hostID, streamID)
		var onConn func()
		if state != nil && matchesHost(state.hostID) {
			onConn = state.consumer.OnConnected
		}
		pb.tcpMu.RUnlock()
		if onConn != nil {
			onConn()
		}
		return true

	case "proxy_tcp_close":
		streamID, _ := msg["streamId"].(string)
		pb.tcpMu.Lock()
		state := pb.getTCPStreamLocked(hostID, streamID)
		var onClose func(string, string)
		if state != nil && matchesHost(state.hostID) {
			onClose = state.consumer.OnClose
			pb.cleanupTCPStreamLocked(state.hostID, streamID)
		}
		pb.tcpMu.Unlock()
		if onClose != nil {
			errText, _ := msg["error"].(string)
			code, _ := msg["code"].(string)
			onClose(errText, code)
		}
		return true

	case "proxy_list_ports_res":
		reqID, _ := msg["reqId"].(string)
		pb.mu.Lock()
		pending, ok := pb.pendingPortListRPCs[reqID]
		if ok && matchesHost(pending.hostID) {
			delete(pb.pendingPortListRPCs, reqID)
		} else {
			ok = false
		}
		pb.mu.Unlock()
		if ok {
			success := true
			if b, has := msg["success"].(bool); has {
				success = b
			}
			if success {
				ports := decodePortList(msg["ports"])
				pending.ch <- portListRPCResult{success: true, status: http.StatusOK, ports: ports}
			} else {
				errMsg, _ := msg["error"].(string)
				status := http.StatusInternalServerError
				if strings.Contains(strings.ToLower(errMsg), "disabled") {
					status = http.StatusForbidden
				}
				if errMsg == "" {
					errMsg = "Failed to list ports"
				}
				pending.ch <- portListRPCResult{success: false, status: status, errMsg: errMsg}
			}
		}
		return true

	case "proxy_net_ping_res":
		reqID, _ := msg["reqId"].(string)
		pb.mu.Lock()
		pending, ok := pb.pendingPingRPCs[reqID]
		if ok && matchesHost(pending.hostID) {
			delete(pb.pendingPingRPCs, reqID)
		} else {
			ok = false
		}
		pb.mu.Unlock()
		if ok {
			rtt := time.Since(pending.startAt).Milliseconds()
			ts := int64(toIntAny(msg["agentTimestamp"]))
			if f, isF := msg["agentTimestamp"].(float64); isF {
				ts = int64(f)
			}
			pending.ch <- pingRPCResult{
				success:        true,
				status:         http.StatusOK,
				hubAgentRttMs:  rtt,
				agentTimestamp: ts,
			}
		}
		return true

	case "proxy_net_probe_res":
		reqID, _ := msg["reqId"].(string)
		pb.mu.Lock()
		pending, ok := pb.pendingProbeRPCs[reqID]
		if ok && matchesHost(pending.hostID) {
			delete(pb.pendingProbeRPCs, reqID)
		} else {
			ok = false
		}
		pb.mu.Unlock()
		if ok {
			success := true
			if b, has := msg["success"].(bool); has {
				success = b
			}
			if success {
				results := decodeProbeResults(msg["results"])
				pending.ch <- probeRPCResult{success: true, status: http.StatusOK, results: results}
			} else {
				errMsg, _ := msg["error"].(string)
				status := http.StatusInternalServerError
				if strings.Contains(strings.ToLower(errMsg), "disabled") {
					status = http.StatusForbidden
				}
				if errMsg == "" {
					errMsg = "Failed to probe targets"
				}
				pending.ch <- probeRPCResult{success: false, status: status, errMsg: errMsg}
			}
		}
		return true
	}

	return false
}

func decodePortList(raw any) []agent.ListeningPortInfo {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var ports []agent.ListeningPortInfo
	_ = json.Unmarshal(b, &ports)
	return ports
}

func decodeProbeResults(raw any) []agent.TargetProbeResult {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var results []agent.TargetProbeResult
	_ = json.Unmarshal(b, &results)
	return results
}

func (pb *ProxyBridge) HandleCLIConnection(ctx context.Context, conn PeerConn, r *http.Request) {
	if conn == nil || r == nil {
		return
	}
	q := r.URL.Query()
	rawHostID := strings.TrimSpace(q.Get("hostId"))
	if rawHostID == "" {
		rawHostID = strings.TrimSpace(q.Get("id"))
	}

	canonicalHostID := pb.hm.ResolveCanonicalHostID(rawHostID)
	host := pb.hm.GetHost(canonicalHostID)
	initialAgent := pb.hm.GetAgentPeer(canonicalHostID)

	if canonicalHostID == "" || host == nil || host.Status != "online" || initialAgent == nil || !initialAgent.IsOpen() {
		id := canonicalHostID
		if id == "" {
			id = rawHostID
		}
		_ = conn.SendControl(context.Background(), map[string]any{
			"type":     "proxy_tcp_close",
			"streamId": "",
			"error":    "Host is offline or unavailable",
			"code":     "EHOSTUNREACH",
		}, id)
		_ = conn.Close(websocket.StatusPolicyViolation, "Host is offline or unavailable")
		return
	}

	pb.tcpMu.Lock()
	if pb.cliToTCPStreams[conn] == nil {
		pb.cliToTCPStreams[conn] = make(map[string]string)
	}
	pb.tcpMu.Unlock()

	if chunkLimit := proxyChunkSize(conn); chunkLimit > protocol.DefaultProxyChunkBytes {
		_ = conn.SendControl(ctx, map[string]any{
			"type":            "registered",
			"hostId":          canonicalHostID,
			"protocolVersion": protocol.ProtocolVersion,
			"capabilities": map[string]any{
				"maxProxyChunk": chunkLimit,
			},
		}, canonicalHostID)
	}

	defer func() {
		pb.tcpMu.Lock()
		streams := pb.cliToTCPStreams[conn]
		delete(pb.cliToTCPStreams, conn)
		type closeTarget struct {
			streamID string
			agent    PeerConn
		}
		var targets []closeTarget
		for streamID, hID := range streams {
			state := pb.getTCPStreamLocked(hID, streamID)
			var agentPeer PeerConn
			if state != nil {
				agentPeer = state.agentPeer
			} else {
				agentPeer = pb.hm.GetAgentPeer(hID)
			}
			pb.cleanupTCPStreamLocked(hID, streamID)
			if agentPeer != nil && agentPeer.IsOpen() {
				targets = append(targets, closeTarget{streamID: streamID, agent: agentPeer})
			}
		}
		pb.tcpMu.Unlock()

		for _, t := range targets {
			_ = t.agent.SendControl(context.Background(), map[string]any{
				"type":     "proxy_tcp_close",
				"streamId": t.streamID,
			}, canonicalHostID)
		}
	}()

	reader, ok := conn.(interface {
		ReadMessage(context.Context) (bool, []byte, error)
	})
	if !ok {
		<-ctx.Done()
		return
	}

	for {
		isBinary, data, err := reader.ReadMessage(ctx)
		if err != nil {
			return
		}
		pb.handleCLIMessage(conn, canonicalHostID, isBinary, data)
	}
}

func (pb *ProxyBridge) evictCongestedCLIStream(cliPeer PeerConn, incomingStreamID string) bool {
	if cliPeer == nil {
		return false
	}
	nowMs := time.Now().UnixMilli()
	pb.tcpMu.Lock()
	cliSet := pb.cliToTCPStreams[cliPeer]
	if len(cliSet) <= 1 {
		pb.tcpMu.Unlock()
		return false
	}
	var victim *activeTCPStreamState
	var victimRecent int64 = -1
	var victimTotal int64 = -1
	for sID, hID := range cliSet {
		st := pb.activeTCPStreams[tcpStreamMapKey{hostID: hID, streamID: sID}]
		if st == nil {
			continue
		}
		rec, tot := st.recentDownstream(nowMs)
		if victim == nil || rec > victimRecent || (rec == victimRecent && (tot > victimTotal || (tot == victimTotal && sID < victim.streamID))) {
			victim = st
			victimRecent = rec
			victimTotal = tot
		}
	}
	if victim == nil {
		pb.tcpMu.Unlock()
		return false
	}
	pb.cleanupTCPStreamLocked(victim.hostID, victim.streamID)
	victimID := victim.streamID
	victimHost := victim.hostID
	victimAgent := victim.agentPeer
	pb.tcpMu.Unlock()

	const msg = "Stream closed due to CLI downstream congestion"
	if victimAgent != nil && victimAgent.IsOpen() {
		_ = victimAgent.SendControl(context.Background(), map[string]any{
			"type":     "proxy_tcp_close",
			"streamId": victimID,
			"error":    msg,
			"code":     "ENOBUFS",
		}, victimHost)
	}
	if cliPeer.IsOpen() {
		_ = cliPeer.SendControl(context.Background(), map[string]any{
			"type":     "proxy_tcp_close",
			"streamId": victimID,
			"error":    msg,
			"code":     "ENOBUFS",
		}, victimHost)
	}
	return victimID == incomingStreamID
}

func (pb *ProxyBridge) handleCLIMessage(cliPeer PeerConn, canonicalHostID string, isBinary bool, data []byte) {
	var control map[string]any

	if isBinary && len(data) > 0 {
		firstByte := data[0]
		if firstByte == protocol.MsgControlJSON {
			if ctrl, ok := protocol.DecodeControlJSONPacket(data); ok {
				control = ctrl
			}
		} else if firstByte == protocol.MsgProxyTCPData {
			pkt, ok := protocol.DecodeBinaryPacket(data)
			if !ok {
				return
			}
			pb.tcpMu.RLock()
			state := pb.getTCPStreamLocked(canonicalHostID, pkt.ID)
			var targetAgent PeerConn
			if state != nil && state.cliPeer == cliPeer && state.hostID == canonicalHostID {
				targetAgent = state.agentPeer
			}
			pb.tcpMu.RUnlock()
			if targetAgent != nil && targetAgent.IsOpen() {
				if len(pkt.Payload) <= proxyChunkSize(targetAgent) {
					if wp, ok := targetAgent.(WaitingPeerConn); ok {
						_ = wp.SendBinaryOwned(context.Background(), data, nil)
					} else {
						_ = targetAgent.SendBinary(context.Background(), data)
					}
				} else {
					_ = sendChunkedProxyBinary(targetAgent, protocol.MsgProxyTCPData, pkt.ID, pkt.Payload)
				}
			}
			return
		} else {
			return
		}
	} else if !isBinary {
		msgStr := string(data)
		if strings.HasPrefix(msgStr, protocol.WSPrefixJSON) {
			if err := json.Unmarshal([]byte(msgStr[len(protocol.WSPrefixJSON):]), &control); err != nil {
				return
			}
		}
	}

	if control == nil {
		return
	}
	typ, _ := control["type"].(string)
	if typ == "" {
		return
	}

	if typ == "ping" {
		_ = cliPeer.SendControl(context.Background(), map[string]any{"type": "pong"}, canonicalHostID)
		return
	}

	switch typ {
	case "proxy_tcp_connect":
		streamID, _ := control["streamId"].(string)
		targetHost, _ := control["host"].(string)
		if strings.TrimSpace(targetHost) == "" {
			targetHost = "127.0.0.1"
		}
		port := toIntAny(control["port"])
		if streamID == "" || strings.ContainsRune(streamID, 0) || len(streamID) > 255 || port < 1 || port > 65535 || strings.TrimSpace(targetHost) == "" {
			_ = cliPeer.SendControl(context.Background(), map[string]any{
				"type":     "proxy_tcp_close",
				"streamId": streamID,
				"error":    "Invalid proxy_tcp_connect parameters",
				"code":     "EINVAL",
			}, canonicalHostID)
			return
		}

		currentAgent := pb.hm.GetAgentPeer(canonicalHostID)
		if currentAgent == nil || !currentAgent.IsOpen() {
			_ = cliPeer.SendControl(context.Background(), map[string]any{
				"type":     "proxy_tcp_close",
				"streamId": streamID,
				"error":    "Agent is offline or unavailable",
				"code":     "EHOSTUNREACH",
			}, canonicalHostID)
			return
		}

		streamKey := tcpStreamMapKey{hostID: canonicalHostID, streamID: streamID}
		pb.mu.Lock()
		dataChannel := pb.selectAgentChannelLocked(canonicalHostID)
		pb.mu.Unlock()
		targetAgent := currentAgent
		if dataChannel != nil {
			targetAgent = dataChannel.peer
		}

		streamState := &activeTCPStreamState{
			streamID: streamID,
			hostID:   canonicalHostID,
			cliPeer:  cliPeer,
		}
		streamState.consumer = TCPStreamConsumer{
			OnConnected: func() {
				if cliPeer.IsOpen() {
					_ = cliPeer.SendControl(context.Background(), map[string]any{
						"type":     "proxy_tcp_connected",
						"streamId": streamID,
					}, canonicalHostID)
				}
			},
			OnData: func(payload []byte) {
				if !cliPeer.IsOpen() {
					return
				}
				if cliPeer.BufferedAmount() >= cliStreamCongestionHighWaterBytes {
					if pb.evictCongestedCLIStream(cliPeer, streamID) {
						return
					}
				}
				streamState.recordDownstream(int64(len(payload)), time.Now().UnixMilli())
				_ = sendChunkedProxyBinary(cliPeer, protocol.MsgProxyTCPData, streamID, payload)
			},
			OnRawFrame: func(raw []byte, payloadLen int) {
				if !cliPeer.IsOpen() {
					return
				}
				if cliPeer.BufferedAmount() >= cliStreamCongestionHighWaterBytes {
					if pb.evictCongestedCLIStream(cliPeer, streamID) {
						return
					}
				}
				streamState.recordDownstream(int64(payloadLen), time.Now().UnixMilli())
				if payloadLen <= proxyChunkSize(cliPeer) {
					if wp, ok := cliPeer.(WaitingPeerConn); ok {
						_ = wp.SendBinaryOwned(context.Background(), raw, nil)
					} else {
						_ = cliPeer.SendBinary(context.Background(), raw)
					}
					return
				}
				if pkt, ok := protocol.DecodeBinaryPacket(raw); ok {
					_ = sendChunkedProxyBinary(cliPeer, protocol.MsgProxyTCPData, streamID, pkt.Payload)
				}
			},
			OnClose: func(errMsg, code string) {
				if cliPeer.IsOpen() {
					p := map[string]any{
						"type":     "proxy_tcp_close",
						"streamId": streamID,
					}
					if errMsg != "" {
						p["error"] = errMsg
					}
					if code != "" {
						p["code"] = code
					}
					_ = cliPeer.SendControl(context.Background(), p, canonicalHostID)
				}
			},
		}

		pb.tcpMu.Lock()
		if pb.activeTCPStreams[streamKey] != nil {
			pb.tcpMu.Unlock()
			_ = cliPeer.SendControl(context.Background(), map[string]any{
				"type":     "proxy_tcp_close",
				"streamId": streamID,
				"error":    "Duplicate streamId already active",
				"code":     "EEXIST",
			}, canonicalHostID)
			return
		}
		if dataChannel != nil {
			dataChannel.mu.Lock()
			if dataChannel.disconnected {
				dataChannel.mu.Unlock()
				dataChannel = nil
				targetAgent = currentAgent
			} else {
				dataChannel.tcpStreams[streamID] = true
				dataChannel.mu.Unlock()
			}
		}
		streamState.agentPeer = targetAgent
		streamState.dataChannel = dataChannel
		pb.activeTCPStreams[streamKey] = streamState
		if pb.hostToTCPStreams[canonicalHostID] == nil {
			pb.hostToTCPStreams[canonicalHostID] = make(map[string]bool)
		}
		pb.hostToTCPStreams[canonicalHostID][streamID] = true
		if pb.cliToTCPStreams[cliPeer] == nil {
			pb.cliToTCPStreams[cliPeer] = make(map[string]string)
		}
		pb.cliToTCPStreams[cliPeer][streamID] = canonicalHostID
		pb.tcpMu.Unlock()

		if err := targetAgent.SendControl(context.Background(), control, canonicalHostID); err != nil {
			pb.tcpMu.Lock()
			pb.cleanupTCPStreamLocked(canonicalHostID, streamID)
			pb.tcpMu.Unlock()
			if cliPeer.IsOpen() {
				_ = cliPeer.SendControl(context.Background(), map[string]any{
					"type":     "proxy_tcp_close",
					"streamId": streamID,
					"error":    err.Error(),
					"code":     "ECONNRESET",
				}, canonicalHostID)
			}
		}

	case "proxy_tcp_close":
		streamID, _ := control["streamId"].(string)
		if streamID == "" {
			return
		}
		pb.tcpMu.Lock()
		state := pb.getTCPStreamLocked(canonicalHostID, streamID)
		var targetAgent PeerConn
		if state != nil && state.cliPeer == cliPeer && state.hostID == canonicalHostID {
			targetAgent = state.agentPeer
			pb.cleanupTCPStreamLocked(canonicalHostID, streamID)
		}
		pb.tcpMu.Unlock()
		if targetAgent != nil && targetAgent.IsOpen() {
			_ = targetAgent.SendControl(context.Background(), control, canonicalHostID)
		}
	}
}

func (pb *ProxyBridge) HandleAgentDisconnected(hostID string) {
	canonicalHostID := pb.resolveCanonicalHost(hostID)
	matches := func(entryHostID string) bool {
		return entryHostID == hostID || entryHostID == canonicalHostID
	}

	// Phase 1: control-plane state under pb.mu
	pb.mu.Lock()
	delete(pb.hostProxyDataSession, hostID)
	delete(pb.hostProxyDataSession, canonicalHostID)
	delete(pb.egressCache, hostID)
	delete(pb.egressCache, canonicalHostID)

	var channelsToClose []*agentDataChannel
	for _, keyHost := range []string{hostID, canonicalHostID} {
		if set := pb.hostDataChannels[keyHost]; set != nil {
			for ch := range set {
				channelsToClose = append(channelsToClose, ch)
			}
			delete(pb.hostDataChannels, keyHost)
		}
	}

	var failedPortChs []chan portListRPCResult
	for reqID, p := range pb.pendingPortListRPCs {
		if matches(p.hostID) {
			delete(pb.pendingPortListRPCs, reqID)
			failedPortChs = append(failedPortChs, p.ch)
		}
	}
	var failedPingChs []chan pingRPCResult
	for reqID, p := range pb.pendingPingRPCs {
		if matches(p.hostID) {
			delete(pb.pendingPingRPCs, reqID)
			failedPingChs = append(failedPingChs, p.ch)
		}
	}
	var failedProbeChs []chan probeRPCResult
	for reqID, p := range pb.pendingProbeRPCs {
		if matches(p.hostID) {
			delete(pb.pendingProbeRPCs, reqID)
			failedProbeChs = append(failedProbeChs, p.ch)
		}
	}
	pb.mu.Unlock()

	// Phase 2: HTTP data-plane state under pb.httpMu
	var failedHTTP []*activeHTTPRequestState
	pb.httpMu.Lock()
	for _, keyHost := range []string{hostID, canonicalHostID} {
		if set := pb.hostToHTTPRequests[keyHost]; set != nil {
			for reqID := range set {
				if state := pb.activeHTTPRequests[reqID]; state != nil {
					state.closedAtomic.Store(true)
					failedHTTP = append(failedHTTP, state)
					delete(pb.activeHTTPRequests, reqID)
				}
			}
			delete(pb.hostToHTTPRequests, keyHost)
		}
	}
	pb.httpMu.Unlock()

	// Phase 3: TCP data-plane state under pb.tcpMu
	var failedTCP []TCPStreamConsumer
	pb.tcpMu.Lock()
	for _, keyHost := range []string{hostID, canonicalHostID} {
		if set := pb.hostToTCPStreams[keyHost]; set != nil {
			streamIDs := make([]string, 0, len(set))
			for id := range set {
				streamIDs = append(streamIDs, id)
			}
			for _, id := range streamIDs {
				if st := pb.getTCPStreamLocked(keyHost, id); st != nil {
					failedTCP = append(failedTCP, st.consumer)
					pb.cleanupTCPStreamLocked(st.hostID, id)
				}
			}
			delete(pb.hostToTCPStreams, keyHost)
		}
	}
	pb.tcpMu.Unlock()

	for _, ch := range channelsToClose {
		ch.mu.Lock()
		ch.disconnected = true
		ch.tcpStreams = make(map[string]bool)
		ch.httpRequests = make(map[string]bool)
		ch.mu.Unlock()
		_ = ch.peer.Close(websocket.StatusGoingAway, "Control connection closed")
	}
	for _, st := range failedHTTP {
		st.finish(&proxyUpstreamError{status: http.StatusBadGateway, code: "ECONNRESET", msg: "Agent disconnected unexpectedly"})
	}
	for _, c := range failedTCP {
		if c.OnClose != nil {
			c.OnClose("Agent disconnected", "ECONNRESET")
		}
	}
	for _, ch := range failedPortChs {
		ch <- portListRPCResult{success: false, status: http.StatusBadGateway, errMsg: "Agent disconnected"}
	}
	for _, ch := range failedPingChs {
		ch <- pingRPCResult{success: false, status: http.StatusBadGateway, errMsg: "Agent disconnected"}
	}
	for _, ch := range failedProbeChs {
		ch <- probeRPCResult{success: false, status: http.StatusBadGateway, errMsg: "Agent disconnected"}
	}
}

func (pb *ProxyBridge) PingAgent(ctx context.Context, hostID string, timeout time.Duration) (int64, int64, int, error) {
	if timeout <= 0 {
		timeout = proxyRPCTimeoutDefault
	}
	canonicalHostID := pb.hm.ResolveCanonicalHostID(hostID)
	host := pb.hm.GetHost(canonicalHostID)
	agentPeer := pb.hm.GetAgentPeer(canonicalHostID)
	if canonicalHostID == "" || host == nil {
		return 0, 0, http.StatusNotFound, fmt.Errorf("Host '%s' not found", hostID)
	}
	if host.Status != "online" || agentPeer == nil || !agentPeer.IsOpen() {
		return 0, 0, http.StatusBadGateway, fmt.Errorf("Agent '%s' is offline", hostID)
	}

	reqID := newRandomProxyID("ping")
	ch := make(chan pingRPCResult, 1)
	pb.mu.Lock()
	pb.pendingPingRPCs[reqID] = struct {
		hostID  string
		startAt time.Time
		ch      chan pingRPCResult
	}{hostID: canonicalHostID, startAt: time.Now(), ch: ch}
	pb.mu.Unlock()

	if err := agentPeer.SendControl(ctx, map[string]any{"type": "proxy_net_ping", "reqId": reqID}, canonicalHostID); err != nil {
		pb.mu.Lock()
		delete(pb.pendingPingRPCs, reqID)
		pb.mu.Unlock()
		return 0, 0, http.StatusBadGateway, fmt.Errorf("Failed to send ping request: %w", err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		if !res.success {
			return 0, 0, res.status, errors.New(res.errMsg)
		}
		return res.hubAgentRttMs, res.agentTimestamp, http.StatusOK, nil
	case <-timer.C:
		pb.mu.Lock()
		delete(pb.pendingPingRPCs, reqID)
		pb.mu.Unlock()
		return 0, 0, http.StatusGatewayTimeout, errors.New("Timeout waiting for ping response from agent")
	case <-ctx.Done():
		pb.mu.Lock()
		delete(pb.pendingPingRPCs, reqID)
		pb.mu.Unlock()
		return 0, 0, http.StatusGatewayTimeout, ctx.Err()
	}
}

func (pb *ProxyBridge) ListListeningPorts(ctx context.Context, hostID string, timeout time.Duration) ([]agent.ListeningPortInfo, int, error) {
	if timeout <= 0 {
		timeout = proxyRPCTimeoutDefault
	}
	canonicalHostID := pb.hm.ResolveCanonicalHostID(hostID)
	host := pb.hm.GetHost(canonicalHostID)
	agentPeer := pb.hm.GetAgentPeer(canonicalHostID)
	if canonicalHostID == "" || host == nil {
		return nil, http.StatusNotFound, fmt.Errorf("Host '%s' not found", hostID)
	}
	if host.Status != "online" || agentPeer == nil || !agentPeer.IsOpen() {
		return nil, http.StatusBadGateway, fmt.Errorf("Agent '%s' is offline", hostID)
	}

	reqID := newRandomProxyID("ports")
	ch := make(chan portListRPCResult, 1)
	pb.mu.Lock()
	pb.pendingPortListRPCs[reqID] = struct {
		hostID string
		ch     chan portListRPCResult
	}{hostID: canonicalHostID, ch: ch}
	pb.mu.Unlock()

	if err := agentPeer.SendControl(ctx, map[string]any{"type": "proxy_list_ports", "reqId": reqID}, canonicalHostID); err != nil {
		pb.mu.Lock()
		delete(pb.pendingPortListRPCs, reqID)
		pb.mu.Unlock()
		return nil, http.StatusBadGateway, fmt.Errorf("Failed to send port list request: %w", err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		if !res.success {
			return nil, res.status, errors.New(res.errMsg)
		}
		return res.ports, http.StatusOK, nil
	case <-timer.C:
		pb.mu.Lock()
		delete(pb.pendingPortListRPCs, reqID)
		pb.mu.Unlock()
		return nil, http.StatusGatewayTimeout, errors.New("Timeout waiting for port scan from agent")
	case <-ctx.Done():
		pb.mu.Lock()
		delete(pb.pendingPortListRPCs, reqID)
		pb.mu.Unlock()
		return nil, http.StatusGatewayTimeout, ctx.Err()
	}
}

func (pb *ProxyBridge) ProbeTargets(ctx context.Context, hostID string, targets []string, timeout time.Duration) ([]agent.TargetProbeResult, int, error) {
	if timeout <= 0 {
		timeout = proxyRPCTimeoutDefault
	}
	canonicalHostID := pb.hm.ResolveCanonicalHostID(hostID)
	host := pb.hm.GetHost(canonicalHostID)
	agentPeer := pb.hm.GetAgentPeer(canonicalHostID)
	if canonicalHostID == "" || host == nil {
		return nil, http.StatusNotFound, fmt.Errorf("Host '%s' not found", hostID)
	}
	if host.Status != "online" || agentPeer == nil || !agentPeer.IsOpen() {
		return nil, http.StatusBadGateway, fmt.Errorf("Agent '%s' is offline", hostID)
	}

	reqID := newRandomProxyID("probe")
	ch := make(chan probeRPCResult, 1)
	pb.mu.Lock()
	pb.pendingProbeRPCs[reqID] = struct {
		hostID string
		ch     chan probeRPCResult
	}{hostID: canonicalHostID, ch: ch}
	pb.mu.Unlock()

	subTimeout := timeout - time.Second
	if subTimeout < time.Second {
		subTimeout = time.Second
	}
	payload := map[string]any{
		"type":      "proxy_net_probe",
		"reqId":     reqID,
		"timeoutMs": int(subTimeout.Milliseconds()),
	}
	if len(targets) > 0 {
		payload["targets"] = targets
	}
	if err := agentPeer.SendControl(ctx, payload, canonicalHostID); err != nil {
		pb.mu.Lock()
		delete(pb.pendingProbeRPCs, reqID)
		pb.mu.Unlock()
		return nil, http.StatusBadGateway, fmt.Errorf("Failed to send probe request: %w", err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		if !res.success {
			return nil, res.status, errors.New(res.errMsg)
		}
		return res.results, http.StatusOK, nil
	case <-timer.C:
		pb.mu.Lock()
		delete(pb.pendingProbeRPCs, reqID)
		pb.mu.Unlock()
		return nil, http.StatusGatewayTimeout, errors.New("Timeout waiting for probe response from agent")
	case <-ctx.Done():
		pb.mu.Lock()
		delete(pb.pendingProbeRPCs, reqID)
		pb.mu.Unlock()
		return nil, http.StatusGatewayTimeout, ctx.Err()
	}
}

func (pb *ProxyBridge) ClearEgressCache(hostID string) {
	pb.mu.Lock()
	defer pb.mu.Unlock()
	if hostID == "" {
		pb.egressCache = make(map[string]egressCacheEntry)
		return
	}
	canonical := pb.resolveCanonicalHost(hostID)
	delete(pb.egressCache, hostID)
	delete(pb.egressCache, canonical)
}

func (pb *ProxyBridge) fetchViaAgent(ctx context.Context, hostID, targetURL string, timeout time.Duration) (statusCode int, body string, err error) {
	subTimeout := timeout - 500*time.Millisecond
	if subTimeout < time.Second {
		subTimeout = time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req := httptest.NewRequest(http.MethodGet, targetURL, nil).WithContext(reqCtx)
	req.Header.Set("Accept", "text/plain, application/json, */*")
	rec := newLimitedResponseRecorder(egressMaxBodyBytes)

	pb.HandleHTTPProxyRequest(rec, req, HTTPProxyOpts{
		HostID:    hostID,
		TargetURL: targetURL,
		TimeoutMs: int(subTimeout.Milliseconds()),
	})
	if reqCtx.Err() != nil {
		return http.StatusGatewayTimeout, "", errors.New("Timed out waiting for agent egress IP response")
	}
	return rec.statusCode, rec.buf.String(), nil
}

type limitedResponseRecorder struct {
	header     http.Header
	statusCode int
	buf        bytes.Buffer
	limit      int
}

func newLimitedResponseRecorder(limit int) *limitedResponseRecorder {
	return &limitedResponseRecorder{
		header:     make(http.Header),
		statusCode: http.StatusOK,
		limit:      limit,
	}
}

func (l *limitedResponseRecorder) Header() http.Header         { return l.header }
func (l *limitedResponseRecorder) WriteHeader(statusCode int) { l.statusCode = statusCode }
func (l *limitedResponseRecorder) Write(p []byte) (int, error) {
	rem := l.limit - l.buf.Len()
	if rem > 0 {
		take := len(p)
		if take > rem {
			take = rem
		}
		l.buf.Write(p[:take])
	}
	return len(p), nil
}
func (l *limitedResponseRecorder) Flush() {}

func (pb *ProxyBridge) GetEgressIP(ctx context.Context, hostID string, refresh bool) (*EgressIPInfo, int, error) {
	canonicalHostID := pb.hm.ResolveCanonicalHostID(hostID)
	host := pb.hm.GetHost(canonicalHostID)
	agentPeer := pb.hm.GetAgentPeer(canonicalHostID)
	if canonicalHostID == "" || host == nil {
		return nil, http.StatusNotFound, fmt.Errorf("Host '%s' not found", hostID)
	}
	if host.Status != "online" || agentPeer == nil || !agentPeer.IsOpen() {
		return nil, http.StatusBadGateway, fmt.Errorf("Agent '%s' is offline", hostID)
	}

	if !refresh {
		pb.mu.Lock()
		cached, ok := pb.egressCache[canonicalHostID]
		pb.mu.Unlock()
		if ok && time.Now().Before(cached.expiresAt) {
			return cached.info, http.StatusOK, nil
		}
	}

	// 1. Primary: Cloudflare trace
	cfStatus, cfBody, _ := pb.fetchViaAgent(ctx, canonicalHostID, "https://1.1.1.1/cdn-cgi/trace", egressRequestTimeout)
	if cfStatus >= 200 && cfStatus < 300 && cfBody != "" {
		ip, loc, colo := ParseCloudflareTrace(cfBody)
		if ip != "" {
			info := &EgressIPInfo{
				IP:        ip,
				Loc:       loc,
				Colo:      colo,
				Source:    "cloudflare",
				CheckedAt: time.Now().UnixMilli(),
			}
			pb.mu.Lock()
			pb.egressCache[canonicalHostID] = egressCacheEntry{info: info, expiresAt: time.Now().Add(egressCacheTTL)}
			pb.mu.Unlock()
			return info, http.StatusOK, nil
		}
	}

	// 2. Fallback: ipify JSON
	ipStatus, ipBody, _ := pb.fetchViaAgent(ctx, canonicalHostID, "https://api.ipify.org?format=json", egressRequestTimeout)
	if ipStatus >= 200 && ipStatus < 300 && ipBody != "" {
		if ip := ParseIpifyJSON(ipBody); ip != "" {
			info := &EgressIPInfo{
				IP:        ip,
				Source:    "ipify",
				CheckedAt: time.Now().UnixMilli(),
			}
			pb.mu.Lock()
			pb.egressCache[canonicalHostID] = egressCacheEntry{info: info, expiresAt: time.Now().Add(egressCacheTTL)}
			pb.mu.Unlock()
			return info, http.StatusOK, nil
		}
	}

	if cfStatus == http.StatusGatewayTimeout && ipStatus == http.StatusGatewayTimeout {
		return nil, http.StatusGatewayTimeout, errors.New("Failed to resolve agent egress IP")
	}
	return nil, http.StatusBadGateway, errors.New("Failed to resolve agent egress IP")
}

func toIntAny(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}
