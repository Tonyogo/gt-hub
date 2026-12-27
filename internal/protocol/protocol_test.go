package protocol

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type protocolVectors struct {
	BinaryPacket struct {
		MsgType     byte   `json:"msgType"`
		ID          string `json:"id"`
		PayloadUtf8 string `json:"payloadUtf8"`
		ExpectedHex string `json:"expectedHex"`
	} `json:"binary_packet"`
	BinaryPacketRaw struct {
		MsgType     byte   `json:"msgType"`
		ID          string `json:"id"`
		PayloadHex  string `json:"payloadHex"`
		ExpectedHex string `json:"expectedHex"`
	} `json:"binary_packet_raw"`
	FileChunkRes struct {
		MsgType     byte           `json:"msgType"`
		ID          string         `json:"id"`
		Meta        map[string]any `json:"meta"`
		RawDataHex  string         `json:"rawDataHex"`
		ExpectedHex string         `json:"expectedHex"`
	} `json:"file_chunk_res"`
	ControlJSON struct {
		MsgType     byte           `json:"msgType"`
		ID          string         `json:"id"`
		Control     map[string]any `json:"control"`
		ExpectedHex string         `json:"expectedHex"`
	} `json:"control_json"`
}

func TestSharedProtocolVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol_vectors.json"))
	if err != nil {
		t.Fatalf("read vectors: %v", err)
	}
	var v protocolVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("unmarshal vectors: %v", err)
	}

	// 1. binary_packet
	want1, _ := hex.DecodeString(v.BinaryPacket.ExpectedHex)
	got1, err := EncodeBinaryPacket(v.BinaryPacket.MsgType, v.BinaryPacket.ID, []byte(v.BinaryPacket.PayloadUtf8))
	if err != nil {
		t.Fatalf("EncodeBinaryPacket: %v", err)
	}
	if !bytes.Equal(got1, want1) {
		t.Fatalf("binary_packet encode = %x, want %x", got1, want1)
	}
	dec1, ok := DecodeBinaryPacket(want1)
	if !ok || dec1.MsgType != v.BinaryPacket.MsgType || dec1.ID != v.BinaryPacket.ID || string(dec1.Payload) != v.BinaryPacket.PayloadUtf8 {
		t.Fatalf("binary_packet decode = %+v, ok=%v", dec1, ok)
	}

	// 2. binary_packet_raw
	want2, _ := hex.DecodeString(v.BinaryPacketRaw.ExpectedHex)
	rawPayload2, _ := hex.DecodeString(v.BinaryPacketRaw.PayloadHex)
	got2, err := EncodeBinaryPacket(v.BinaryPacketRaw.MsgType, v.BinaryPacketRaw.ID, rawPayload2)
	if err != nil {
		t.Fatalf("EncodeBinaryPacket raw: %v", err)
	}
	if !bytes.Equal(got2, want2) {
		t.Fatalf("binary_packet_raw encode = %x, want %x", got2, want2)
	}
	dec2, ok := DecodeBinaryPacket(want2)
	if !ok || dec2.MsgType != v.BinaryPacketRaw.MsgType || dec2.ID != v.BinaryPacketRaw.ID || !bytes.Equal(dec2.Payload, rawPayload2) {
		t.Fatalf("binary_packet_raw decode = %+v, ok=%v", dec2, ok)
	}

	// 3. file_chunk_res
	want3, _ := hex.DecodeString(v.FileChunkRes.ExpectedHex)
	rawData3, _ := hex.DecodeString(v.FileChunkRes.RawDataHex)
	got3, err := EncodeBinaryJSONBufferPacket(v.FileChunkRes.MsgType, v.FileChunkRes.ID, v.FileChunkRes.Meta, rawData3)
	if err != nil {
		t.Fatalf("EncodeBinaryJSONBufferPacket: %v", err)
	}
	if !bytes.Equal(got3, want3) {
		t.Fatalf("file_chunk_res encode = %x, want %x", got3, want3)
	}
	dec3, ok := DecodeBinaryJSONBufferPacket(want3)
	if !ok || dec3.MsgType != v.FileChunkRes.MsgType || dec3.ID != v.FileChunkRes.ID || !bytes.Equal(dec3.RawData, rawData3) {
		t.Fatalf("file_chunk_res decode = %+v, ok=%v", dec3, ok)
	}
	if dec3.Meta["offset"] != float64(0) || dec3.Meta["ok"] != true {
		t.Fatalf("file_chunk_res meta = %+v", dec3.Meta)
	}

	// 4. control_json
	want4, _ := hex.DecodeString(v.ControlJSON.ExpectedHex)
	got4, err := EncodeControlJSONPacket(v.ControlJSON.Control, v.ControlJSON.ID)
	if err != nil {
		t.Fatalf("EncodeControlJSONPacket: %v", err)
	}
	if !bytes.Equal(got4, want4) {
		t.Fatalf("control_json encode = %x, want %x", got4, want4)
	}
	dec4, ok := DecodeControlJSONPacket(want4)
	if !ok || dec4["type"] != "ping" {
		t.Fatalf("control_json decode = %+v, ok=%v", dec4, ok)
	}
	env4, ok := DecodeControlJSONPacketEnvelope(want4)
	if !ok || env4.ID != v.ControlJSON.ID || env4.Control["type"] != "ping" {
		t.Fatalf("control_json envelope = %+v, ok=%v", env4, ok)
	}
}

func TestBinaryPacketEdgeCases(t *testing.T) {
	longID := strings.Repeat("a", 256)
	if _, err := EncodeBinaryPacket(MsgStreamInput, longID, []byte("x")); err == nil {
		t.Fatal("expected error for id > 255 bytes")
	}
	if got := ClampPacketID(strings.Repeat("b", 300)); len(got) != 255 {
		t.Fatalf("ClampPacketID len = %d, want 255", len(got))
	}

	if _, ok := DecodeBinaryPacket(nil); ok {
		t.Fatal("expected false for nil")
	}
	if _, ok := DecodeBinaryPacket([]byte{0x01}); ok {
		t.Fatal("expected false for 1-byte slice")
	}
	if _, ok := DecodeBinaryPacket([]byte{0x01, 10, 'a', 'b', 'c'}); ok {
		t.Fatal("expected false for truncated id")
	}

	// DecodeBinaryJSONBufferPacket edge cases
	pktShort, _ := EncodeBinaryPacket(MsgFileChunkReq, "1", []byte{0, 0, 1})
	if _, ok := DecodeBinaryJSONBufferPacket(pktShort); ok {
		t.Fatal("expected false for payload < 4")
	}
	// Overflow / huge metaLen = 0xffffffff
	pktHuge, _ := EncodeBinaryPacket(MsgFileChunkReq, "1", []byte{0xff, 0xff, 0xff, 0xff, '{', '}'})
	if _, ok := DecodeBinaryJSONBufferPacket(pktHuge); ok {
		t.Fatal("expected false for metaLen > remaining")
	}
	// Invalid JSON
	pktBadJSON, _ := EncodeBinaryPacket(MsgFileChunkReq, "1", []byte{0, 0, 0, 3, '{', 'x', '}'})
	if _, ok := DecodeBinaryJSONBufferPacket(pktBadJSON); ok {
		t.Fatal("expected false for invalid JSON")
	}
	// Non-object JSON (array)
	pktArrJSON, _ := EncodeBinaryPacket(MsgFileChunkReq, "1", []byte{0, 0, 0, 2, '[', ']'})
	if _, ok := DecodeBinaryJSONBufferPacket(pktArrJSON); ok {
		t.Fatal("expected false for JSON array")
	}
}

func TestShouldPrioritizeControlType(t *testing.T) {
	high := []string{
		"ping", "pong", "registered", "rejected", "meta", "status",
		"resize", "reset", "pane_close", "pane_exit", "agent_offline",
		"history_req", "history_sync",
		"cmd_exec", "cmd_exec_res", "cmd_task_finished",
		"cmd_stream_input", "cmd_stream_data", "cmd_stream_resize", "cmd_stream_kill", "cmd_stream_exit", "cmd_stream_eof",
		"exec_start", "exec_started", "exec_exit", "exec_stdin_eof", "exec_kill", "exec_error",
		"cron_sync", "cron_sync_res", "cron_trigger", "cron_trigger_res", "cron_report", "cron_list", "cron_list_res", "cron_history", "cron_history_res", "cron_error",
		"proxy_http_start", "proxy_http_headers", "proxy_http_pause", "proxy_http_resume", "proxy_http_abort",
		"proxy_tcp_connect", "proxy_tcp_connected",
		"proxy_list_ports", "proxy_list_ports_res", "proxy_net_ping", "proxy_net_ping_res", "proxy_net_probe", "proxy_net_probe_res",
	}
	for _, typ := range high {
		if !ShouldPrioritizeControlType(typ) {
			t.Fatalf("expected ShouldPrioritizeControlType(%q) = true", typ)
		}
	}

	normal := []string{
		"",
		"file_rpc",
		"file_rpc_res",
		"proxy_http_end",
		"proxy_http_req_end",
		"proxy_tcp_close",
	}
	for _, typ := range normal {
		if ShouldPrioritizeControlType(typ) {
			t.Fatalf("expected ShouldPrioritizeControlType(%q) = false", typ)
		}
	}
}

func TestIsValidControlPayload(t *testing.T) {
	for _, typ := range []string{"ping", "proxy_net_probe_res", "cron_sync_res"} {
		if !IsValidControlPayload(map[string]any{"type": typ}) {
			t.Fatalf("expected valid control type %q", typ)
		}
	}
	for _, obj := range []map[string]any{
		nil,
		{},
		{"type": 123},
		{"type": "unknown_control_type"},
	} {
		if IsValidControlPayload(obj) {
			t.Fatalf("expected invalid control payload for %+v", obj)
		}
	}
}

func TestNegotiateCapabilities(t *testing.T) {
	q := url.Values{
		"protocolVersion":   {"99"},
		"binaryControl":     {"1"},
		"binaryFile":        {"true"},
		"framedTerminal":    {"1"},
		"proxyDataChannels": {"true"},
		"maxProxyChunk":     {"100000"},
	}
	caps := NegotiateCapabilities(q)
	if caps.ProtocolVersion != 2 {
		t.Fatalf("ProtocolVersion = %d, want 2", caps.ProtocolVersion)
	}
	if !caps.BinaryControl || !caps.BinaryFile || !caps.FramedTerminal || !caps.StdinEOF || !caps.BinaryExec || !caps.ProxyDataChannels {
		t.Fatalf("unexpected caps: %+v", caps)
	}
	if caps.MaxProxyChunk != 65536 {
		t.Fatalf("MaxProxyChunk = %d, want 65536", caps.MaxProxyChunk)
	}

	qDefault := url.Values{}
	capsDefault := NegotiateCapabilities(qDefault)
	if capsDefault.ProtocolVersion != 1 || capsDefault.MaxProxyChunk != 32768 || capsDefault.StdinEOF || capsDefault.BinaryExec {
		t.Fatalf("unexpected default caps: %+v", capsDefault)
	}
}

func TestWebSocketWrapperRoundTrip(t *testing.T) {
	for _, deflate := range []bool{true, false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := Accept(w, r, deflate)
			if err != nil {
				t.Errorf("Accept(deflate=%v): %v", deflate, err)
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "done")
			caps := conn.Caps()
			caps.BinaryControl = true
			conn.SetCaps(caps)

			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()

			// Read text control (v1)
			isBin, data, err := conn.ReadMessage(ctx)
			if err != nil || isBin || string(data) != `JSON:{"type":"ping"}` {
				t.Errorf("read1 isBin=%v data=%q err=%v", isBin, string(data), err)
				return
			}

			// Read binary > 2KB
			isBin, data, err = conn.ReadMessage(ctx)
			if err != nil || !isBin || len(data) != 3000 {
				t.Errorf("read2 isBin=%v len=%d err=%v", isBin, len(data), err)
				return
			}

			// Send binary control back
			if err := conn.SendControl(ctx, map[string]any{"type": "pong"}, "srv-1"); err != nil {
				t.Errorf("SendControl: %v", err)
			}
		}))

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		clientConn, _, err := Dial(ctx, wsURL, nil, deflate)
		if err != nil {
			cancel()
			srv.Close()
			t.Fatalf("Dial(deflate=%v): %v", deflate, err)
		}

		// BinaryControl == false -> emits JSON:{...}
		if err := clientConn.SendControl(ctx, map[string]any{"type": "ping"}, "c-1"); err != nil {
			t.Fatalf("client SendControl: %v", err)
		}
		large := bytes.Repeat([]byte("A"), 3000)
		if err := clientConn.SendBinary(ctx, large); err != nil {
			t.Fatalf("client SendBinary: %v", err)
		}

		isBin, data, err := clientConn.ReadMessage(ctx)
		if err != nil || !isBin {
			t.Fatalf("client ReadMessage isBin=%v err=%v", isBin, err)
		}
		env, ok := DecodeControlJSONPacketEnvelope(data)
		if !ok || env.ID != "srv-1" || env.Control["type"] != "pong" {
			t.Fatalf("unexpected envelope: %+v ok=%v", env, ok)
		}

		clientConn.Close(websocket.StatusNormalClosure, "bye")
		cancel()
		srv.Close()
	}
}

func TestConnCapsConcurrentAccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := Accept(w, r, false)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		for {
			if _, _, err := conn.ReadMessage(ctx); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := Dial(context.Background(), wsURL, nil, false)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			conn.SetCaps(Capabilities{BinaryControl: i%2 == 0, BinaryFile: i%3 == 0, FramedTerminal: i%5 == 0, ProtocolVersion: 2})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = conn.Caps()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_ = conn.SendControl(context.Background(), map[string]any{"type": "ping", "i": i}, "id1")
		}
	}()
	wg.Wait()
}
