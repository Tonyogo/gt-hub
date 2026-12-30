package protocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
)

const ProtocolVersion = 2

const (
	DefaultProxyChunkBytes = 32 * 1024
	MaxProxyChunkBytes     = 64 * 1024
)

const (
	MsgStreamInput      byte = 0x01
	MsgStreamOutput     byte = 0x02
	MsgTerminalRaw      byte = 0x03
	MsgHistorySync      byte = 0x04
	MsgProxyHTTPReqBody byte = 0x05
	MsgProxyHTTPResBody byte = 0x06
	MsgProxyTCPData     byte = 0x07
	MsgControlJSON      byte = 0x08
	MsgFileChunkReq     byte = 0x09
	MsgFileChunkRes     byte = 0x0a
)

const (
	WSPrefixJSON = "JSON:"
	WSPrefixPing = "PING"
	WSPrefixPong = "PONG"
)

type BinaryPacket struct {
	MsgType byte
	ID      string
	Payload []byte
	Raw     []byte // Full wire frame backing buf (zero-copy view set by DecodeBinaryPacket)
}

type BinaryJSONBufferPacket struct {
	MsgType byte
	ID      string
	Meta    map[string]any
	RawData []byte
}

type ControlJSONEnvelope struct {
	ID      string
	Control map[string]any
}

type Capabilities struct {
	ProtocolVersion   int  `json:"protocolVersion"`
	BinaryControl     bool `json:"binaryControl"`
	BinaryFile        bool `json:"binaryFile"`
	FramedTerminal    bool `json:"framedTerminal"`
	StdinEOF          bool `json:"stdinEof"`
	BinaryExec        bool `json:"binaryExec"`
	ProxyDataChannels bool `json:"proxyDataChannels"`
	MaxProxyChunk     int  `json:"maxProxyChunk"`
}

var ValidControlTypes = map[string]struct{}{
	"ping":                 {},
	"pong":                 {},
	"registered":           {},
	"rejected":             {},
	"meta":                 {},
	"status":               {},
	"resize":               {},
	"reset":                {},
	"pane_close":           {},
	"pane_exit":            {},
	"agent_offline":        {},
	"history_req":          {},
	"history_sync":         {},
	"file_rpc":             {},
	"file_rpc_res":         {},
	"cmd_exec":             {},
	"cmd_exec_res":         {},
	"cmd_task_finished":    {},
	"cmd_stream_input":     {},
	"cmd_stream_data":      {},
	"cmd_stream_resize":    {},
	"cmd_stream_kill":      {},
	"cmd_stream_exit":      {},
	"cmd_stream_eof":       {},
	"exec_start":           {},
	"exec_started":         {},
	"exec_exit":            {},
	"exec_stdin_eof":       {},
	"exec_kill":            {},
	"exec_error":           {},
	"cron_sync":            {},
	"cron_sync_res":        {},
	"cron_trigger":         {},
	"cron_trigger_res":     {},
	"cron_report":          {},
	"cron_list":            {},
	"cron_list_res":        {},
	"cron_history":         {},
	"cron_history_res":     {},
	"cron_error":           {},
	"task_action":          {},
	"proxy_http_start":     {},
	"proxy_http_req_end":   {},
	"proxy_http_abort":     {},
	"proxy_http_pause":     {},
	"proxy_http_resume":    {},
	"proxy_http_headers":     {},
	"proxy_http_res_headers": {},
	"proxy_http_end":       {},
	"proxy_tcp_connect":    {},
	"proxy_tcp_connected":  {},
	"proxy_tcp_close":      {},
	"proxy_list_ports":     {},
	"proxy_list_ports_res": {},
	"proxy_net_ping":       {},
	"proxy_net_ping_res":   {},
	"proxy_net_probe":      {},
	"proxy_net_probe_res":  {},
}

func ClampPacketID(id string) string {
	b := []byte(id)
	if len(b) <= 255 {
		return id
	}
	return string(b[:255])
}

func EncodeBinaryPacket(msgType byte, id string, payload []byte) ([]byte, error) {
	idBytes := []byte(id)
	if len(idBytes) > 255 {
		return nil, fmt.Errorf("binary packet id length exceeds 255 bytes: %q", id)
	}
	pkt := make([]byte, 2+len(idBytes)+len(payload))
	pkt[0] = msgType
	pkt[1] = byte(len(idBytes))
	copy(pkt[2:], idBytes)
	copy(pkt[2+len(idBytes):], payload)
	return pkt, nil
}

func DecodeBinaryPacket(buf []byte) (BinaryPacket, bool) {
	if len(buf) < 2 {
		return BinaryPacket{}, false
	}
	msgType := buf[0]
	idLen := int(buf[1])
	if len(buf) < 2+idLen {
		return BinaryPacket{}, false
	}
	id := string(buf[2 : 2+idLen])
	payload := buf[2+idLen:]
	return BinaryPacket{
		MsgType: msgType,
		ID:      id,
		Payload: payload,
		Raw:     buf,
	}, true
}

func EncodeBinaryJSONBufferPacket(msgType byte, id string, meta map[string]any, rawData []byte) ([]byte, error) {
	idBytes := []byte(id)
	if len(idBytes) > 255 {
		return nil, fmt.Errorf("binary packet id length exceeds 255 bytes: %q", id)
	}
	if meta == nil {
		meta = map[string]any{}
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	pkt := make([]byte, 2+len(idBytes)+4+len(metaBytes)+len(rawData))
	pkt[0] = msgType
	pkt[1] = byte(len(idBytes))
	copy(pkt[2:], idBytes)
	binary.BigEndian.PutUint32(pkt[2+len(idBytes):], uint32(len(metaBytes)))
	copy(pkt[2+len(idBytes)+4:], metaBytes)
	copy(pkt[2+len(idBytes)+4+len(metaBytes):], rawData)
	return pkt, nil
}

func DecodeBinaryJSONBufferPacket(buf []byte) (BinaryJSONBufferPacket, bool) {
	pkt, ok := DecodeBinaryPacket(buf)
	if !ok || len(pkt.Payload) < 4 {
		return BinaryJSONBufferPacket{}, false
	}
	metaLen := binary.BigEndian.Uint32(pkt.Payload[:4])
	rem := uint64(len(pkt.Payload) - 4)
	if uint64(metaLen) > rem {
		return BinaryJSONBufferPacket{}, false
	}
	metaSlice := pkt.Payload[4 : 4+int(metaLen)]
	var meta map[string]any
	if err := json.Unmarshal(metaSlice, &meta); err != nil || meta == nil {
		return BinaryJSONBufferPacket{}, false
	}
	rawData := pkt.Payload[4+int(metaLen):]
	return BinaryJSONBufferPacket{
		MsgType: pkt.MsgType,
		ID:      pkt.ID,
		Meta:    meta,
		RawData: rawData,
	}, true
}

func ShouldPrioritizeControlType(typ string) bool {
	switch typ {
	case "", "file_rpc", "file_rpc_res", "proxy_http_end", "proxy_http_req_end", "proxy_tcp_close":
		return false
	default:
		return true
	}
}

func IsValidControlPayload(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	typ, ok := obj["type"].(string)
	if !ok || typ == "" {
		return false
	}
	_, valid := ValidControlTypes[typ]
	return valid
}

func EncodeControlJSONPacket(control map[string]any, id string) ([]byte, error) {
	if control == nil {
		return nil, errors.New("control payload cannot be nil")
	}
	jsonBytes, err := json.Marshal(control)
	if err != nil {
		return nil, err
	}
	return EncodeBinaryPacket(MsgControlJSON, id, jsonBytes)
}

func DecodeControlJSONPacket(buf []byte) (map[string]any, bool) {
	env, ok := DecodeControlJSONPacketEnvelope(buf)
	if !ok {
		return nil, false
	}
	return env.Control, true
}

func DecodeControlJSONPacketEnvelope(buf []byte) (ControlJSONEnvelope, bool) {
	pkt, ok := DecodeBinaryPacket(buf)
	if !ok || pkt.MsgType != MsgControlJSON {
		return ControlJSONEnvelope{}, false
	}
	var parsed map[string]any
	if err := json.Unmarshal(pkt.Payload, &parsed); err != nil {
		return ControlJSONEnvelope{}, false
	}
	if !IsValidControlPayload(parsed) {
		return ControlJSONEnvelope{}, false
	}
	return ControlJSONEnvelope{
		ID:      pkt.ID,
		Control: parsed,
	}, true
}

func NegotiateCapabilities(q url.Values) Capabilities {
	parseBool := func(key string) bool {
		val := q.Get(key)
		return val == "1" || val == "true"
	}
	rawVer, err := strconv.Atoi(q.Get("protocolVersion"))
	protocolVersion := 1
	if err == nil && rawVer >= 1 {
		if rawVer > ProtocolVersion {
			protocolVersion = ProtocolVersion
		} else {
			protocolVersion = rawVer
		}
	}
	maxProxyChunk := 32768
	if rawChunk, err := strconv.Atoi(q.Get("maxProxyChunk")); err == nil {
		if rawChunk < 32768 {
			maxProxyChunk = 32768
		} else if rawChunk > 65536 {
			maxProxyChunk = 65536
		} else {
			maxProxyChunk = rawChunk
		}
	}
	return Capabilities{
		ProtocolVersion:   protocolVersion,
		BinaryControl:     parseBool("binaryControl"),
		BinaryFile:        parseBool("binaryFile"),
		FramedTerminal:    parseBool("framedTerminal"),
		StdinEOF:          protocolVersion >= 2 || parseBool("stdinEof"),
		BinaryExec:        protocolVersion >= 2 || parseBool("binaryExec"),
		ProxyDataChannels: parseBool("proxyDataChannels"),
		MaxProxyChunk:     maxProxyChunk,
	}
}
