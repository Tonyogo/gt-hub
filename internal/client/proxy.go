package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tonyogo/gt-hub/internal/protocol"
	"github.com/coder/websocket"
)

type PortForwardSpec struct {
	BindAddress string
	LocalPort   int
	RemoteHost  string
	RemotePort  int
}

var digitsOnlyRe = regexp.MustCompile(`^\d+$`)

func parsePort(val string, allowZero bool) (int, error) {
	if !digitsOnlyRe.MatchString(val) {
		return 0, fmt.Errorf("Invalid port: %q", val)
	}
	port, err := strconv.Atoi(val)
	if err != nil {
		return 0, fmt.Errorf("Invalid port: %q", val)
	}
	minPort := 1
	if allowZero {
		minPort = 0
	}
	if port < minPort || port > 65535 {
		return 0, fmt.Errorf("Port out of range (%d-65535): %d", minPort, port)
	}
	return port, nil
}

func ParseForwardMapping(spec, defaultBind string) (PortForwardSpec, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return PortForwardSpec{}, fmt.Errorf("Invalid port forward spec: %q", spec)
	}
	if defaultBind == "" {
		defaultBind = "127.0.0.1"
	}

	parts := strings.Split(trimmed, ":")
	switch len(parts) {
	case 1:
		port, err := parsePort(parts[0], false)
		if err != nil {
			return PortForwardSpec{}, err
		}
		return PortForwardSpec{
			BindAddress: defaultBind,
			LocalPort:   port,
			RemoteHost:  "127.0.0.1",
			RemotePort:  port,
		}, nil
	case 2:
		localPort, err := parsePort(parts[0], true)
		if err != nil {
			return PortForwardSpec{}, err
		}
		remotePort, err := parsePort(parts[1], false)
		if err != nil {
			return PortForwardSpec{}, err
		}
		return PortForwardSpec{
			BindAddress: defaultBind,
			LocalPort:   localPort,
			RemoteHost:  "127.0.0.1",
			RemotePort:  remotePort,
		}, nil
	case 3:
		if digitsOnlyRe.MatchString(parts[0]) {
			localPort, err := parsePort(parts[0], true)
			if err != nil {
				return PortForwardSpec{}, err
			}
			remoteHost := parts[1]
			if remoteHost == "" {
				return PortForwardSpec{}, fmt.Errorf("Invalid remote host in spec: %q", spec)
			}
			remotePort, err := parsePort(parts[2], false)
			if err != nil {
				return PortForwardSpec{}, err
			}
			return PortForwardSpec{
				BindAddress: defaultBind,
				LocalPort:   localPort,
				RemoteHost:  remoteHost,
				RemotePort:  remotePort,
			}, nil
		}
		bindAddr := parts[0]
		if bindAddr == "" {
			return PortForwardSpec{}, fmt.Errorf("Invalid bind address in spec: %q", spec)
		}
		localPort, err := parsePort(parts[1], true)
		if err != nil {
			return PortForwardSpec{}, err
		}
		remotePort, err := parsePort(parts[2], false)
		if err != nil {
			return PortForwardSpec{}, err
		}
		return PortForwardSpec{
			BindAddress: bindAddr,
			LocalPort:   localPort,
			RemoteHost:  "127.0.0.1",
			RemotePort:  remotePort,
		}, nil
	case 4:
		bindAddr := parts[0]
		if bindAddr == "" {
			return PortForwardSpec{}, fmt.Errorf("Invalid bind address in spec: %q", spec)
		}
		localPort, err := parsePort(parts[1], true)
		if err != nil {
			return PortForwardSpec{}, err
		}
		remoteHost := parts[2]
		if remoteHost == "" {
			return PortForwardSpec{}, fmt.Errorf("Invalid remote host in spec: %q", spec)
		}
		remotePort, err := parsePort(parts[3], false)
		if err != nil {
			return PortForwardSpec{}, err
		}
		return PortForwardSpec{
			BindAddress: bindAddr,
			LocalPort:   localPort,
			RemoteHost:  remoteHost,
			RemotePort:  remotePort,
		}, nil
	default:
		return PortForwardSpec{}, fmt.Errorf("Invalid port forward spec: %q", spec)
	}
}

func ResolveProxyWSURL(serverURL, hostID string) (string, error) {
	return ResolveWsEndpointURL(serverURL, "/api/terminal/proxy-ws", map[string]string{
		"hostId":        hostID,
		"maxProxyChunk": strconv.Itoa(protocol.MaxProxyChunkBytes),
	})
}

const (
	maxPendingWriteBytes = 2 * 1024 * 1024
	maxProxyChunkBytes   = protocol.DefaultProxyChunkBytes
)

type activeStreamState struct {
	id                string
	tunnel            *TCPTunnelClient
	onData            func([]byte)
	onClose           func(string)
	onConnected       func()
	downstreamWriter  *protocol.AsyncWriter
	mu                sync.Mutex
	writeMu           sync.Mutex
	isConnected       bool
	closed            bool
	pendingWrites     [][]byte
	pendingWriteBytes int
}

type TunnelStream struct {
	id     string
	tunnel *TCPTunnelClient
	state  *activeStreamState
}

func (s *TunnelStream) Write(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	st := s.state
	st.writeMu.Lock()
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		st.writeMu.Unlock()
		return
	}
	if !st.isConnected {
		if st.pendingWriteBytes+len(chunk) > maxPendingWriteBytes {
			st.closed = true
			st.pendingWrites = nil
			st.pendingWriteBytes = 0
			st.mu.Unlock()
			st.writeMu.Unlock()
			s.tunnel.removeStream(s.id)
			if st.onClose != nil {
				st.onClose("Pending write buffer overflow before tunnel connected")
			}
			return
		}
		copyChunk := make([]byte, len(chunk))
		copy(copyChunk, chunk)
		st.pendingWrites = append(st.pendingWrites, copyChunk)
		st.pendingWriteBytes += len(copyChunk)
		st.mu.Unlock()
		st.writeMu.Unlock()
		return
	}
	st.mu.Unlock()

	s.tunnel.sendTCPData(s.id, chunk)
	st.writeMu.Unlock()
}

func (s *TunnelStream) Close() {
	st := s.state
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.closed = true
	st.pendingWrites = nil
	st.pendingWriteBytes = 0
	dw := st.downstreamWriter
	st.mu.Unlock()

	if dw != nil {
		dw.Close(false)
	}
	if s.tunnel.removeStream(s.id) {
		s.tunnel.sendCloseControl(s.id)
	}
}

type TCPTunnelClient struct {
	serverURL string
	apiKey    string
	hostID    string

	mu             sync.Mutex
	conn           *protocol.Conn
	wsWriter       *protocol.AsyncWriter
	cancel         context.CancelFunc
	loopCtx        context.Context
	wg             *sync.WaitGroup
	streams        map[string]*activeStreamState
	lastActivity   time.Time
	streamSeq      atomic.Uint64
	sendChunkBytes atomic.Int32
}

func NewTCPTunnelClient(serverURL, apiKey, hostID string) *TCPTunnelClient {
	c := &TCPTunnelClient{
		serverURL: serverURL,
		apiKey:    apiKey,
		hostID:    hostID,
		streams:   map[string]*activeStreamState{},
	}
	c.sendChunkBytes.Store(protocol.DefaultProxyChunkBytes)
	return c
}

func (t *TCPTunnelClient) Connect(ctx context.Context) error {
	wsURL, err := ResolveProxyWSURL(t.serverURL, t.hostID)
	if err != nil {
		return err
	}
	headers := http.Header{}
	if t.apiKey != "" {
		headers.Set("x-admin-key", t.apiKey)
	}

	conn, resp, err := protocol.Dial(ctx, wsURL, headers, false)
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		return err
	}

	loopCtx, cancel := context.WithCancel(ctx)
	wd := protocol.NewWriteWatchdog(15*time.Second, func() {
		cancel()
		_ = conn.CloseNow()
	})
	wsWriter := protocol.NewAsyncWriter(protocol.AsyncWriterOptions{
		MaxBytes:             protocol.DefaultWSQueueMaxBytes,
		EnablePriority:       true,
		HighPriorityMaxBytes: 2 * 1024 * 1024,
		WriteFn: func(frame protocol.AsyncFrame) error {
			wd.Arm()
			defer wd.Disarm()
			if frame.Binary {
				return conn.SendBinary(loopCtx, frame.Data)
			}
			return conn.SendTextBytes(loopCtx, frame.Data)
		},
		OnAbort: func() {
			cancel()
			_ = conn.CloseNow()
		},
		OnError: func(error) {
			cancel()
			_ = conn.CloseNow()
		},
	})

	t.mu.Lock()
	t.conn = conn
	t.wsWriter = wsWriter
	t.cancel = cancel
	t.loopCtx = loopCtx
	t.lastActivity = time.Now()
	t.sendChunkBytes.Store(protocol.DefaultProxyChunkBytes)
	t.mu.Unlock()

	hbInterval, hbTimeout, _ := proxyHBInterval, proxyHBTimeout, proxyHBWriteTimeout
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		t.readLoop(loopCtx, conn, wsWriter)
	}()
	go func() {
		defer wg.Done()
		t.heartbeatLoop(loopCtx, conn, wsWriter, hbInterval, hbTimeout)
	}()
	t.mu.Lock()
	t.wg = &wg
	t.mu.Unlock()
	return nil
}

var (
	proxyHBInterval     = 15 * time.Second
	proxyHBTimeout      = 45 * time.Second
	proxyHBWriteTimeout = 5 * time.Second
)

func (t *TCPTunnelClient) enqueueControl(wsWriter *protocol.AsyncWriter, payload map[string]any, priority bool) bool {
	if wsWriter == nil {
		return false
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	frame := protocol.AsyncFrame{
		Binary: false,
		Data:   []byte(protocol.WSPrefixJSON + string(raw)),
	}
	if priority {
		return wsWriter.EnqueuePriority(frame)
	}
	return wsWriter.Enqueue(frame)
}

func (t *TCPTunnelClient) heartbeatLoop(ctx context.Context, conn *protocol.Conn, wsWriter *protocol.AsyncWriter, hbInterval, hbTimeout time.Duration) {
	ticker := time.NewTicker(hbInterval)
	defer ticker.Stop()
	pingFrame := protocol.AsyncFrame{
		Binary: false,
		Data:   []byte(protocol.WSPrefixJSON + `{"type":"ping"}`),
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			t.mu.Lock()
			idle := time.Since(t.lastActivity)
			curConn := t.conn
			t.mu.Unlock()
			if curConn != conn {
				return
			}
			if idle > hbTimeout {
				_ = conn.CloseNow()
				return
			}
			if !wsWriter.EnqueuePriority(pingFrame) {
				_ = conn.CloseNow()
				return
			}
		}
	}
}

func (t *TCPTunnelClient) readLoop(ctx context.Context, conn *protocol.Conn, wsWriter *protocol.AsyncWriter) {
	defer func() {
		if t.cancel != nil {
			t.cancel()
		}
		wsWriter.Close(false)
		t.mu.Lock()
		if t.conn == conn {
			t.conn = nil
			t.wsWriter = nil
		}
		streams := make([]*activeStreamState, 0, len(t.streams))
		for id, st := range t.streams {
			streams = append(streams, st)
			delete(t.streams, id)
		}
		t.mu.Unlock()

		for _, st := range streams {
			st.mu.Lock()
			alreadyClosed := st.closed
			st.closed = true
			st.pendingWrites = nil
			st.pendingWriteBytes = 0
			dw := st.downstreamWriter
			st.mu.Unlock()
			if dw != nil {
				dw.Close(true)
			}
			if !alreadyClosed && st.onClose != nil {
				if dw != nil {
					go func(writer *protocol.AsyncWriter, cb func(string)) {
						writer.Wait()
						cb("Tunnel connection closed")
					}(dw, st.onClose)
				} else {
					st.onClose("Tunnel connection closed")
				}
			}
		}
		wsWriter.Wait()
	}()

	for {
		isBin, data, err := conn.ReadMessage(ctx)
		if err != nil {
			return
		}
		t.mu.Lock()
		t.lastActivity = time.Now()
		t.mu.Unlock()

		var control map[string]any
		if isBin && len(data) > 0 {
			switch data[0] {
			case protocol.MsgProxyTCPData:
				if pkt, ok := protocol.DecodeBinaryPacket(data); ok {
					t.mu.Lock()
					st := t.streams[pkt.ID]
					t.mu.Unlock()
					if st != nil {
						if st.downstreamWriter != nil {
							if !st.downstreamWriter.Enqueue(protocol.AsyncFrame{Binary: true, Data: pkt.Payload}) {
								if evicted := t.takeStream(pkt.ID); evicted != nil {
									evicted.mu.Lock()
									alreadyClosed := evicted.closed
									evicted.closed = true
									evicted.pendingWrites = nil
									evicted.pendingWriteBytes = 0
									evicted.mu.Unlock()
									evicted.downstreamWriter.Close(false)
									t.enqueueControl(wsWriter, map[string]any{
										"type":     "proxy_tcp_close",
										"streamId": pkt.ID,
										"code":     "ENOBUFS",
										"error":    "Local stream downstream buffer overflow",
									}, false)
									if !alreadyClosed && evicted.onClose != nil {
										go evicted.onClose("Local stream downstream buffer overflow")
									}
								}
							}
						} else if st.onData != nil {
							st.onData(pkt.Payload)
						}
					}
				}
				continue
			case protocol.MsgControlJSON:
				if decoded, ok := protocol.DecodeControlJSONPacket(data); ok {
					control = decoded
				} else {
					continue
				}
			default:
				continue
			}
		} else if !isBin {
			str := string(data)
			if strings.HasPrefix(str, protocol.WSPrefixJSON) {
				var parsed map[string]any
				if json.Unmarshal([]byte(str[len(protocol.WSPrefixJSON):]), &parsed) == nil && protocol.IsValidControlPayload(parsed) {
					control = parsed
				}
			}
		}

		if control == nil {
			continue
		}
		switch stringField(control, "type") {
		case "pong":
			continue
		case "registered":
			if caps, ok := control["capabilities"].(map[string]any); ok {
				if rawChunk, ok := caps["maxProxyChunk"].(float64); ok && int(rawChunk) >= protocol.DefaultProxyChunkBytes {
					chunkN := int(rawChunk)
					if chunkN > protocol.MaxProxyChunkBytes {
						chunkN = protocol.MaxProxyChunkBytes
					}
					t.sendChunkBytes.Store(int32(chunkN))
				}
			}
		case "proxy_tcp_connected":
			streamID := stringField(control, "streamId")
			t.mu.Lock()
			st := t.streams[streamID]
			t.mu.Unlock()
			if st == nil {
				continue
			}
			st.writeMu.Lock()
			st.mu.Lock()
			if st.closed {
				st.mu.Unlock()
				st.writeMu.Unlock()
				continue
			}
			st.isConnected = true
			pending := st.pendingWrites
			st.pendingWrites = nil
			st.pendingWriteBytes = 0
			onConn := st.onConnected
			st.mu.Unlock()

			for _, chunk := range pending {
				t.enqueueTCPDataNoBlock(wsWriter, streamID, chunk)
			}
			st.writeMu.Unlock()

			if onConn != nil {
				onConn()
			}
		case "proxy_tcp_close":
			streamID := stringField(control, "streamId")
			errText := stringField(control, "error")
			st := t.takeStream(streamID)
			if st != nil {
				st.mu.Lock()
				alreadyClosed := st.closed
				st.closed = true
				st.pendingWrites = nil
				st.pendingWriteBytes = 0
				dw := st.downstreamWriter
				st.mu.Unlock()
				if dw != nil {
					dw.Close(true)
				}
				if !alreadyClosed && st.onClose != nil {
					if dw != nil {
						go func(writer *protocol.AsyncWriter, cb func(string), msg string) {
							writer.Wait()
							cb(msg)
						}(dw, st.onClose, errText)
					} else {
						st.onClose(errText)
					}
				}
			}
		}
	}
}

func (t *TCPTunnelClient) takeStream(streamID string) *activeStreamState {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.streams[streamID]
	delete(t.streams, streamID)
	return st
}

func (t *TCPTunnelClient) removeStream(streamID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.streams[streamID]; !ok {
		return false
	}
	delete(t.streams, streamID)
	return true
}

func (t *TCPTunnelClient) OpenStream(
	ctx context.Context,
	remoteHost string,
	remotePort int,
	onData func([]byte),
	onClose func(string),
	onConnected func(),
) *TunnelStream {
	seq := t.streamSeq.Add(1)
	streamID := fmt.Sprintf("tcp-%d-%d", time.Now().UnixMilli(), seq)
	var dw *protocol.AsyncWriter
	if onData != nil {
		dw = protocol.NewAsyncWriter(protocol.AsyncWriterOptions{
			MaxBytes: protocol.DefaultStreamQueueMaxBytes,
			WriteFn: func(frame protocol.AsyncFrame) error {
				onData(frame.Data)
				return nil
			},
		})
	}
	st := &activeStreamState{
		id:               streamID,
		tunnel:           t,
		onData:           onData,
		onClose:          onClose,
		onConnected:      onConnected,
		downstreamWriter: dw,
	}

	t.mu.Lock()
	conn := t.conn
	wsWriter := t.wsWriter
	if conn != nil && wsWriter != nil {
		t.streams[streamID] = st
	}
	t.mu.Unlock()

	if conn == nil || wsWriter == nil {
		st.mu.Lock()
		st.closed = true
		st.mu.Unlock()
		if dw != nil {
			dw.Close(false)
		}
		go func() {
			if onClose != nil {
				onClose("Tunnel WebSocket is not connected")
			}
		}()
		return &TunnelStream{id: streamID, tunnel: t, state: st}
	}

	ctrlPayload := map[string]any{
		"type":     "proxy_tcp_connect",
		"streamId": streamID,
		"host":     remoteHost,
		"port":     remotePort,
	}
	if !t.enqueueControl(wsWriter, ctrlPayload, true) {
		t.removeStream(streamID)
		st.mu.Lock()
		st.closed = true
		st.mu.Unlock()
		if dw != nil {
			dw.Close(false)
		}
		go func() {
			if onClose != nil {
				onClose("Tunnel outbound queue closed")
			}
		}()
	}

	return &TunnelStream{id: streamID, tunnel: t, state: st}
}

func (t *TCPTunnelClient) currentChunkBytes() int {
	n := int(t.sendChunkBytes.Load())
	if n <= protocol.DefaultProxyChunkBytes {
		return protocol.DefaultProxyChunkBytes
	}
	if n >= protocol.MaxProxyChunkBytes {
		return protocol.MaxProxyChunkBytes
	}
	return n
}

func (t *TCPTunnelClient) enqueueTCPDataNoBlock(wsWriter *protocol.AsyncWriter, streamID string, chunk []byte) {
	if wsWriter == nil || len(chunk) == 0 {
		return
	}
	chunkLimit := t.currentChunkBytes()
	for offset := 0; offset < len(chunk); offset += chunkLimit {
		end := offset + chunkLimit
		if end > len(chunk) {
			end = len(chunk)
		}
		pkt, err := protocol.EncodeBinaryPacket(protocol.MsgProxyTCPData, streamID, chunk[offset:end])
		if err != nil {
			return
		}
		if !wsWriter.Enqueue(protocol.AsyncFrame{Binary: true, Data: pkt}) {
			return
		}
	}
}

func (t *TCPTunnelClient) sendTCPData(streamID string, chunk []byte) {
	t.mu.Lock()
	wsWriter := t.wsWriter
	parentCtx := t.loopCtx
	t.mu.Unlock()
	if wsWriter == nil || len(chunk) == 0 {
		return
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	chunkLimit := t.currentChunkBytes()
	safeID := protocol.ClampPacketID(streamID)
	for offset := 0; offset < len(chunk); offset += chunkLimit {
		end := offset + chunkLimit
		if end > len(chunk) {
			end = len(chunk)
		}
		seg := chunk[offset:end]
		pb := protocol.AcquireProxyFrameBuf()
		hdrLen, err := protocol.WriteBinaryHeader(pb.Buf, protocol.MsgProxyTCPData, safeID)
		if err != nil {
			pb.Release()
			return
		}
		copy(pb.Buf[hdrLen:], seg)
		if !wsWriter.EnqueueWaitOwned(parentCtx, protocol.AsyncFrame{Binary: true, Data: pb.Buf[:hdrLen+len(seg)], Release: pb.ReleaseFn()}, 512*1024) {
			pb.Release()
			return
		}
	}
}

func (t *TCPTunnelClient) sendCloseControl(streamID string) {
	t.mu.Lock()
	wsWriter := t.wsWriter
	t.mu.Unlock()
	if wsWriter == nil {
		return
	}
	_ = t.enqueueControl(wsWriter, map[string]any{
		"type":     "proxy_tcp_close",
		"streamId": streamID,
	}, false)
}

func (t *TCPTunnelClient) Close() error {
	t.mu.Lock()
	cancel := t.cancel
	conn := t.conn
	wsWriter := t.wsWriter
	wg := t.wg
	t.conn = nil
	t.wsWriter = nil
	streams := make([]*activeStreamState, 0, len(t.streams))
	for id, st := range t.streams {
		streams = append(streams, st)
		delete(t.streams, id)
	}
	t.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if wsWriter != nil {
		wsWriter.Close(false)
	}
	for _, st := range streams {
		st.mu.Lock()
		alreadyClosed := st.closed
		st.closed = true
		st.pendingWrites = nil
		st.pendingWriteBytes = 0
		dw := st.downstreamWriter
		st.mu.Unlock()
		if dw != nil {
			dw.Close(false)
		}
		if !alreadyClosed && st.onClose != nil {
			st.onClose("Tunnel client closed")
		}
	}
	var err error
	if conn != nil {
		err = conn.Close(websocket.StatusNormalClosure, "closed")
	}
	if wg != nil {
		wg.Wait()
	}
	return err
}

func StartPortForwardListeners(ctx context.Context, tunnel *TCPTunnelClient, specs []PortForwardSpec) ([]string, func() error, error) {
	listeners := make([]net.Listener, 0, len(specs))
	bound := make([]string, 0, len(specs))

	closeAll := func() error {
		var firstErr error
		for _, ln := range listeners {
			if err := ln.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}

	for _, spec := range specs {
		addr := net.JoinHostPort(spec.BindAddress, strconv.Itoa(spec.LocalPort))
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			_ = closeAll()
			return nil, nil, err
		}
		listeners = append(listeners, ln)
		bound = append(bound, ln.Addr().String())

		s := spec
		go func(l net.Listener) {
			for {
				conn, aErr := l.Accept()
				if aErr != nil {
					return
				}
				if tc, ok := conn.(*net.TCPConn); ok {
					_ = tc.SetNoDelay(true)
				}
				go handleForwardConn(ctx, tunnel, conn, s)
			}
		}(ln)
	}

	return bound, closeAll, nil
}

func handleForwardConn(ctx context.Context, tunnel *TCPTunnelClient, conn net.Conn, spec PortForwardSpec) {
	defer conn.Close()
	stream := tunnel.OpenStream(
		ctx,
		spec.RemoteHost,
		spec.RemotePort,
		func(chunk []byte) {
			_ = conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if _, wErr := conn.Write(chunk); wErr != nil {
				_ = conn.Close()
			}
		},
		func(string) {
			_ = conn.Close()
		},
		nil,
	)
	defer stream.Close()

	buf := make([]byte, protocol.MaxProxyChunkBytes)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			stream.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func StartLocalHTTPProxyServer(ctx context.Context, tunnel *TCPTunnelClient, bindAddr string, port int) (string, func() error, error) {
	if bindAddr == "" {
		bindAddr = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bindAddr, strconv.Itoa(port)))
	if err != nil {
		return "", nil, err
	}

	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetNoDelay(true)
			}
			go handleHTTPProxyConn(ctx, tunnel, conn)
		}
	}()

	return ln.Addr().String(), ln.Close, nil
}

func handleHTTPProxyConn(ctx context.Context, tunnel *TCPTunnelClient, clientConn net.Conn) {
	defer clientConn.Close()
	br := bufio.NewReader(clientConn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}

	if strings.EqualFold(req.Method, http.MethodConnect) {
		host, portStr, splitErr := net.SplitHostPort(req.Host)
		if splitErr != nil {
			host = req.Host
			portStr = "443"
		}
		portNum, pErr := strconv.Atoi(portStr)
		if pErr != nil || portNum <= 0 {
			portNum = 443
		}

		doneCh := make(chan struct{})
		connectedCh := make(chan struct{})
		var closeOnce sync.Once
		var connOnce sync.Once
		signalDone := func() {
			closeOnce.Do(func() { close(doneCh) })
		}

		stream := tunnel.OpenStream(
			ctx,
			host,
			portNum,
			func(chunk []byte) {
				_ = clientConn.SetWriteDeadline(time.Now().Add(30 * time.Second))
				if _, wErr := clientConn.Write(chunk); wErr != nil {
					signalDone()
				}
			},
			func(string) {
				signalDone()
			},
			func() {
				connOnce.Do(func() { close(connectedCh) })
			},
		)
		defer stream.Close()

		select {
		case <-doneCh:
			_ = clientConn.Close()
			return
		case <-ctx.Done():
			_ = clientConn.Close()
			return
		case <-connectedCh:
		}

		if _, wErr := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); wErr != nil {
			signalDone()
			_ = clientConn.Close()
			return
		}
		if buffered := br.Buffered(); buffered > 0 {
			extra := make([]byte, buffered)
			if n, _ := io.ReadFull(br, extra); n > 0 {
				stream.Write(extra[:n])
			}
		}

		go func() {
			<-doneCh
			_ = clientConn.Close()
		}()

		buf := make([]byte, protocol.MaxProxyChunkBytes)
		for {
			n, rErr := br.Read(buf)
			if n > 0 {
				stream.Write(buf[:n])
			}
			if rErr != nil {
				signalDone()
				return
			}
		}
	}

	rawTarget := req.RequestURI
	if rawTarget == "" && req.URL != nil {
		rawTarget = req.URL.String()
	}
	if !strings.HasPrefix(rawTarget, "http://") {
		_, _ = io.WriteString(clientConn, "HTTP/1.1 400 Bad Request\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\nBad Request: Proxy requires absolute HTTP URL")
		return
	}
	targetURL, parseErr := url.Parse(rawTarget)
	if parseErr != nil || targetURL.Hostname() == "" {
		_, _ = io.WriteString(clientConn, "HTTP/1.1 400 Bad Request\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\nBad Request: Invalid target URL")
		return
	}

	targetHost := targetURL.Hostname()
	targetPort := 80
	if p := targetURL.Port(); p != "" {
		if n, nErr := strconv.Atoi(p); nErr == nil {
			targetPort = n
		}
	}
	targetPath := targetURL.EscapedPath()
	if targetPath == "" {
		targetPath = "/"
	}
	if targetURL.RawQuery != "" {
		targetPath += "?" + targetURL.RawQuery
	}

	doneCh := make(chan struct{})
	var closeOnce sync.Once
	signalDone := func() {
		closeOnce.Do(func() { close(doneCh) })
	}

	stream := tunnel.OpenStream(
		ctx,
		targetHost,
		targetPort,
		func(chunk []byte) {
			_ = clientConn.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if _, wErr := clientConn.Write(chunk); wErr != nil {
				signalDone()
			}
		},
		func(string) {
			signalDone()
		},
		nil,
	)
	defer stream.Close()

	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "%s %s HTTP/%d.%d\r\n", req.Method, targetPath, req.ProtoMajor, req.ProtoMinor)
	hasHost := false
	isChunked := len(req.TransferEncoding) > 0
	for k, vals := range req.Header {
		lower := strings.ToLower(k)
		if lower == "proxy-connection" || lower == "proxy-authorization" || lower == "transfer-encoding" || lower == "content-length" {
			continue
		}
		if lower == "host" {
			hasHost = true
			fmt.Fprintf(&reqBuf, "Host: %s\r\n", targetURL.Host)
			continue
		}
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
		}
	}
	if !hasHost {
		fmt.Fprintf(&reqBuf, "Host: %s\r\n", targetURL.Host)
	}
	if isChunked {
		reqBuf.WriteString("Transfer-Encoding: chunked\r\n")
	} else if req.ContentLength >= 0 {
		fmt.Fprintf(&reqBuf, "Content-Length: %d\r\n", req.ContentLength)
	}
	reqBuf.WriteString("\r\n")
	stream.Write(reqBuf.Bytes())

	if req.Body != nil {
		go func() {
			sw := &streamWriter{s: stream}
			if isChunked {
				cw := httputil.NewChunkedWriter(sw)
				_, _ = io.Copy(cw, req.Body)
				_ = cw.Close()
			} else {
				_, _ = io.Copy(sw, req.Body)
			}
			_ = req.Body.Close()
		}()
	}

	select {
	case <-ctx.Done():
	case <-doneCh:
	}
}

type streamWriter struct {
	s *TunnelStream
}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.s.Write(p)
	return len(p), nil
}

type SpeedtestOpts struct {
	SizeBytes      int64
	Pings          int
	Targets        []string
	RequestTimeout time.Duration
	OnProgress     func(phase string, progress float64, currentMbps float64)
}

type SpeedtestLatency struct {
	Samples           int     `json:"samples"`
	AvgTotalRttMs     float64 `json:"avgTotalRttMs"`
	AvgHubAgentRttMs  float64 `json:"avgHubAgentRttMs"`
	AvgClientHubRttMs float64 `json:"avgClientHubRttMs"`
	MinRttMs          float64 `json:"minRttMs"`
	MaxRttMs          float64 `json:"maxRttMs"`
	JitterMs          float64 `json:"jitterMs"`
}

type SpeedtestTransfer struct {
	Bytes      int64   `json:"bytes"`
	DurationMs float64 `json:"durationMs"`
	Mbps       float64 `json:"mbps"`
	MBPerSec   float64 `json:"mbPerSec"`
}

type TargetProbeResult struct {
	URL        string `json:"url"`
	OK         bool   `json:"ok"`
	StatusCode int    `json:"statusCode,omitempty"`
	LatencyMs  int64  `json:"latencyMs"`
	Error      string `json:"error,omitempty"`
}

type SpeedtestReport struct {
	HostID   string              `json:"hostId"`
	Latency  SpeedtestLatency    `json:"latency"`
	Download SpeedtestTransfer   `json:"download"`
	Upload   SpeedtestTransfer   `json:"upload"`
	Probes   []TargetProbeResult `json:"probes"`
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func RunSpeedtestBenchmark(ctx context.Context, c *ClientEnv, hostID string, opts SpeedtestOpts) (*SpeedtestReport, error) {
	pingsCount := opts.Pings
	if pingsCount < 1 {
		pingsCount = 5
	}
	sizeBytes := opts.SizeBytes
	if sizeBytes <= 0 {
		sizeBytes = 16 * 1024 * 1024
	}
	if sizeBytes < 64*1024 {
		sizeBytes = 64 * 1024
	}
	if sizeBytes > 256*1024*1024 {
		sizeBytes = 256 * 1024 * 1024
	}
	controlTimeout := opts.RequestTimeout
	if controlTimeout <= 0 {
		controlTimeout = 30 * time.Second
	}
	transferTimeout := opts.RequestTimeout
	if transferTimeout <= 0 {
		transferTimeout = 120 * time.Second
	}

	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{}
	}

	// 1. Latency & jitter
	totalSamples := make([]float64, 0, pingsCount)
	hubAgentSamples := make([]float64, 0, pingsCount)
	clientHubSamples := make([]float64, 0, pingsCount)

	pingEndpoint := fmt.Sprintf("/api/proxy/%s/speedtest/ping", url.PathEscape(hostID))
	pingURL, err := ResolveEndpointURL(c.Server, pingEndpoint, nil)
	if err != nil {
		return nil, err
	}

	for i := 0; i < pingsCount; i++ {
		pCtx, cancel := context.WithTimeout(ctx, controlTimeout)
		req, rErr := http.NewRequestWithContext(pCtx, http.MethodGet, pingURL, nil)
		if rErr != nil {
			cancel()
			return nil, rErr
		}
		if c.Key != "" {
			req.Header.Set("x-admin-key", c.Key)
		}
		start := time.Now()
		resp, doErr := httpClient.Do(req)
		if doErr != nil {
			cancel()
			return nil, doErr
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		elapsedMs := math.Max(0.01, float64(time.Since(start).Nanoseconds())/1e6)
		cancel()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("Ping failed (HTTP %d): %s", resp.StatusCode, string(body))
		}
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		hubAgentRtt := 0.0
		if v, ok := parsed["hubAgentRttMs"].(float64); ok {
			hubAgentRtt = v
		}
		clientHubRtt := math.Max(0, elapsedMs-hubAgentRtt)

		totalSamples = append(totalSamples, elapsedMs)
		hubAgentSamples = append(hubAgentSamples, hubAgentRtt)
		clientHubSamples = append(clientHubSamples, clientHubRtt)
	}

	var sumTotal, sumHubAgent, sumClientHub float64
	minRtt, maxRtt := totalSamples[0], totalSamples[0]
	for i := range totalSamples {
		sumTotal += totalSamples[i]
		sumHubAgent += hubAgentSamples[i]
		sumClientHub += clientHubSamples[i]
		if totalSamples[i] < minRtt {
			minRtt = totalSamples[i]
		}
		if totalSamples[i] > maxRtt {
			maxRtt = totalSamples[i]
		}
	}
	nSamples := float64(len(totalSamples))
	jitter := 0.0
	if len(totalSamples) > 1 {
		var jSum float64
		for i := 1; i < len(totalSamples); i++ {
			jSum += math.Abs(totalSamples[i] - totalSamples[i-1])
		}
		jitter = jSum / float64(len(totalSamples)-1)
	}

	// 2. Download speedtest
	dlEndpoint := fmt.Sprintf("/api/proxy/%s/speedtest/download?bytes=%d", url.PathEscape(hostID), sizeBytes)
	dlURL, err := ResolveEndpointURL(c.Server, dlEndpoint, nil)
	if err != nil {
		return nil, err
	}
	dlCtx, dlCancel := context.WithTimeout(ctx, transferTimeout)
	dlReq, err := http.NewRequestWithContext(dlCtx, http.MethodGet, dlURL, nil)
	if err != nil {
		dlCancel()
		return nil, err
	}
	if c.Key != "" {
		dlReq.Header.Set("x-admin-key", c.Key)
	}
	dlStart := time.Now()
	dlResp, err := httpClient.Do(dlReq)
	if err != nil {
		dlCancel()
		return nil, err
	}
	if dlResp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(dlResp.Body)
		dlResp.Body.Close()
		dlCancel()
		return nil, fmt.Errorf("Download speedtest failed (%d): %s", dlResp.StatusCode, string(errBody))
	}

	var dlBytes int64
	buf := make([]byte, 32*1024)
	for {
		n, rErr := dlResp.Body.Read(buf)
		if n > 0 {
			dlBytes += int64(n)
			if opts.OnProgress != nil {
				sec := math.Max(0.001, time.Since(dlStart).Seconds())
				mbps := float64(dlBytes*8) / (sec * 1_000_000)
				opts.OnProgress("download", math.Min(1, float64(dlBytes)/float64(sizeBytes)), round2(mbps))
			}
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			dlResp.Body.Close()
			dlCancel()
			return nil, rErr
		}
	}
	dlResp.Body.Close()
	dlCancel()

	dlDurationMs := math.Max(1, float64(time.Since(dlStart).Nanoseconds())/1e6)
	dlDurationSec := dlDurationMs / 1000.0
	dlMbps := round2(float64(dlBytes*8) / (dlDurationSec * 1_000_000))
	dlMBPerSec := round2(float64(dlBytes) / (dlDurationSec * 1024 * 1024))

	// 3. Upload speedtest
	ulEndpoint := fmt.Sprintf("/api/proxy/%s/speedtest/upload", url.PathEscape(hostID))
	ulURL, err := ResolveEndpointURL(c.Server, ulEndpoint, nil)
	if err != nil {
		return nil, err
	}

	ulStart := time.Now()
	pr, pw := io.Pipe()
	go func() {
		pattern := make([]byte, 32*1024)
		_, _ = rand.Read(pattern)
		var sent int64
		var counter uint32
		for sent < sizeBytes {
			rem := sizeBytes - sent
			chunkLen := int64(len(pattern))
			if rem < chunkLen {
				chunkLen = rem
			}
			counter++
			v := binary.LittleEndian.Uint32(pattern[:4]) ^ counter
			binary.LittleEndian.PutUint32(pattern[:4], v)
			n, wErr := pw.Write(pattern[:chunkLen])
			sent += int64(n)
			if opts.OnProgress != nil && n > 0 {
				sec := math.Max(0.001, time.Since(ulStart).Seconds())
				mbps := float64(sent*8) / (sec * 1_000_000)
				opts.OnProgress("upload", math.Min(1, float64(sent)/float64(sizeBytes)), round2(mbps))
			}
			if wErr != nil {
				_ = pw.CloseWithError(wErr)
				return
			}
		}
		_ = pw.Close()
	}()

	ulCtx, ulCancel := context.WithTimeout(ctx, transferTimeout)
	ulReq, err := http.NewRequestWithContext(ulCtx, http.MethodPost, ulURL, pr)
	if err != nil {
		_ = pr.Close()
		ulCancel()
		return nil, err
	}
	ulReq.ContentLength = sizeBytes
	ulReq.Header.Set("Content-Type", "application/octet-stream")
	if c.Key != "" {
		ulReq.Header.Set("x-admin-key", c.Key)
	}
	ulResp, err := httpClient.Do(ulReq)
	if err != nil {
		ulCancel()
		return nil, err
	}
	ulErrBody, _ := io.ReadAll(ulResp.Body)
	ulResp.Body.Close()
	ulCancel()
	if ulResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Upload speedtest failed (%d): %s", ulResp.StatusCode, string(ulErrBody))
	}

	ulDurationMs := math.Max(1, float64(time.Since(ulStart).Nanoseconds())/1e6)
	ulDurationSec := ulDurationMs / 1000.0
	ulMbps := round2(float64(sizeBytes*8) / (ulDurationSec * 1_000_000))
	ulMBPerSec := round2(float64(sizeBytes) / (ulDurationSec * 1024 * 1024))

	// 4. Outbound target probes
	probeEndpoint := fmt.Sprintf("/api/proxy/%s/speedtest/probe", url.PathEscape(hostID))
	probeURL, err := ResolveEndpointURL(c.Server, probeEndpoint, nil)
	if err != nil {
		return nil, err
	}
	probePayload, _ := json.Marshal(map[string]any{"targets": opts.Targets})
	probeCtx, probeCancel := context.WithTimeout(ctx, controlTimeout)
	probeReq, err := http.NewRequestWithContext(probeCtx, http.MethodPost, probeURL, bytes.NewReader(probePayload))
	if err != nil {
		probeCancel()
		return nil, err
	}
	probeReq.Header.Set("Content-Type", "application/json")
	if c.Key != "" {
		probeReq.Header.Set("x-admin-key", c.Key)
	}
	probeResp, err := httpClient.Do(probeReq)
	var probes []TargetProbeResult
	if err == nil {
		rawProbe, _ := io.ReadAll(probeResp.Body)
		probeResp.Body.Close()
		if probeResp.StatusCode == http.StatusOK {
			var parsed struct {
				Results []TargetProbeResult `json:"results"`
			}
			if json.Unmarshal(rawProbe, &parsed) == nil {
				probes = parsed.Results
			}
		}
	}
	probeCancel()
	if probes == nil {
		probes = []TargetProbeResult{}
	}

	return &SpeedtestReport{
		HostID: hostID,
		Latency: SpeedtestLatency{
			Samples:           pingsCount,
			AvgTotalRttMs:     round2(sumTotal / nSamples),
			AvgHubAgentRttMs:  round2(sumHubAgent / nSamples),
			AvgClientHubRttMs: round2(sumClientHub / nSamples),
			MinRttMs:          round2(minRtt),
			MaxRttMs:          round2(maxRtt),
			JitterMs:          round2(jitter),
		},
		Download: SpeedtestTransfer{
			Bytes:      dlBytes,
			DurationMs: round2(dlDurationMs),
			Mbps:       dlMbps,
			MBPerSec:   dlMBPerSec,
		},
		Upload: SpeedtestTransfer{
			Bytes:      sizeBytes,
			DurationMs: round2(ulDurationMs),
			Mbps:       ulMbps,
			MBPerSec:   ulMBPerSec,
		},
		Probes: probes,
	}, nil
}

func RunForward(ctx context.Context, c *ClientEnv, node string, mappings []string, bind string) error {
	streams := c.streams()
	hostID, hostName, err := ResolveHost(ctx, c, node)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	if bind == "" {
		bind = "127.0.0.1"
	}

	specs := make([]PortForwardSpec, 0, len(mappings))
	for _, m := range mappings {
		spec, pErr := ParseForwardMapping(m, bind)
		if pErr != nil {
			return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", pErr)}
		}
		specs = append(specs, spec)
	}

	tunnel := NewTCPTunnelClient(c.Server, c.Key, hostID)
	fmt.Fprintf(streams.Out, "Connecting port forward tunnel to node %s (%s)...\n", hostName, hostID)
	if err := tunnel.Connect(ctx); err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}

	bound, closeAll, err := StartPortForwardListeners(ctx, tunnel, specs)
	if err != nil {
		_ = tunnel.Close()
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}

	for i, s := range specs {
		fmt.Fprintf(streams.Out, "Forwarding from %s -> %s:%d (via %s)\n", bound[i], s.RemoteHost, s.RemotePort, hostName)
	}

	<-ctx.Done()
	fmt.Fprintln(streams.Out, "\nClosing port forward listeners...")
	_ = closeAll()
	_ = tunnel.Close()
	return nil
}

func RunProxy(ctx context.Context, c *ClientEnv, node string, port int, bind string) error {
	streams := c.streams()
	hostID, hostName, err := ResolveHost(ctx, c, node)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	if port <= 0 {
		port = 1080
	}
	if bind == "" {
		bind = "127.0.0.1"
	}

	tunnel := NewTCPTunnelClient(c.Server, c.Key, hostID)
	fmt.Fprintf(streams.Out, "Connecting proxy tunnel to node %s (%s)...\n", hostName, hostID)
	if err := tunnel.Connect(ctx); err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}

	addr, closeFn, err := StartLocalHTTPProxyServer(ctx, tunnel, bind, port)
	if err != nil {
		_ = tunnel.Close()
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}

	fmt.Fprintf(streams.Out, "HTTP/HTTPS Proxy listening on %s (routing via node %s)\n", addr, hostName)
	fmt.Fprintf(streams.Out, "Example usage: export http_proxy=http://%s\n", addr)

	<-ctx.Done()
	fmt.Fprintln(streams.Out, "\nClosing local HTTP proxy server...")
	_ = closeFn()
	_ = tunnel.Close()
	return nil
}

func RunSpeedtest(ctx context.Context, c *ClientEnv, node string, sizeMB float64, pings int, targets []string, jsonOut bool) error {
	streams := c.streams()
	hostID, hostName, err := ResolveHost(ctx, c, node)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	if sizeMB <= 0 {
		sizeMB = 16
	}
	if pings <= 0 {
		pings = 5
	}
	sizeBytes := int64(math.Round(sizeMB * 1024 * 1024))

	if !jsonOut {
		fmt.Fprintf(streams.Out, "Starting speedtest benchmark on node %s (%s)...\n", hostName, hostID)
		fmt.Fprintf(streams.Out, "Parameters: pings=%d, payload=%.4g MB (%d bytes)\n", pings, sizeMB, sizeBytes)
	}

	var onProgress func(string, float64, float64)
	if !jsonOut && streams.IsTTY {
		onProgress = func(phase string, progress, mbps float64) {
			pct := int(math.Round(progress * 100))
			rate := ""
			if mbps > 0 {
				rate = fmt.Sprintf(" - %.1f Mbps", mbps)
			}
			fmt.Fprintf(streams.Out, "\r  [%s] %d%%%s   ", phase, pct, rate)
			if pct >= 100 {
				fmt.Fprintln(streams.Out)
			}
		}
	}

	report, err := RunSpeedtestBenchmark(ctx, c, hostID, SpeedtestOpts{
		SizeBytes:  sizeBytes,
		Pings:      pings,
		Targets:    targets,
		OnProgress: onProgress,
	})
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}

	if jsonOut {
		enc := json.NewEncoder(streams.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}

	fmt.Fprintln(streams.Out, "\n============================================================")
	fmt.Fprintf(streams.Out, " Speedtest Report: %s (%s)\n", hostName, hostID)
	fmt.Fprintln(streams.Out, "============================================================")
	fmt.Fprintf(streams.Out, "Latency & Jitter (%d samples):\n", report.Latency.Samples)
	fmt.Fprintf(
		streams.Out,
		"  Total RTT:    avg %.2f ms (min: %.2f ms, max: %.2f ms, jitter: %.2f ms)\n",
		report.Latency.AvgTotalRttMs, report.Latency.MinRttMs, report.Latency.MaxRttMs, report.Latency.JitterMs,
	)
	fmt.Fprintf(
		streams.Out,
		"  Segmented:    Client↔Hub: %.2f ms | Hub↔Agent: %.2f ms\n",
		report.Latency.AvgClientHubRttMs, report.Latency.AvgHubAgentRttMs,
	)
	fmt.Fprintln(streams.Out, "Bandwidth:")
	fmt.Fprintf(
		streams.Out,
		"  Download:     %.2f Mbps (%.2f MB/s) [%.1f MB in %.2fs]\n",
		report.Download.Mbps, report.Download.MBPerSec, float64(report.Download.Bytes)/(1024*1024), report.Download.DurationMs/1000,
	)
	fmt.Fprintf(
		streams.Out,
		"  Upload:       %.2f Mbps (%.2f MB/s) [%.1f MB in %.2fs]\n",
		report.Upload.Mbps, report.Upload.MBPerSec, float64(report.Upload.Bytes)/(1024*1024), report.Upload.DurationMs/1000,
	)
	if len(report.Probes) > 0 {
		fmt.Fprintln(streams.Out, "Outbound Connectivity Probes:")
		for _, p := range report.Probes {
			statusStr := fmt.Sprintf("[✗] %s", p.Error)
			if p.Error == "" {
				statusStr = "[✗] Failed"
			}
			if p.OK {
				code := p.StatusCode
				if code == 0 {
					code = 200
				}
				statusStr = fmt.Sprintf("[✓] %d OK", code)
			}
			fmt.Fprintf(streams.Out, "  %s %d ms  %s\n", padRight(statusStr, 20), p.LatencyMs, p.URL)
		}
	}
	fmt.Fprintln(streams.Out, "============================================================")
	fmt.Fprintln(streams.Out)
	return nil
}
