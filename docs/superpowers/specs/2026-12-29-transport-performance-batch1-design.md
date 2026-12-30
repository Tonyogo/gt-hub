# Design Spec: Transport Pipeline Performance Optimization (Batch 1)

- **Date:** 2026-12-29
- **Status:** Draft (Approved Plan — Ready for Implementation)
- **Category:** Architecture / Performance & Networking
- **Target Scope:** Batch 1 — Zero-wire-breakage, zero-new-dependency hot-path optimizations across `internal/{protocol,server,terminal,agent,client}` (5 staged PRs/commits: B1–B5).

---

## 1. Intent, Scope & Compatibility Contract

### 1.1 Background & Problem Statement

Following the Go single-binary rewrite (`go1.26`), `gt-hub` already implements several foundational transport optimizations: Protocol v2 binary framing (`0x01..0x0a`), 4 uncompressed `agent-data-ws` channels per agent, dual-priority `AsyncWriter` queues, cached agent file handles, and TUI DEC 2026 batching.

A full-path audit of the Go transport pipeline (`protocol`, `server/ws`, `terminal`, `agent`, `client`) reveals five remaining high-impact bottlenecks on the data plane that throttle throughput, amplify CPU/GC overhead, and cause stop-and-go latency jitter — all fixable **without changing any wire protocol or frontend code**:

1. **Unintended upstream gzip decompression in Agent HTTP Proxy:** `newProxyHTTPTransport` leaves `http.Transport.DisableCompression` at its default `false`. Go transparently injects `Accept-Encoding: gzip` when absent and decompresses upstream gzip responses inside the Agent, inflating tunneled HTTP payload size by 3×–5× while wasting Agent CPU.
2. **Per-chunk `gzip` allocator churn & redundant compression probes:** `file_service.go` and `file_rpc.go` construct fresh `gzip.NewWriterLevel` / `gzip.NewReader` instances for every 512 KiB chunk (~300 KiB+ heap allocation per writer). In addition, `UploadChunk` repeats a 16 KiB compression probe on every chunk of incompressible extensionless files, and `extractStreamChunk` re-compresses already-skipped incompressible chunks when `preferGzipPassthrough=true`.
3. **5–7× redundant copies & `AsyncWriter` hot-path allocations:** Every 32–64 KiB binary frame is deep-copied at read, packet encoding, `AsyncWriter.Enqueue*`, Hub re-encoding (Agent → CLI), and text conversions. Meanwhile, `AsyncWriter` uses `slice[1:]` dequeueing, unconditionally registers `context.AfterFunc` on the fast path of `EnqueueWait`, broadcasts `spaceCond` on every single frame, and allocates a fresh `context.WithTimeout` timer per frame in `WriteFn`.
4. **Polling-sleep backpressure, per-chunk `Flush()`, and undersized HTTP flow-control window on Hub Proxy:** Hub HTTP request body uploads spin on `time.Sleep(5ms)` and CONNECT tunnels spin on a `10ms` timer loop when hitting `proxyHighWaterMarkBytes`. HTTP responses call `flusher.Flush()` after every single 32–64 KiB chunk, and `httpDownstreamPauseBytes = 256 KiB` starves high-BDP links (e.g. 50 ms RTT × 100 Mbps = 625 KiB BDP).
5. **Global exclusive mutex contention & string key allocations in `ProxyBridge`:** A single `sync.Mutex` (`pb.mu`) serializes every incoming/outgoing proxy packet across all hosts and streams, while `tcpStreamKey` allocates `hostID + "\x00" + streamID` on every lookup. Two small adjacent issues also hurt latency: `proxy-ws` enables server-side `deflate=true` and CLI local port-forward/proxy listeners omit `SetNoDelay(true)`.

### 1.2 Scope

#### In Scope (Batch 1: B1–B5)
- **B1:** Disable automatic gzip decompression in Agent HTTP proxy `http.Transport` (`DisableCompression: true`).
- **B2:** Pool `gzip.Writer` / `gzip.Reader` via `sync.Pool` in `internal/protocol/gzip_pool.go`; add per-upload incompressibility memory; replace redundant re-compression in `extractStreamChunk` with pooled RFC 1952 `gzip.NoCompression` stored-block wrapping.
- **B3:** Upgrade `protocol.AsyncWriter` (Ring Buffer, zero-copy `Enqueue*Owned` + `Release` hook, fast-path `EnqueueWait`, `spaceWaiters`-gated `Signal()`, reusable write watchdog timer), add `protocol.Conn.SendTextBytes`, add pooled header-reserved packet reads, and add Agent → CLI raw TCP frame passthrough.
- **B4:** Add optional `WaitingPeerConn` interface to replace Hub `5ms`/`10ms` polling sleeps with event-driven backpressure; coalesce HTTP `flusher.Flush()` until chunk queue drains; raise HTTP downstream flow-control defaults (`1 MiB / 512 KiB / 8 MiB`, configurable via package vars for tests).
- **B5:** Split `ProxyBridge` data-plane maps onto dedicated `sync.RWMutex` locks (`httpMu`, `tcpMu`) with strict lock ordering, replace `tcpStreamKey` string concatenation with value struct `tcpStreamMapKey`, add `closed atomic.Bool` fast checks on active streams, disable server `deflate` on `proxy-ws`, and enable `SetNoDelay(true)` on CLI local accepted TCP sockets.

#### Out of Scope (Deferred to Batch 2 / Batch 3)
- Routing `MsgFileChunkReq` / `MsgFileChunkRes` over `agent-data-ws` (Batch 2).
- Raising negotiated `MaxProxyChunk` beyond `64 KiB` (e.g. `256 KiB`–`512 KiB`) or changing `gt cp` to raw body upload (Batch 2).
- Multi-channel CLI `proxy-ws` pooling (Batch 2).
- Skipping pre-connect `ResolveHost` HTTP RTT, deduplicating 3-layer terminal `StreamBatcher` / regex scanning, Protocol v3 per-stream credit flow control, or QUIC/WebTransport data plane (Batch 3).
- Adding third-party dependencies (`klauspost/compress`, `zstd`, `quic-go`, etc.). **Batch 1 adds zero new dependencies.**
- Any frontend (`frontend/`) changes.

### 1.3 Compatibility Contract

1. **100% Wire Protocol Parity:** Protocol v1/v2 framing, capability query parameters, and `testdata/protocol_vectors.json` remain completely unchanged. Existing Go/Rust CLI clients, older Agents, and Browser WebTerminals interoperate with zero negotiation changes.
2. **Exported Go API & Test Mock Compatibility:**
   - `terminal.PeerConn` keeps its exact method set; blocking/zero-copy capabilities are introduced via an optional extension interface `terminal.WaitingPeerConn` checked via type assertion (`peer.(WaitingPeerConn)`). All existing `mockPeer` / `bufferedMockPeer` types continue to compile and pass untouched.
   - `protocol.AsyncWriter`'s existing `Enqueue`, `EnqueuePriority`, and `EnqueueWait` retain their defensive slice-copy semantics (preserving `TestAsyncWriterOrderingCopyAndBounds`). Zero-copy ownership transfer is strictly opt-in via `EnqueueOwned`, `EnqueuePriorityOwned`, and `EnqueueWaitOwned`.
   - `FileService.UploadChunk` keeps its exported signature intact.

### 1.4 End-to-End Hot Path Before vs. After

```mermaid
flowchart LR
    subgraph Before["Before Batch 1 (Agent <-> Hub <-> Client)"]
        A1["Target TCP / HTTP<br/>(Agent auto-gunzip)"] -->|"Read 32-64 KiB"| A2["EncodeBinaryPacket<br/>(Copy #1 + alloc)"]
        A2 -->|"EnqueueWait<br/>(Copy #2 + AfterFunc)"| A3["WS Write<br/>(per-frame WithTimeout)"]
        A3 -->|"Hub Read + pb.mu Lock<br/>+ string key alloc"| H1["pushChunk / Decode<br/>(Copy #3)"]
        H1 -->|"HTTP Flush per chunk /<br/>TCP re-Encode (Copy #4)"| H2["wsPeer.Enqueue<br/>(Copy #5)"]
        H2 -->|"Sleep 5-10 ms poll"| C1["Client / Browser"]
    end

    subgraph After["After Batch 1"]
        B1["Target TCP / HTTP<br/>(DisableCompression passthrough)"] -->|"Pool Read buf[hdr:]<br/>(0-copy header write)"| B2["RingBuffer EnqueueWaitOwned<br/>(0-copy + fast-path wait)"]
        B2 -->|"Reusable Watchdog Timer<br/>(0 ctx/timer alloc)"| B3["Hub Read + RWMutex<br/>+ struct Key (0 alloc)"]
        B3 -->|"Coalesced Flush on drain /<br/>TCP Raw Frame Passthrough"| B4["WaitingPeerConn<br/>Event-driven backpressure"]
        B4 --> C2["Client / Browser"]
    end
```

---

## 2. Sub-item B1 — Disable Automatic Compression in Agent HTTP Proxy

### 2.1 Root Cause

In `internal/agent/proxy_handler.go:307-320`, `newProxyHTTPTransport` constructs `&http.Transport{...}` without setting `DisableCompression: true`. In Go's `net/http`:
- When the outbound request does not contain `Accept-Encoding`, `http.Transport` automatically inserts `Accept-Encoding: gzip`, transparently decompresses the response body on the Agent, and strips `Content-Encoding` and `Content-Length`.
- This forces the Agent to spend CPU gunzipping upstream responses and multiplies bytes pushed over the Hub ↔ Agent WebSocket tunnel by 3×–5×.

### 2.2 Detailed Design

**File:** `internal/agent/proxy_handler.go` (`307-320`)

```go
func newProxyHTTPTransport(insecure bool) *http.Transport {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DisableCompression:    true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return tr
}
```

### 2.3 Side-Effect Audit

| Caller / Path | Behavior with `DisableCompression: true` | Verified Safe? |
|---|---|---|
| Browser / CLI proxied HTTP with `Accept-Encoding: gzip, br` | Header forwarded verbatim; upstream returns compressed body + `Content-Encoding`; Agent tunnels compressed bytes directly without CPU decompression | Yes (expected improvement) |
| Client without `Accept-Encoding` | Upstream receives no injected `Accept-Encoding`, returns plain body | Yes |
| `ProxyBridge.GetEgressIP` (`proxy_bridge.go:2236-2244`) | Sends only `Accept: text/plain, application/json, */*` (no `Accept-Encoding`); Cloudflare trace & ipify return plain text/JSON | Yes |
| `ProbeOutboundTarget` (`proxy_handler.go:269-284`) | Uses its own transport and discards body | Yes |

### 2.4 Tests (`internal/agent/proxy_test.go`)

Add `TestProxyHandlerDisablesTransportAutoDecompression`:
1. Start an `httptest.Server` that records received `Accept-Encoding`, returns gzip-compressed bytes with `Content-Encoding: gzip` when `Accept-Encoding` contains `gzip`, and plain text otherwise.
2. Verify that when `proxy_http_start` sends `Accept-Encoding: gzip`, `ProxyHandler` forwards `content-encoding: gzip` in `proxy_http_headers` and exact raw gzip bytes in `MsgProxyHTTPResBody` (not decompressed).
3. Verify that when `proxy_http_start` omits `Accept-Encoding`, the upstream server receives an empty `Accept-Encoding` header (Go did not auto-inject `gzip`).

---

## 3. Sub-item B2 — Pooled `gzip` Codec & File Compression Fixes

### 3.1 Root Cause

1. **Heavy per-chunk allocations:** `gunzipBytes` / `gzipBytesBestSpeed` (`internal/terminal/file_service.go:114-143`) and `gzipDecompressLimited` / `gzipCompressBestSpeed` (`internal/agent/file_rpc.go:469-486, 553-567`) allocate a new `gzip.Writer` / `gzip.Reader` on every 512 KiB chunk. Each `flate.compressor` allocates ~300 KiB+ of hash/window buffers, generating >600 MiB of garbage per 1 GiB transferred.
2. **Repeated upload probe waste:** `FileService.UploadChunk` (`file_service.go:678-691`) probes the first 16 KiB of every ≥64 KiB chunk without remembering when a file stream is incompressible (unlike `streamChunkedDownload` which tracks `gzipDisabled atomic.Bool` at `file_service.go:537, 568-570`). For a 1 GiB extensionless binary upload, it executes 2,048 useless 16 KiB compressions.
3. **Redundant Hub re-compression on `preferGzipPassthrough=true`:** When `terminal_routes.go:505-515` serves a `?compress=1` download, HTTP header `Content-Encoding: gzip` is committed before streaming begins. If the Agent skips compressing an incompressible chunk (`gzipDisabled=true` or ratio ≥ 0.95), `extractStreamChunk` (`file_service.go:647-661`) falls back to `gzipBytesBestSpeed(plain)`, running full LZ77 compression again on already-proven incompressible bytes.

### 3.2 Detailed Design

#### A. Shared Pooled Helpers (`internal/protocol/gzip_pool.go` [NEW])

Both `internal/terminal` and `internal/agent` already import `internal/protocol`, making it the cleanest dependency-free home:

```go
package protocol

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"sync"
)

var (
	gzipBestSpeedWriterPool = sync.Pool{
		New: func() any {
			zw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			return zw
		},
	}
	gzipNoCompWriterPool = sync.Pool{
		New: func() any {
			zw, _ := gzip.NewWriterLevel(io.Discard, gzip.NoCompression)
			return zw
		},
	}
	gzipReaderPool sync.Pool
)

func GzipCompressBestSpeed(in []byte) ([]byte, error) {
	if len(in) == 0 {
		return nil, nil
	}
	return gzipWritePooled(&gzipBestSpeedWriterPool, in)
}

// GzipWrapNoCompression wraps raw bytes in a valid RFC 1952 gzip member using
// deflate Stored Blocks (level 0, near-zero CPU) for concatenated gzip streams.
func GzipWrapNoCompression(in []byte) ([]byte, error) {
	if len(in) == 0 {
		return nil, nil
	}
	return gzipWritePooled(&gzipNoCompWriterPool, in)
}

func gzipWritePooled(pool *sync.Pool, in []byte) ([]byte, error) {
	var out bytes.Buffer
	// Pre-grow conservatively to avoid repeated buffer doublings on 512 KiB chunks.
	if len(in) >= 4096 {
		out.Grow(len(in)/2 + 64)
	}
	zw := pool.Get().(*gzip.Writer)
	zw.Reset(&out)
	_, writeErr := zw.Write(in)
	closeErr := zw.Close()
	zw.Reset(io.Discard) // release reference to out's backing slice before pooling
	pool.Put(zw)
	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out.Bytes(), nil
}

// GzipDecompress decompresses in. If maxOut > 0, enforces an upper bound of maxOut
// bytes to defend against zip-bomb payloads.
func GzipDecompress(in []byte, maxOut int64) ([]byte, error) {
	if len(in) == 0 {
		return nil, nil
	}
	br := bytes.NewReader(in)
	var gr *gzip.Reader
	var err error
	if pooled := gzipReaderPool.Get(); pooled != nil {
		gr = pooled.(*gzip.Reader)
		err = gr.Reset(br)
		if err != nil {
			// Do not return broken reader to pool.
			return nil, err
		}
	} else {
		gr, err = gzip.NewReader(br)
		if err != nil {
			return nil, err
		}
	}

	var reader io.Reader = gr
	if maxOut > 0 {
		reader = io.LimitReader(gr, maxOut+1)
	}
	out, readErr := io.ReadAll(reader)
	closeErr := gr.Close()
	if readErr == nil && closeErr == nil {
		gzipReaderPool.Put(gr)
	}
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if maxOut > 0 && int64(len(out)) > maxOut {
		return nil, fmt.Errorf("decompressed payload exceeds %d byte limit", maxOut)
	}
	return out, nil
}
```

> [!TIP]
> **Critical memory-retention detail:** Calling `zw.Reset(io.Discard)` before `pool.Put(zw)` guarantees the pooled `gzip.Writer` never retains a pointer to the transient `bytes.Buffer` returned to callers. For `gzipReaderPool`, `gr.Reset(br)` releases the previous reader only on next reuse; to avoid pinning large input buffers in idle pooled readers, wrap or reset `br` (`*bytes.Reader`) by resetting `br.Reset(nil)` right before `Put(gr)`!

#### B. Wire Pooled Helpers into `FileService` & `file_rpc.go`

- **`internal/terminal/file_service.go`:**
  - Replace `gunzipBytes` (`114-124`) with `protocol.GzipDecompress(in, 0)`.
  - Replace `gzipBytesBestSpeed` (`126-143`) with `protocol.GzipCompressBestSpeed(in)`.
  - **Upload incompressibility memory (`665-805`):**
    - Extract `uploadChunkInternal(ctx, hostID, targetDir, filename, data, offset, truncate, isLast, skipCompress) (res map[string]any, compressed bool)`.
    - Keep exported `UploadChunk(...) map[string]any` delegating to `uploadChunkInternal(..., false)` for full API compatibility.
    - In `SaveUploadedStream` (`698-805`), add `var gzipDisabled atomic.Bool`. When chunk 0 (`off == 0`, `len(chunk) >= 4096`) returns `compressed == false`, set `gzipDisabled.Store(true)` so all subsequent concurrent chunk workers pass `skipCompress = gzipDisabled.Load()`.
  - **Download passthrough stored-block fallback (`639-663`):**
    - Update `extractStreamChunk(res map[string]any, preferGzipPassthrough bool, skipRecompress bool) ([]byte, error)`.
    - When `preferGzipPassthrough == true` and the Agent returned an uncompressed chunk (because `gzipDisabled` was set or the Agent already determined the chunk is incompressible), call `protocol.GzipWrapNoCompression(plain)` instead of `gzipBytesBestSpeed(plain)`. Every chunk remains a valid RFC 1952 gzip member for concatenated gzip streams (`Content-Encoding: gzip`), at near-zero CPU cost.
- **`internal/agent/file_rpc.go`:**
  - Replace `gzipDecompressLimited` (`469-486`) with `protocol.GzipDecompress(in, maxOut)`.
  - Replace `gzipCompressBestSpeed` (`553-567`) with `protocol.GzipCompressBestSpeed(data)`.

### 3.3 Tests & Benchmarks

- `internal/protocol/gzip_pool_test.go` [NEW]:
  - Round-trip tests for `GzipCompressBestSpeed`, `GzipWrapNoCompression`, and concatenated multi-member stream (best-speed member + no-compression member decoded by a single standard `gzip.NewReader`).
  - `maxOut` zip-bomb rejection test + corrupt input error handling (ensuring broken readers are not re-pooled).
  - Concurrent `-race` stress test across 32 goroutines.
  - `BenchmarkGzipCompress512KB_Pooled` vs baseline allocation count (`allocs/op`, `B/op`).
- `internal/terminal/core_test.go`: Add test verifying `SaveUploadedStream` on multi-chunk random data skips compression on chunks ≥ 1 after chunk 0 proves incompressible.

---

## 4. Sub-item B3 — `AsyncWriter` Zero-Copy, Ring Buffer, Watchdog Timer & Raw Frame Passthrough

### 4.1 Root Cause

| Location | Current Cost | Impact |
|---|---|---|
| `internal/protocol/async_queue.go:89-90, 122-123, 167-168` | Unconditional `make([]byte) + copy` in every `Enqueue*` | Doubles memory bandwidth & GC pressure even for freshly encoded packets |
| `internal/protocol/async_queue.go:170-179` | Unconditional `context.AfterFunc` in `EnqueueWait` before checking queue space | Allocates callback node & touches `ctx` mutex on 99% non-blocking fast path |
| `internal/protocol/async_queue.go:271, 279` | `w.queue = w.queue[1:]` slice head shift | Under sustained non-empty load, backing array walks right and repeatedly reallocates |
| `internal/protocol/async_queue.go:285` | Unconditional `spaceCond.Broadcast()` per popped frame | Thundering herd when multiple proxy streams wait on `EnqueueWait` |
| `internal/server/ws.go:96`, `internal/agent/runner.go:347`, `internal/client/proxy.go:305` | `context.WithTimeout` allocated per written frame | 4k–30k timer + context allocations/sec at 1 Gbps |
| `internal/server/ws.go:101, 180` → `internal/protocol/ws.go:101` | `string` ↔ `[]byte` round-trip (`[]byte(text)` → copy → `string(data)` → `[]byte(text)`) | 4 copies per text frame |
| `internal/terminal/proxy_bridge.go:1870-1880` | Agent → CLI `MsgProxyTCPData` decodes payload then calls `sendChunkedProxyBinary` (re-encodes) | Asymmetric vs CLI → Agent raw passthrough (`L1774-1775`), adds 2 extra 64 KiB copies |
| `internal/agent/proxy_handler.go:1036, 1450` & `internal/client/proxy.go:196-197, 855` | `Read(buf)` → `EncodeBinaryPacket` → `EnqueueWait` | 3 copies + 2–3 heap allocations per read |

### 4.2 Detailed Design

#### A. `AsyncFrame`, Ring Buffer, Ownership API & Fast-Path `EnqueueWait` (`internal/protocol/async_queue.go`)

1. **Extend `AsyncFrame`:**
   ```go
   type AsyncFrame struct {
       Binary  bool
       Data    []byte
       Release func() // Optional hook invoked exactly once after Data is written or dropped.
   }
   ```
2. **Ring Buffer (`frameRing`):**
   ```go
   type frameRing struct {
       buf   []AsyncFrame
       head  int
       tail  int
       count int
   }
   ```
   - `push(f AsyncFrame)`: grows `cap` from `0 -> 16 -> 2*cap` when `count == len(buf)`, copying `head..end` and `0..tail` linearly into the new slice.
   - `pop() AsyncFrame`: pops `buf[head]`, clears `buf[head] = AsyncFrame{}` (preventing GC retention of `Data` and `Release`), advances `head = (head + 1) % len(buf)`, decrements `count`. When `count == 0 && len(buf) > 1024`, shrinks `buf = nil` to reclaim spike memory.
   - `drainAll() []AsyncFrame` (or `releaseAll()`): extracts all queued frames so their `Release` hooks can be invoked **strictly outside `w.mu`**.
3. **Zero-copy Ownership Methods + Strict `Release` Contract:**
   - Keep `Enqueue`, `EnqueuePriority`, `EnqueueWait` copying `frame.Data` (setting `Release: nil` on internal copy; never invoking caller's `Release`).
   - Add `EnqueueOwned(frame AsyncFrame) bool`, `EnqueuePriorityOwned(frame AsyncFrame) bool`, `EnqueueWaitOwned(ctx context.Context, frame AsyncFrame, reserveBytes int64) bool`.
   - **Ownership Invariant:**
     - If `Enqueue*Owned` returns **`true`**, `AsyncWriter` takes ownership and guarantees `frame.Release()` (if non-nil) is invoked **exactly once** outside `w.mu` — either immediately after `WriteFn(frame)` returns, or when dropped by `Close(false)` / write failure.
     - If `Enqueue*Owned` returns **`false`**, `AsyncWriter` did **not** take ownership and does **not** invoke `frame.Release()`; the caller is responsible for releasing/reclaiming the buffer (keeps failure handling symmetric and eliminates double-free ambiguity).
4. **Fast-Path `EnqueueWait` / `EnqueueWaitOwned` & `spaceWaiters`:**
   ```go
   func (w *AsyncWriter) enqueueWaitInternal(ctx context.Context, frame AsyncFrame, reserveBytes int64, copyData bool) bool {
       if w == nil || (ctx != nil && ctx.Err() != nil) {
           return false
       }
       frameLen := int64(len(frame.Data))
       if frameLen > w.maxBytes {
           return false
       }
       if reserveBytes < 0 {
           reserveBytes = 0
       }
       limit := w.maxBytes - reserveBytes
       if limit < frameLen {
           limit = w.maxBytes
       }

       // Copy lazily only if required; copy before locking to minimize critical section.
       queued := frame
       if copyData {
           cp := make([]byte, len(frame.Data))
           copy(cp, frame.Data)
           queued = AsyncFrame{Binary: frame.Binary, Data: cp}
       }

       w.mu.Lock()
       // Fast path: room available immediately -> zero context.AfterFunc overhead!
       if !w.closed && !w.aborted && !w.failed && w.normalBuffered+frameLen <= limit {
           w.queue.push(queued)
           w.normalBuffered += frameLen
           w.buffered.Add(frameLen)
           w.cond.Signal()
           w.mu.Unlock()
           return true
       }

       // Slow path: need to wait. Register context cancellation only once.
       var stopCancel func() bool
       if ctx != nil && ctx.Done() != nil {
           w.mu.Unlock()
           stopCancel = context.AfterFunc(ctx, func() {
               w.mu.Lock()
               if w.spaceWaiters > 0 {
                   w.spaceCond.Broadcast()
               }
               w.mu.Unlock()
           })
           defer stopCancel()
           w.mu.Lock()
       }

       w.spaceWaiters++
       for !w.closed && !w.aborted && !w.failed && (ctx == nil || ctx.Err() == nil) && w.normalBuffered+frameLen > limit {
           w.spaceCond.Wait()
       }
       w.spaceWaiters--

       if w.closed || w.aborted || w.failed || (ctx != nil && ctx.Err() != nil) || w.normalBuffered+frameLen > w.maxBytes {
           w.mu.Unlock()
           return false
       }
       w.queue.push(queued)
       w.normalBuffered += frameLen
       w.buffered.Add(frameLen)
       w.cond.Signal()
       w.mu.Unlock()
       return true
   }
   ```
   - In `drainLoop`, after popping a normal frame:
     ```go
     if w.spaceWaiters > 0 {
         w.spaceCond.Signal()
     }
     ```
     (On `Close`, `aborted`, or `failed`, retain `w.spaceCond.Broadcast()` so all waiters exit immediately.)
   - After `err := w.writeFn(frame)` returns in `drainLoop`, invoke `if frame.Release != nil { frame.Release() }` unconditionally before checking `err`. On `Close(false)` or write failure, swap out queued frames under lock, unlock, and call every remaining `f.Release()`.

#### B. Reusable Write Watchdog Timer & `SendTextBytes` (`internal/protocol/ws.go`)

1. **Add `Conn.SendTextBytes`:**
   ```go
   func (c *Conn) SendTextBytes(ctx context.Context, payload []byte) error {
       c.writeMu.Lock()
       defer c.writeMu.Unlock()
       return c.ws.Write(ctx, websocket.MessageText, payload)
   }
   ```
   Update `wsPeer.WriteFn` (`internal/server/ws.go:101`), `newConnAsyncWriter` (`internal/agent/runner.go:352`), and `TCPTunnelClient` (`internal/client/proxy.go:310`) to call `conn.SendTextBytes(writeCtx, frame.Data)`.
2. **Add `WriteWatchdog` (`internal/protocol/ws.go` or `async_queue.go`):**
   Since `AsyncWriter.drainLoop` invokes `WriteFn` from a **single dedicated goroutine**, a single reusable `time.Timer` completely replaces per-frame `context.WithTimeout`:
   ```go
   // WriteWatchdog enforces a per-write deadline for a single-writer goroutine
   // without allocating a context.WithTimeout on every frame (leverages Go 1.23+
   // synchronous time.Timer.Stop semantics).
   type WriteWatchdog struct {
       timeout time.Duration
       onFire  func()
       timer   *time.Timer
   }

   func NewWriteWatchdog(timeout time.Duration, onFire func()) *WriteWatchdog {
       return &WriteWatchdog{timeout: timeout, onFire: onFire}
   }

   func (wd *WriteWatchdog) Arm() {
       if wd.timeout <= 0 {
           return
       }
       if wd.timer == nil {
           wd.timer = time.AfterFunc(wd.timeout, wd.onFire)
           return
       }
       wd.timer.Reset(wd.timeout)
   }

   func (wd *WriteWatchdog) Disarm() {
       if wd.timer != nil {
           wd.timer.Stop()
       }
   }
   ```
   - Usage in `wsPeer` (`server/ws.go`), `newConnAsyncWriter` (`agent/runner.go`), and `TCPTunnelClient` (`client/proxy.go`):
     - Pass a long-lived `writeCtx` (e.g. `context.Background()` or `loopCtx`) into `conn.SendBinary` / `conn.SendTextBytes`.
     - Before write: `wd.Arm()`; immediately after write: `wd.Disarm()`.
     - On timeout: `onFire` calls `conn.CloseNow()`, immediately unblocking the stalled `ws.Write` with an error so `AsyncWriter.OnError` tears down the peer cleanly — identical behavior to `context.WithTimeout`, with **0 allocations per frame**.
   - **Edge case guard:** When `wd.Disarm()` runs after a write completes, `timer.Stop()` returns `false` only if `onFire` already fired (meaning `CloseNow()` already aborted the connection). Because `wsPeer.forceClose()` / `CloseNow()` are idempotent, there is no race with subsequent writes; to be extra clean, tie `wd` to `AsyncWriter` lifecycle (`Disarm` on exit) and guard `onFire` with a monotonic write generation (`atomic.Uint64`) so an expired callback from a just-finished write can never close a live socket:
     ```go
     // Arm increments gen and schedules AfterFunc checking curGen == gen.
     // Even better: Arm() uses a dedicated stopped timer + goroutine-free check,
     // or time.AfterFunc guarded by armed atomic.Bool cleared in Disarm().
     ```
     Specifically:
     - Store `armed atomic.Bool` and `gen atomic.Uint64`.
     - `Arm()`: `g := wd.gen.Add(1); wd.armed.Store(true); wd.timer.Reset(wd.timeout)` (where `timer` is created once via `time.AfterFunc` capturing `wd`, or wait: with Go 1.26 `time.Timer`, `timer.Stop()` guarantees the `AfterFunc` won't start if `Stop()` returns `true`; if `Stop()` returns `false`, checking `wd.armed.Load() && wd.gen.Load() == g` inside `onFire` prevents any late-running callback from shooting the next frame!). Even simpler: in `Disarm()` set `wd.armed.Store(false)` **before** `wd.timer.Stop()`, and in `onFire` only trigger if `wd.armed.CompareAndSwap(true, false)` succeeds! Because single-writer `Arm()` only runs after `Disarm()` completes, if `Stop()` returns `true`, `onFire` never ran; if `Stop()` returns `false`, `onFire` either already ran during the stalled write (desired) or sees `armed == false` and is a no-op! **Wait**: what if `onFire` was already scheduled by the runtime, `Disarm()` sets `armed=false`, `Stop()` returns `false`, and then the *next* frame's `Arm()` sets `armed=true` *before* the old `onFire` goroutine executes its CAS? Checking `gen` solves even that subtle race:
       - `Disarm()` stores `armed.Store(false)` and calls `timer.Stop()`.
       - `Arm()` stores `deadlineNs.Store(time.Now().Add(wd.timeout).UnixNano())` and calls `timer.Reset(wd.timeout)`.
       - `onFire()` checks `d := wd.deadlineNs.Load(); if d > 0 && time.Now().UnixNano() >= d { wd.onFire() }` (and `Disarm()` sets `deadlineNs.Store(0)`).
       - That is completely race-free, single-timer, zero-allocation!

#### C. Pooled Header-Reserved Packet Buffers & Raw Frame Passthrough (`internal/protocol/protocol.go`)

1. **Add `Raw []byte` to `BinaryPacket`:**
   ```go
   type BinaryPacket struct {
       MsgType byte
       ID      string
       Payload []byte
       Raw     []byte // Full wire frame backing buf (zero-copy view set by DecodeBinaryPacket)
   }
   ```
   In `DecodeBinaryPacket(buf []byte)`: set `Raw: buf`. Zero extra allocations; all struct-literal callers (`BinaryPacket{MsgType: ..., ID: ..., Payload: ...}`) remain 100% compatible.
2. **Add Pooled Packet Buffer Helper (`internal/protocol/packet_pool.go` [NEW]):**
   ```go
   const MaxBinaryHeaderBytes = 2 + 255
   const PooledProxyFrameCap = MaxBinaryHeaderBytes + MaxProxyChunkBytes // 257 + 65536

   var proxyFramePool = sync.Pool{
       New: func() any {
           b := make([]byte, PooledProxyFrameCap)
           return &b
       },
   }

   // AcquireProxyFrameBuf borrows a buffer sized for 2+255 header + MaxProxyChunkBytes payload.
   func AcquireProxyFrameBuf() (buf []byte, release func()) {
       ptr := proxyFramePool.Get().(*[]byte)
       var once atomic.Bool
       return *ptr, func() {
           if once.CompareAndSwap(false, true) {
               proxyFramePool.Put(ptr)
           }
       }
   }

   // WriteBinaryHeader writes [msgType, len(id), id...] into dst[:2+len(id)] and
   // returns the header length. Caller must ensure len(id) <= 255 and len(dst) >= 2+len(id).
   func WriteBinaryHeader(dst []byte, msgType byte, id string) (int, error) {
       if len(id) > 255 {
           return 0, fmt.Errorf("binary packet id length exceeds 255 bytes: %q", id)
       }
       hdrLen := 2 + len(id)
       if len(dst) < hdrLen {
           return 0, io.ErrShortBuffer
       }
       dst[0] = msgType
       dst[1] = byte(len(id))
       copy(dst[2:], id)
       return hdrLen, nil
   }
   ```
   > **Note on `release` closure allocation:** Returning a closure allocates ~32 bytes per call. To make hot-path buffer acquisition truly **0 allocs/op**, pool a small wrapper struct `type PooledFrameBuf struct { buf []byte; returned atomic.Bool }` whose method value `p.Release` is bound once in `sync.Pool.New` (`p.releaseFn = p.release`) and reset (`p.returned.Store(false)`) on `Acquire`! That achieves **strictly 0 heap allocations per 64 KiB frame**.
3. **Adopt Zero-Copy Direct-Read in Hot Paths:**
   - **Agent `ProxyHandler` (`internal/agent/proxy_handler.go`):**
     - Add optional interface `OwnedWaitingProxyResponseSink`:
       ```go
       type OwnedWaitingProxyResponseSink interface {
           WaitingProxyResponseSink
           SendBinaryWaitOwned(ctx context.Context, pkt []byte, release func()) bool
       }
       ```
       Implemented by `runner.go` sinks (`connWriter.EnqueueWaitOwned` and `dcWriter.EnqueueWaitOwned`).
     - In HTTP response pump (`proxy_handler.go:1016-1045`) and TCP upstream pump (`proxy_handler.go:1447-1463`): borrow `pb := protocol.AcquireProxyFrameBuf()`, compute `hdrLen := 2 + len(safeID)`, read directly via `n, rErr := conn.Read(pb.Buf[hdrLen : hdrLen+readCap])`, write header into `pb.Buf[:hdrLen]`, and hand `pb.Buf[:hdrLen+n]` with `pb.Release` to `SendBinaryWaitOwned`. If `n == 0` or `SendBinaryWaitOwned` returns `false`, call `pb.Release()` immediately.
     - In `wsPeer` (`internal/server/ws.go:149-181`): `SendControl` encodes a fresh slice and calls `EnqueuePriorityOwned` / `EnqueueOwned`; `SendText` converts once (`[]byte(text)`) and calls `EnqueuePriorityOwned` / `EnqueueOwned` (eliminating 3 of 4 copies).
   - **CLI `TCPTunnelClient` (`internal/client/proxy.go`):**
     - In `handleForwardConn` (`855-864`) and `handleHTTPProxyConn` (`962-972`): enlarge read buffer from `32 KiB` to `64 KiB` (matching `MaxProxyChunkBytes`).
     - In `TunnelStream.Write` (`192-230`): when `st.isConnected` is already `true` (99.9% of writes), skip the upfront `copyChunk := make+copy` (`L196-197`)! Only copy into `pendingWrites` if `!st.isConnected`. On connected fast path, encode directly into a pooled frame buffer (`AcquireProxyFrameBuf` + `WriteBinaryHeader` + `copy(pb.Buf[hdrLen:], chunk[offset:end])`) and call `wsWriter.EnqueueWaitOwned(..., pb.Release)` — reducing CLI upstream from 3 copies + 3 allocations to **1 copy + 0 allocations**.
   - **Hub Agent → CLI Raw Frame Passthrough (`internal/terminal/proxy_bridge.go`):**
     - Update `TCPStreamConsumer` or add `OnRawFrame func(raw []byte, payloadLen int)` alongside `OnData` (keeping `OnData` for `LocalTCPStreamHandle` / tests).
     - In `HandleAgentBinaryFrame` (`1333-1352`), when dispatching `MsgProxyTCPData`: if `consumer.OnRawFrame != nil && len(pkt.Raw) > 0`, invoke `consumer.OnRawFrame(pkt.Raw, len(pkt.Payload))`; otherwise fall back to `consumer.OnData(pkt.Payload)`.
     - In CLI stream setup (`1870-1881`), `OnRawFrame` checks `cliPeer.BufferedAmount() >= cliStreamCongestionHighWaterBytes` (preserving congestion eviction), records downstream bytes, and if `payloadLen <= proxyChunkSize(cliPeer)` forwards `raw` directly via `cliPeer.SendBinaryOwned(ctx, raw, nil)` (or `SendBinary`) — matching the existing CLI → Agent fast path (`L1774-1775`) and eliminating both decode re-pack and `AsyncWriter` re-copy!
     - **Ownership check on `ws.Read` slices:** Verify `coder/websocket.Conn.Read` returns a freshly allocated `[]byte` per message (it uses `io.ReadAll` / fresh slice per `Read` call, never reusing a shared backing array across messages), so passing `pkt.Raw` into `SendBinaryOwned` is completely race-free. Also apply the same ownership realization in `activeHTTPRequestState.pushChunk` (`proxy_bridge.go:805-806`) when called from `HandleAgentBinaryFrame` (add `pushChunkOwned` or copy only when caller does not own `pkt.Payload`, preserving safe copying in tests).

### 4.3 Tests & Benchmarks

- `internal/protocol/async_queue_test.go`:
  - Ring buffer wrap-around & growth stress test (enqueue/dequeue 10,000 frames while keeping queue non-empty, verifying FIFO ordering and shrink-on-empty).
  - `Enqueue*Owned` + `Release` contract tests:
    - Normal drain invokes `Release` exactly once per frame after `WriteFn`.
    - `Close(false)` invokes `Release` exactly once for every dropped frame (and zero times for failed post-close enqueues).
    - `WriteFn` error invokes `Release` once for the failed frame and once for every queued frame.
    - Overflow (`false` return) does **not** invoke `Release`.
  - `EnqueueWaitOwned` fast-path + slow-path cancellation + multi-producer wake-up under `-race`.
  - `WriteWatchdog` unit tests: normal rapid arm/disarm does not fire; stalled write fires once; late timer callback after disarm does not fire on subsequent write.
  - `BenchmarkAsyncWriterEnqueueWaitOwned` comparing `ns/op`, `B/op`, `allocs/op`.

---

## 5. Sub-item B4 — Event-Driven Hub Proxy Backpressure, Coalesced Flush & Flow-Control Tuning

### 5.1 Root Cause

1. **Polling-sleep backpressure stalls throughput:**
   - HTTP Proxy request body streaming (`internal/terminal/proxy_bridge.go:1161-1169`): loops `time.Sleep(5 * time.Millisecond)` whenever `targetAgent.BufferedAmount() > proxyHighWaterMarkBytes` (512 KiB), also re-acquiring `pb.mu.Lock()` on every iteration.
   - HTTP Forward Proxy `CONNECT` (`internal/terminal/forward_proxy.go:596-612`): when `WriteStatus` returns `highWater` (512 KiB), enters a `10 * time.Millisecond` `bpTimer` polling loop until `GetBufferedAmount() < 128 KiB`. On a 1 Gbps LAN/cloud link, 512 KiB drains in ~4 ms, so sleeping 10 ms cuts throughput by >60% and wastes a redundant 32 KiB `bufio.NewReaderSize` copy (`L581`).
2. **Per-chunk `flusher.Flush()`:** `proxy_bridge.go:1263-1273` calls `flusher.Flush()` on every 32–64 KiB chunk even when more chunks are already queued in `state.chunks`, forcing an HTTP/1.1 chunked `write()` syscall per chunk.
3. **Undersized HTTP downstream flow-control window:** `httpDownstreamPauseBytes = 256 KiB` and `httpDownstreamResumeBytes = 128 KiB` (`proxy_bridge.go:40-42`) cannot fill the BDP of a 50 ms RTT / 100 Mbps+ link (625 KiB), triggering repetitive pause/resume stop-and-go stalls.

### 5.2 Detailed Design

#### A. Optional `WaitingPeerConn` Extension (`internal/terminal/session.go`, `internal/server/ws.go`)

Keep `PeerConn` unchanged; add optional interface in `internal/terminal/session.go`:

```go
// WaitingPeerConn is optionally implemented by PeerConn implementations backed by
// protocol.AsyncWriter (such as server.wsPeer) to provide zero-copy ownership transfer
// and event-driven backpressure without polling sleeps.
type WaitingPeerConn interface {
	PeerConn
	SendBinaryOwned(ctx context.Context, payload []byte, release func()) error
	SendBinaryWaitOwned(ctx context.Context, payload []byte, reserveBytes int64, release func()) error
}
```

Implement on `*wsPeer` in `internal/server/ws.go`:
- `SendBinaryOwned(ctx, payload, release)`: checks `ctx.Err()` / `IsOpen()`, determines priority (same rule as `SendBinary`), calls `p.writer.EnqueuePriorityOwned` / `EnqueueOwned`. On `false`, triggers `forceClose` if open and returns `errWSQueueOverflow` (without calling `release`, matching contract).
- `SendBinaryWaitOwned(ctx, payload, reserveBytes, release)`: calls `p.writer.EnqueueWaitOwned(ctx, protocol.AsyncFrame{Binary: true, Data: payload, Release: release}, reserveBytes)`. Returns `ctx.Err()` if canceled or `errors.New("websocket connection closed")` if writer closed/failed.

#### B. Event-Driven Proxy Helpers (`internal/terminal/proxy_bridge.go`, `internal/terminal/forward_proxy.go`)

1. **`sendChunkedProxyBinaryWait` (`proxy_bridge.go`):**
   - Constant `proxyControlReserveBytes int64 = 512 * 1024` (matches Agent `runner.go:712, 1265`, keeping 512 KiB normal headroom + dedicated 4 MiB priority queue open for control frames).
   - When `wp, ok := peer.(WaitingPeerConn); ok`: borrow `pb := protocol.AcquireProxyFrameBuf()` per chunk, copy slice into `pb.Buf[hdrLen:]`, write header, call `wp.SendBinaryWaitOwned(ctx, pb.Buf[:hdrLen+chunkLen], proxyControlReserveBytes, pb.Release)` (calling `pb.Release()` on error).
   - Fallback for non-`WaitingPeerConn` (e.g. unit test `mockPeer`): delegate to existing `sendChunkedProxyBinary`.
2. **HTTP Request Body Streaming (`proxy_bridge.go:1155-1196`):**
   - Create `uploadCtx, cancelUpload := context.WithCancel(r.Context())` canceled in `defer` when `HandleHTTPProxyRequest` exits or `state.closeReader()` runs (or when upstream ends early).
   - Read directly into pooled header-reserved buffer `pb.Buf[hdrLen : hdrLen+chunkLimit]` (zero extra copy when `WaitingPeerConn` is available!).
   - Call `wp.SendBinaryWaitOwned(uploadCtx, pb.Buf[:hdrLen+n], proxyControlReserveBytes, pb.Release)` — completely eliminating `time.Sleep(5 * time.Millisecond)` and per-chunk `pb.mu.Lock()`.
   - Check `state.closed.Load()` (atomic) instead of locking `pb.mu` before sending each chunk and `proxy_http_req_end`.
3. **HTTP Forward Proxy `CONNECT` (`proxy_bridge.go:150-157, 948-1011` & `forward_proxy.go:579-618`):**
   - Add `WriteWait func(ctx context.Context, chunk []byte) bool` to `LocalTCPStreamHandle` (keeping `Write` and `WriteStatus` intact for compatibility).
   - In `OpenLocalTCPStream`: `WriteWait` checks `closed.Load()` + `state.closed.Load()` (no `pb.mu.Lock()`) and calls `sendChunkedProxyBinaryWait(ctx, targetAgent, protocol.MsgProxyTCPData, streamID, chunk)`.
   - In `HTTPForwardProxy.handleConnect` (`forward_proxy.go:579-618`):
     - Replace `closedCh` + `bpTimer` + `bufio.NewReaderSize(c, 32*1024)` with a `connectCtx, cancelConnect := context.WithCancel(context.Background())` (canceled inside `cleanup`), a direct `64 KiB` read buffer (`buf := make([]byte, protocol.MaxProxyChunkBytes)`), and `c.Read(buf)` → `sHandle.WriteWait(connectCtx, buf[:n])`!
     - **Important nuance:** Remember `headBytes` (`forward_proxy.go:443-448`) was already drained from `rw.Reader` before the pump starts, so `c.Read(buf)` reads directly from the underlying hijacked `net.Conn` with zero lost bytes and zero redundant `bufio` copy.

#### C. Coalesced HTTP Response `Flush()` & Flow-Control Window Tuning (`internal/terminal/proxy_bridge.go`)

1. **Coalesced `Flush()`:**
   - Update `activeHTTPRequestState.nextChunk()` (`856-881`) signature to:
     ```go
     func (s *activeHTTPRequestState) nextChunk() (chunk []byte, more bool, done bool, err error)
     ```
     where `more = len(s.chunks) > 0` (evaluated while holding `s.mu` after popping `chunks[0]`).
   - Also convert `s.chunks` to a lightweight ring or reset `s.chunks = nil` when `len(s.chunks) == 0` so the slice backing array does not grow unboundedly across long-lived streams!
   - In the response write loop (`1263-1281`):
     ```go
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
     ```
     - **Latency guarantee:** For SSE / streaming APIs where chunks arrive individually, `more == false`, so `flusher.Flush()` executes immediately with **0 ms added latency**. For high-throughput downloads / speedtest, back-to-back queued chunks coalesce up to `256 KiB` before flushing.
2. **Flow-Control Threshold Tuning:**
   - Convert constants (`proxy_bridge.go:40-42`) to package-level variables (matching existing `cliStreamCongestionHighWaterBytes` at `L28`):
     ```go
     var (
         httpDownstreamPauseBytes       = 1 * 1024 * 1024 // was 256 KiB
         httpDownstreamResumeBytes      = 512 * 1024      // was 128 KiB
         httpDownstreamMaxBufferedBytes = 8 * 1024 * 1024 // was 4 MiB
     )
     ```
   - Update `TestHTTPProxyFlowControlOrderAndBufferCap` (`internal/terminal/proxy_test.go:748-858`) to either temporarily override these package vars (just like `TestProxyBridgeSingleStreamCongestionIsolation` overrides `cliStreamCongestionHighWaterBytes` at `L1027-1031`) or assert against the new defaults — overriding to small deterministic values in unit tests keeps tests fast while explicitly verifying the exact thresholds.

### 5.3 Tests

- `internal/terminal/proxy_test.go`:
  - Add `TestHTTPProxyCoalescedFlush`: push 4 chunks while response writer is briefly gated, release gate, assert all 4 chunks are written with fewer `Flush()` calls than chunks while single-chunk SSE still flushes immediately.
  - Add `TestHTTPProxyUploadEventDrivenBackpressure`: mock a `WaitingPeerConn` whose `SendBinaryWaitOwned` blocks on a channel until released; verify upload stalls cleanly without polling and cancels immediately on request context cancel.
  - Update `TestHTTPProxyFlowControlOrderAndBufferCap` for the parameterized thresholds.
  - Verify `TestForwardProxyConnectClosedStreamStopsImmediately` (`proxy_test.go:874-936`) passes with the new `WriteWait` path.

---

## 6. Sub-item B5 — Eliminate `ProxyBridge` Global Mutex Contention & Allocation Hotspots (+ 2 Quick Wins)

### 6.1 Root Cause

1. **Single exclusive `pb.mu sync.Mutex`** (`internal/terminal/proxy_bridge.go:277`): Every single incoming/outgoing HTTP & TCP proxy frame across all connected hosts and data channels contends on the same exclusive lock (`L955`, `L983`, `L1162`, `L1170`, `L1312`, `L1334`, `L1385`, `L1766`).
2. **Per-packet string allocation:** `tcpStreamKey(hostID, streamID)` (`L354-356`) allocates a fresh string `hostID + "\x00" + streamID` on every TCP frame dispatch.
3. **Unnecessary global map lookups on write paths:** `OpenLocalTCPStream`'s `writeWithStatus` (`L955-957`) and `IsOpen` (`L983-985`) lock `pb.mu` on every write solely to verify the stream is still active.
4. **Two adjacent one-line transport defects:**
   - `internal/server/ws.go:310`: `/api/terminal/proxy-ws` enables `deflate = true`, risking CPU-heavy compression on encrypted TLS/TCP proxy traffic for any client offering `permessage-deflate`.
   - `internal/client/proxy.go:824, 878`: Local port-forward and HTTP proxy listeners accept `net.Conn` without calling `SetNoDelay(true)`, exposing interactive TCP streams (SSH, DB, Redis) to Nagle + Delayed ACK 40 ms stalls.

### 6.2 Detailed Design

#### A. Split `ProxyBridge` Locks with Strict Lock Ordering (`internal/terminal/proxy_bridge.go`)

Split state into three clean lock domains while **retaining `pb.mu`** for control-plane & data-channel state (preserving direct field access in existing tests `proxy_test.go:222, 625`):

| Lock | Type | Protected Fields | Hot-Path Usage |
|---|---|---|---|
| `pb.mu` | `sync.Mutex` | `hubSecretKey`, `hostProxyDataSession`, `hostDataChannels`, `egressCache`, `pendingPortListRPCs`, `pendingPingRPCs`, `pendingProbeRPCs` | Only on stream open, channel connect/disconnect, RPCs (cold path) |
| `pb.httpMu` | `sync.RWMutex` | `activeHTTPRequests`, `hostToHTTPRequests` | `RLock` per `MsgProxyHTTPResBody` frame (concurrent readers!) |
| `pb.tcpMu` | `sync.RWMutex` | `activeTCPStreams`, `hostToTCPStreams`, `cliToTCPStreams` | `RLock` per `MsgProxyTCPData` frame (concurrent readers!) |
| `ch.mu` | `sync.Mutex` | `ch.tcpStreams`, `ch.httpRequests`, `ch.disconnected` | Per-data-channel bookkeeping on stream open/close |

**Strict Lock Hierarchy (Deadlock Prevention Invariant):**

```text
pb.mu  --->  pb.httpMu  --->  pb.tcpMu  --->  agentDataChannel.mu
```

- **Never acquire an earlier lock while holding a later lock.**
- Even better: in `OpenLocalTCPStream`, `HandleHTTPProxyRequest`, and `handleCLIMessage("proxy_tcp_connect")`, select `dataChannel` under `pb.mu` and **release `pb.mu` before acquiring `httpMu` / `tcpMu`**. Then verify `!ch.disconnected` when inserting into `ch.tcpStreams` / `ch.httpRequests` under `ch.mu` (if the channel disconnected in the tiny race window, fall back cleanly to `agentPeer` with `dataChannel = nil`). This completely avoids holding `pb.mu` while mutating data-plane maps!
- In `HandleAgentDisconnected`:
  1. Lock `pb.mu`, extract `channelsToClose` & pending RPCs, clear `hostDataChannels`/`hostProxyDataSession`/`egressCache`, unlock `pb.mu`.
  2. Lock `pb.httpMu`, extract & remove `failedHTTP`, unlock `pb.httpMu`.
  3. Lock `pb.tcpMu`, extract & remove `failedTCP`, unlock `pb.tcpMu`.
  4. Notify/close outside all locks.
  - Note: Zero nested cross-domain locking!

#### B. Zero-Allocation Struct Map Key (`tcpStreamMapKey`)

Replace `map[string]*activeTCPStreamState` and `tcpStreamKey(hostID, streamID)`:

```go
type tcpStreamMapKey struct {
	hostID   string
	streamID string
}
```

- `activeTCPStreams map[tcpStreamMapKey]*activeTCPStreamState`
- Lookups `pb.activeTCPStreams[tcpStreamMapKey{hostID: hostID, streamID: pkt.ID}]` compile to stack-only struct hashing with **0 heap allocations per packet**.

#### C. Lock-Free Active State Checks (`atomic.Bool`)

- Add `closed atomic.Bool` to `activeTCPStreamState` (set to `true` inside `cleanupTCPStreamLocked` and on explicit close) and `closedAtomic atomic.Bool` (or promote existing `closed bool` in `activeHTTPRequestState` to `atomic.Bool`, set in `cleanupHTTPRequestLocked` and `closeReader()`).
- In `OpenLocalTCPStream`: `writeWithStatus`, `WriteWait`, and `IsOpen` check `!state.closed.Load() && targetAgent.IsOpen()` — **zero mutex acquisitions per write**.
- In `HandleHTTPProxyRequest` upload goroutine: check `!state.closedAtomic.Load()` instead of locking `pb.httpMu` per chunk.

#### D. Adjacent Quick Wins

1. `internal/server/ws.go:310`:
   ```go
   mux.HandleFunc(prefix+"/proxy-ws", h.makeUpgradeHandler("proxy-ws", false))
   ```
2. `internal/client/proxy.go:824` (`StartPortForwardListeners`) and `878` (`StartLocalHTTPProxyServer`):
   ```go
   if tc, ok := conn.(*net.TCPConn); ok {
       _ = tc.SetNoDelay(true)
   }
   ```

### 6.3 Tests & Benchmarks

- Verify all existing tests in `internal/terminal/proxy_test.go`, `internal/server/server_test.go`, and `internal/client/proxy_test.go` pass under `-race`.
- Add `BenchmarkProxyBridgeTCPDispatchParallel` (`internal/terminal/proxy_test.go`): 8 concurrent streams dispatching 64 KiB `MsgProxyTCPData` frames via `HandleAgentBinaryFrame` + `handleCLIMessage` using `b.RunParallel`, asserting `0 allocs/op` on map lookup and measuring throughput scaling.

---

## 7. Phased Rollout, Risk Analysis & Rollback Matrix

Implement in **5 independent, atomic commits/PRs** ordered from lowest coupling to highest concurrency touch:

| Stage | Scope | Files Touched | Key Risk | Mitigation / Rollback |
|---|---|---|---|---|
| **B1** | Agent HTTP `DisableCompression: true` | `internal/agent/proxy_handler.go`, `proxy_test.go` | Downstream caller expecting auto-decompressed body | Audited all internal callers (`GetEgressIP`, `ProbeOutboundTarget`); 1-line revert |
| **B2** | Pooled `gzip` + upload memory + stored-block fallback | `internal/protocol/gzip_pool.go` [NEW], `gzip_pool_test.go` [NEW], `internal/terminal/file_service.go`, `internal/agent/file_rpc.go` | Zip-bomb limit regression; pooled writer holding buffer ref; concatenated gzip stream compatibility | Explicit `maxOut` test; `zw.Reset(io.Discard)` & `br.Reset(nil)` before `Put`; RFC 1952 multi-member test with stdlib `gzip.Reader` |
| **B3** | `AsyncWriter` RingBuffer + `Owned`/`Release` + Watchdog + `SendTextBytes` + PacketPool + Agent→CLI raw passthrough | `internal/protocol/{async_queue,ws,protocol}.go`, `packet_pool.go` [NEW], `internal/server/ws.go`, `internal/agent/{runner,proxy_handler}.go`, `internal/terminal/proxy_bridge.go`, `internal/client/proxy.go` | Double-release or leaked pooled buffer; watchdog firing on next frame; slice aliasing race | `atomic.Bool` one-shot guard in `PooledFrameBuf.Release`; explicit ownership contract tests (`Close(false)`, `OnError`, overflow); deadline-guarded watchdog; `-race` mandatory |
| **B4** | `WaitingPeerConn` event-driven backpressure + coalesced Flush + flow-control window | `internal/terminal/{session,proxy_bridge,forward_proxy,proxy_test}.go`, `internal/server/ws.go` | Goroutine leak if `SendBinaryWaitOwned` blocks after stream abort; higher peak RAM under 128 slow streams | Tie `uploadCtx`/`connectCtx` to stream cleanup & `r.Context()`; keep `httpDownstreamMaxBufferedBytes` capped at `8 MiB`; package vars allow quick revert |
| **B5** | `ProxyBridge` lock split + struct key + `atomic.Bool` + `proxy-ws` no-deflate + CLI `SetNoDelay` | `internal/terminal/{proxy_bridge,proxy_test}.go`, `internal/server/ws.go`, `internal/client/proxy.go` | Lock-order deadlock across `pb.mu`/`httpMu`/`tcpMu`/`ch.mu` | No nested cross-domain locks; strict documented hierarchy verified with concurrent connect/disconnect/data `-race` stress tests |

---

## 8. Verification & Benchmarking Plan

### 8.1 Mandatory Per-Stage Gates

Every stage (B1 through B5) must pass before moving to the next:

```bash
go test -race -count=1 ./cmd/... ./internal/...
go vet ./cmd/... ./internal/...
bash scripts/build-go.sh --skip-frontend
```

And prior to merging the complete Batch 1 series, verify 6-platform `CGO_ENABLED=0` cross-compilation:

```bash
bash scripts/build-go.sh --skip-frontend --all
```

### 8.2 Micro-Benchmarks (Capture Baseline Before B1 & Compare After B5)

```bash
go test -run=^$ -bench=. -benchmem -count=5 ./internal/protocol ./internal/terminal ./internal/agent
```

Target micro-benchmark metrics:
- `BenchmarkGzipCompress512KB`: ≥ 90% reduction in `allocs/op` and `B/op` (eliminating ~300 KiB+ per-call compressor state allocation).
- `BenchmarkAsyncWriterEnqueueWaitOwned`: 0 `B/op` / 0 `allocs/op` on fast path (down from 64 KiB copy + `AfterFunc` allocation per frame).
- `BenchmarkProxyBridgeTCPDispatchParallel`: 0 `allocs/op` on stream lookup and significant multi-core throughput gain under parallel streams.

### 8.3 End-to-End Benchmarks (`gt speedtest`, `gt cp`, `gt forward`)

Capture baseline before B1 and compare after B5 on both **loopback/LAN** and **simulated WAN** (e.g. `tc netem delay 50ms` or cross-region VPS):

1. **HTTP Proxy Speedtest:**
   ```bash
   ./dist/gt speedtest <node> --size 64 --pings 10
   ```
   - Observe **Download Mbps**, **Upload Mbps**, and Hub/Agent CPU% & `pprof` `alloc_space` (`-memprofile`).
2. **Large File Transfer (`gt cp`):**
   - 100 MiB compressible text log & 100 MiB incompressible random binary (`dd if=/dev/urandom` with no compressed extension), both upload and download.
   - Observe wall-clock MB/s and Agent/Hub peak heap (`runtime.MemStats` / `pprof`).
3. **TCP Port Forward & HTTP CONNECT Proxy:**
   - `gt forward <node> 18080:127.0.0.1:8080` + parallel HTTP/iperf3 download, and `curl -x http://<node>:<key>@127.0.0.1:8000` fetching a gzip-encoded upstream endpoint (verifying `Content-Encoding: gzip` preserved end-to-end) and HTTPS large download over `CONNECT`.
