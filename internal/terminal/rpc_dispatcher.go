package terminal

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

type rpcEntry struct {
	hostID string
	ch     chan map[string]any
	timer  *time.Timer
}

type RPCDispatcher struct {
	mu      sync.Mutex
	fileRPC map[string]*rpcEntry
	cmdRPC  map[string]*rpcEntry
}

func NewRPCDispatcher() *RPCDispatcher {
	return &RPCDispatcher{
		fileRPC: make(map[string]*rpcEntry),
		cmdRPC:  make(map[string]*rpcEntry),
	}
}

func randomReqID(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%d-%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

func (d *RPCDispatcher) CreateFileRPC(hostID string, timeout time.Duration) (string, <-chan map[string]any, func()) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	reqID := randomReqID("rpc")
	return d.create(d.fileRPC, reqID, hostID, timeout, fmt.Sprintf("Agent file request timed out (%ds)", int(timeout.Seconds())))
}

func (d *RPCDispatcher) CreateCmdRPC(hostID string, timeout time.Duration) (string, <-chan map[string]any, func()) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	reqID := randomReqID("cmd")
	return d.create(d.cmdRPC, reqID, hostID, timeout, fmt.Sprintf("Agent command RPC request timed out (%ds)", int(timeout.Seconds())))
}

func (d *RPCDispatcher) create(m map[string]*rpcEntry, reqID, hostID string, timeout time.Duration, timeoutMsg string) (string, <-chan map[string]any, func()) {
	ch := make(chan map[string]any, 1)
	entry := &rpcEntry{
		hostID: hostID,
		ch:     ch,
	}
	d.mu.Lock()
	m[reqID] = entry
	entry.timer = time.AfterFunc(timeout, func() {
		d.mu.Lock()
		cur, ok := m[reqID]
		if ok && cur == entry {
			delete(m, reqID)
		}
		d.mu.Unlock()
		if ok && cur == entry {
			select {
			case ch <- map[string]any{"success": false, "error": timeoutMsg}:
			default:
			}
		}
	})
	d.mu.Unlock()

	cancel := func() {
		d.mu.Lock()
		cur, ok := m[reqID]
		if ok && cur == entry {
			delete(m, reqID)
			if cur.timer != nil {
				cur.timer.Stop()
			}
		}
		d.mu.Unlock()
	}
	return reqID, ch, cancel
}

func (d *RPCDispatcher) ResolveFileRPC(resp map[string]any) {
	d.resolve(d.fileRPC, resp)
}

func (d *RPCDispatcher) ResolveCmdRPC(resp map[string]any) {
	d.resolve(d.cmdRPC, resp)
}

func (d *RPCDispatcher) resolve(m map[string]*rpcEntry, resp map[string]any) {
	if resp == nil {
		return
	}
	reqID, _ := resp["reqId"].(string)
	if reqID == "" {
		return
	}
	d.mu.Lock()
	entry, ok := m[reqID]
	if ok {
		delete(m, reqID)
		if entry.timer != nil {
			entry.timer.Stop()
		}
	}
	d.mu.Unlock()

	if ok && entry != nil {
		select {
		case entry.ch <- resp:
		default:
		}
	}
}

func (d *RPCDispatcher) CancelForHost(hostID, reason string) {
	if reason == "" {
		reason = fmt.Sprintf("Agent %s reconnected; previous RPC cancelled", hostID)
	}
	var toNotify []*rpcEntry
	d.mu.Lock()
	for reqID, entry := range d.fileRPC {
		if entry.hostID == hostID {
			delete(d.fileRPC, reqID)
			if entry.timer != nil {
				entry.timer.Stop()
			}
			toNotify = append(toNotify, entry)
		}
	}
	for reqID, entry := range d.cmdRPC {
		if entry.hostID == hostID {
			delete(d.cmdRPC, reqID)
			if entry.timer != nil {
				entry.timer.Stop()
			}
			toNotify = append(toNotify, entry)
		}
	}
	d.mu.Unlock()

	for _, entry := range toNotify {
		select {
		case entry.ch <- map[string]any{"success": false, "error": reason}:
		default:
		}
	}
}

func (d *RPCDispatcher) PendingCount() (fileCount, cmdCount int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.fileRPC), len(d.cmdRPC)
}
