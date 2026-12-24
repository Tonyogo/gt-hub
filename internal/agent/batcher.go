package agent

import (
	"bytes"
	"math"
	"regexp"
	"sync"
	"time"
)

var (
	tuiEraseOrNavRe   = regexp.MustCompile(`\x1b\[(?:\d*[JKAFGH]|\d+;\d+[Hf])`)
	incompleteCSITail = regexp.MustCompile(`^\[[0-9;:?<>! "'*]*$`)
	incompleteTuiTail = regexp.MustCompile(`(?:\x1b\[(?:\?25l|\?2026h|\d*[JKAFGH]|\d+;\d+[Hf])|\r)*\x1b\[(?:\?25l|\?2026h|\d*[JKAFGH]|\d+;\d+[Hf])\r*$`)
	edOrELRe          = regexp.MustCompile(`\x1b\[\d*[JK]`)
)

func hasTrailingIncompleteAnsi(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	searchStart := len(b) - 64
	if searchStart < 0 {
		searchStart = 0
	}
	lastEsc := bytes.LastIndexByte(b, 0x1b)
	if lastEsc == -1 || lastEsc < searchStart {
		return false
	}
	rem := b[lastEsc:]
	if len(rem) == 1 {
		return true
	}
	if rem[1] == '[' {
		return incompleteCSITail.Match(rem[1:])
	}
	if rem[1] == ']' {
		return !bytes.Contains(rem, []byte{0x07}) && !bytes.Contains(rem, []byte{0x1b, '\\'})
	}
	return false
}

func isTuiEraseOrSyncChunk(b []byte) bool {
	if len(b) == 0 || !bytes.ContainsRune(b, 0x1b) {
		return false
	}
	if bytes.Contains(b, []byte("\x1b[?2026h")) ||
		bytes.Contains(b, []byte("\x1b[?2026l")) ||
		bytes.Contains(b, []byte("\x1b[?25l")) ||
		bytes.Contains(b, []byte("\x1b[?25h")) {
		return true
	}
	if tuiEraseOrNavRe.Match(b) {
		return true
	}
	return hasTrailingIncompleteAnsi(b)
}

func hasIncompleteTuiFrame(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	decSyncStart := bytes.LastIndex(b, []byte("\x1b[?2026h"))
	decSyncEnd := bytes.LastIndex(b, []byte("\x1b[?2026l"))
	if decSyncStart > decSyncEnd {
		return true
	}
	if hasTrailingIncompleteAnsi(b) {
		return true
	}
	if decSyncEnd >= 0 && decSyncEnd >= decSyncStart {
		afterSync := b[decSyncEnd+8:]
		if !edOrELRe.Match(afterSync) {
			return false
		}
	}
	if bytes.Contains(b, []byte("\x1b[")) && incompleteTuiTail.Match(b) {
		return true
	}
	return false
}

type StreamBatcher struct {
	mu             sync.Mutex
	flushMu        sync.Mutex
	buf            []byte
	timer          *time.Timer
	holdCount      int
	inDecSyncMode  bool
	maxHoldCount   int
	maxBytes       int
	window         time.Duration
	immediateBytes int
	flushFn        func([]byte)
	closed         bool
}

func NewStreamBatcher(flushFn func([]byte), window time.Duration, maxBytes, immediateBytes int) *StreamBatcher {
	if window <= 0 {
		window = 16 * time.Millisecond
	}
	if maxBytes <= 0 {
		maxBytes = 64 * 1024
	}
	ms := math.Max(1, float64(window.Milliseconds()))
	maxHold := int(math.Ceil(24.0 / ms))
	if maxHold < 1 {
		maxHold = 1
	}
	return &StreamBatcher{
		flushFn:        flushFn,
		window:         window,
		maxBytes:       maxBytes,
		immediateBytes: immediateBytes,
		maxHoldCount:   maxHold,
	}
}

func (b *StreamBatcher) updateDecSyncStateLocked(chunk []byte, prevTail []byte) {
	var text []byte
	if len(prevTail) > 0 {
		text = make([]byte, len(prevTail)+len(chunk))
		copy(text, prevTail)
		copy(text[len(prevTail):], chunk)
	} else {
		text = chunk
	}
	if !bytes.Contains(text, []byte("\x1b[?2026")) {
		return
	}
	lastH := bytes.LastIndex(text, []byte("\x1b[?2026h"))
	lastL := bytes.LastIndex(text, []byte("\x1b[?2026l"))
	if lastH != -1 || lastL != -1 {
		if lastH > lastL {
			b.inDecSyncMode = true
		} else if lastL > lastH {
			b.inDecSyncMode = false
		}
	}
}

func (b *StreamBatcher) Push(chunk []byte) {
	if len(chunk) == 0 {
		return
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}

	wasInDecSync := b.inDecSyncMode
	var prevTail []byte
	if len(b.buf) > 0 {
		start := len(b.buf) - 8
		if start < 0 {
			start = 0
		}
		prevTail = b.buf[start:]
	}
	b.updateDecSyncStateLocked(chunk, prevTail)

	if b.immediateBytes > 0 &&
		b.timer == nil &&
		len(b.buf) == 0 &&
		len(chunk) <= b.immediateBytes &&
		!wasInDecSync &&
		!b.inDecSyncMode &&
		!isTuiEraseOrSyncChunk(chunk) {
		copied := append([]byte(nil), chunk...)
		b.timer = time.AfterFunc(b.window, b.onTimerTick)
		fn := b.flushFn
		b.flushMu.Lock()
		b.mu.Unlock()
		defer b.flushMu.Unlock()
		if fn != nil {
			fn(copied)
		}
		return
	}

	b.buf = append(b.buf, chunk...)

	if wasInDecSync && !b.inDecSyncMode {
		b.flushLocked()
		return
	}
	if !b.inDecSyncMode && len(b.buf) >= b.maxBytes {
		b.flushLocked()
		return
	}

	if b.timer == nil {
		b.timer = time.AfterFunc(b.window, b.onTimerTick)
	}
	b.mu.Unlock()
}

func (b *StreamBatcher) onTimerTick() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.timer = nil
	if len(b.buf) == 0 {
		b.holdCount = 0
		b.mu.Unlock()
		return
	}
	if len(b.buf) < b.maxBytes && b.holdCount < b.maxHoldCount {
		if b.inDecSyncMode || hasIncompleteTuiFrame(b.buf) {
			b.holdCount++
			b.timer = time.AfterFunc(b.window, b.onTimerTick)
			b.mu.Unlock()
			return
		}
	}
	if b.holdCount >= b.maxHoldCount {
		b.inDecSyncMode = false
	}
	b.holdCount = 0
	b.flushLocked()
}

func (b *StreamBatcher) Flush() {
	b.mu.Lock()
	b.flushLocked()
}

func (b *StreamBatcher) flushLocked() {
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	b.holdCount = 0
	if len(b.buf) == 0 {
		b.mu.Unlock()
		return
	}
	out := b.buf
	b.buf = nil
	fn := b.flushFn
	b.flushMu.Lock()
	b.mu.Unlock()
	defer b.flushMu.Unlock()
	if fn != nil {
		fn(out)
	}
}

func (b *StreamBatcher) Close() {
	b.mu.Lock()
	b.closed = true
	b.flushLocked()
	// Wait for any in-flight flushFn started before closed=true to finish.
	b.flushMu.Lock()
	b.flushMu.Unlock()
}
