package protocol

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const defaultWSReadLimit = 16 * 1024 * 1024

type Conn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex

	capsMu sync.RWMutex
	caps   Capabilities
}

func compressionMode(deflate bool) websocket.CompressionMode {
	if deflate {
		return websocket.CompressionNoContextTakeover
	}
	return websocket.CompressionDisabled
}

func Dial(ctx context.Context, rawURL string, headers http.Header, deflate bool) (*Conn, *http.Response, error) {
	opts := &websocket.DialOptions{
		HTTPHeader:           headers,
		CompressionMode:      compressionMode(deflate),
		CompressionThreshold: 1024,
	}
	ws, resp, err := websocket.Dial(ctx, rawURL, opts)
	if err != nil {
		return nil, resp, err
	}
	ws.SetReadLimit(defaultWSReadLimit)
	return &Conn{
		ws:   ws,
		caps: Capabilities{ProtocolVersion: 1},
	}, resp, nil
}

func Accept(w http.ResponseWriter, r *http.Request, deflate bool) (*Conn, error) {
	opts := &websocket.AcceptOptions{
		InsecureSkipVerify:   true,
		CompressionMode:      compressionMode(deflate),
		CompressionThreshold: 1024,
	}
	ws, err := websocket.Accept(w, r, opts)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(defaultWSReadLimit)
	return &Conn{
		ws:   ws,
		caps: Capabilities{ProtocolVersion: 1},
	}, nil
}

func (c *Conn) Caps() Capabilities {
	c.capsMu.RLock()
	caps := c.caps
	c.capsMu.RUnlock()
	return caps
}

func (c *Conn) SetCaps(caps Capabilities) {
	c.capsMu.Lock()
	c.caps = caps
	c.capsMu.Unlock()
}

func (c *Conn) SendControl(ctx context.Context, payload map[string]any, id string) error {
	if c.Caps().BinaryControl {
		safeID := ClampPacketID(id)
		pkt, err := EncodeControlJSONPacket(payload, safeID)
		if err != nil {
			return err
		}
		return c.SendBinary(ctx, pkt)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return c.SendText(ctx, WSPrefixJSON+string(raw))
}

func (c *Conn) SendBinary(ctx context.Context, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.ws.Write(ctx, websocket.MessageBinary, payload)
}

func (c *Conn) SendText(ctx context.Context, text string) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.ws.Write(ctx, websocket.MessageText, []byte(text))
}

func (c *Conn) SendTextBytes(ctx context.Context, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.ws.Write(ctx, websocket.MessageText, payload)
}

// WriteWatchdog enforces a per-write deadline for a single-writer goroutine
// without allocating a context.WithTimeout on every frame.
type WriteWatchdog struct {
	timeout    time.Duration
	onFire     func()
	timer      *time.Timer
	deadlineNs atomic.Int64
}

func NewWriteWatchdog(timeout time.Duration, onFire func()) *WriteWatchdog {
	return &WriteWatchdog{timeout: timeout, onFire: onFire}
}

func (wd *WriteWatchdog) fire() {
	d := wd.deadlineNs.Load()
	if d > 0 && time.Now().UnixNano() >= d && wd.onFire != nil {
		wd.onFire()
	}
}

func (wd *WriteWatchdog) Arm() {
	if wd == nil || wd.timeout <= 0 {
		return
	}
	wd.deadlineNs.Store(time.Now().Add(wd.timeout).UnixNano())
	if wd.timer == nil {
		wd.timer = time.AfterFunc(wd.timeout, wd.fire)
		return
	}
	wd.timer.Reset(wd.timeout)
}

func (wd *WriteWatchdog) Disarm() {
	if wd == nil {
		return
	}
	wd.deadlineNs.Store(0)
	if wd.timer != nil {
		wd.timer.Stop()
	}
}

func (c *Conn) ReadMessage(ctx context.Context) (bool, []byte, error) {
	typ, data, err := c.ws.Read(ctx)
	if err != nil {
		return false, nil, err
	}
	return typ == websocket.MessageBinary, data, nil
}

func (c *Conn) Close(code websocket.StatusCode, reason string) error {
	return c.ws.Close(code, reason)
}

func (c *Conn) CloseNow() error {
	return c.ws.CloseNow()
}
