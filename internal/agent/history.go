package agent

import (
	"bytes"
	"regexp"
	"strings"
	"sync"
)

const (
	DefaultMaxHistoryBytes = 1 * 1024 * 1024
	DefaultMaxHistoryLines = 2000
	maxAltHistoryBytes     = 64 * 1024
)

var (
	risResetBytes     = []byte{0x1b, 'c'}
	ed3ClearBytes     = []byte{0x1b, '[', '3', 'J'}
	tuiHomeClearBytes = []byte{0x1b, '[', 'H', 0x1b, '[', '2', 'K'}
	tuiLineClearBytes = []byte{0x1b, '[', '2', 'K', 0x1b, '[', '1', 'B'}

	incompleteCSIRe = regexp.MustCompile(`^\x1b\[[0-9;:?<>! "'*]*$`)
	decModeRe       = regexp.MustCompile(`\x1b\[\?([0-9;]+)([hl])`)
)

var orderedAltMouseModes = []string{"9", "1000", "1002", "1003", "1004", "1006", "1007", "1016"}

type HistoryBuffer struct {
	mu              sync.Mutex
	chunks          [][]byte
	chunkLineCounts []int
	totalBytes      int
	totalLines      int
	altChunks       [][]byte
	altBytes        int
	altScreenMode   string
	altMouseModes   map[string]bool
	inAltScreen     bool
	pendingEsc      []byte
	maxBytes        int
	maxLines        int
	maxAltBytes     int
	clearOnED3      bool
}

func NewHistoryBuffer(maxBytes int, clearOnED3 bool, maxLines int) *HistoryBuffer {
	if maxBytes < 1 {
		maxBytes = 1
	}
	if maxLines < 1 {
		maxLines = 1
	}
	maxAlt := maxAltHistoryBytes
	if maxBytes < maxAlt {
		maxAlt = maxBytes
	}
	return &HistoryBuffer{
		altScreenMode: "1049",
		altMouseModes: map[string]bool{},
		maxBytes:      maxBytes,
		maxLines:      maxLines,
		maxAltBytes:   maxAlt,
		clearOnED3:    clearOnED3,
	}
}

func countNewlines(b []byte) int {
	return bytes.Count(b, []byte{'\n'})
}

func findNthNewlineIndex(b []byte, n int) int {
	seen := 0
	for i, c := range b {
		if c == '\n' {
			seen++
			if seen == n {
				return i
			}
		}
	}
	return -1
}

func (h *HistoryBuffer) Push(data []byte) {
	if len(data) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	var buf []byte
	if len(h.pendingEsc) > 0 {
		buf = make([]byte, len(h.pendingEsc)+len(data))
		copy(buf, h.pendingEsc)
		copy(buf[len(h.pendingEsc):], data)
		h.pendingEsc = nil
	} else {
		buf = data
	}

	if !bytes.ContainsRune(buf, 0x1b) {
		if h.inAltScreen {
			h.pushAltLocked(buf)
		} else {
			h.pushNormalLocked(buf)
		}
		return
	}

	if idx := bytes.LastIndex(buf, risResetBytes); idx != -1 {
		h.resetLocked()
		buf = buf[idx:]
	}

	if h.maxBytes >= 64 {
		searchStart := len(buf) - 32
		if searchStart < 0 {
			searchStart = 0
		}
		if lastEsc := bytes.LastIndexByte(buf, 0x1b); lastEsc != -1 && lastEsc >= searchStart {
			tail := buf[lastEsc:]
			if len(tail) == 1 || incompleteCSIRe.Match(tail) {
				h.pendingEsc = append([]byte(nil), tail...)
				buf = buf[:lastEsc]
			}
		}
	}

	if len(buf) == 0 {
		return
	}

	matches := decModeRe.FindAllSubmatchIndex(buf, -1)
	cursor := 0
	for _, m := range matches {
		seqStart, seqEnd := m[0], m[1]
		params := strings.Split(string(buf[m[2]:m[3]]), ";")
		action := string(buf[m[4]:m[5]])

		altParam := ""
		for _, p := range params {
			switch p {
			case "1049", "1047", "47":
				altParam = p
			case "9", "1000", "1002", "1003", "1004", "1006", "1007", "1016":
				if action == "h" {
					h.altMouseModes[p] = true
				} else {
					delete(h.altMouseModes, p)
				}
			}
		}

		if altParam != "" {
			if action == "h" {
				if !h.inAltScreen {
					if seqStart > cursor {
						h.pushNormalLocked(buf[cursor:seqStart])
					}
					h.inAltScreen = true
					h.altScreenMode = altParam
					h.altChunks = nil
					h.altBytes = 0
					cursor = seqEnd
				} else {
					if seqEnd > cursor {
						h.pushAltLocked(buf[cursor:seqEnd])
					}
					cursor = seqEnd
				}
			} else {
				if h.inAltScreen {
					h.inAltScreen = false
					h.altChunks = nil
					h.altBytes = 0
					cursor = seqEnd
				} else {
					if seqEnd > cursor {
						h.pushNormalLocked(buf[cursor:seqEnd])
					}
					cursor = seqEnd
				}
			}
		}
	}

	if cursor < len(buf) {
		rem := buf[cursor:]
		if h.inAltScreen {
			h.pushAltLocked(rem)
		} else {
			h.pushNormalLocked(rem)
		}
	}
}

func (h *HistoryBuffer) pushNormalLocked(buf []byte) {
	if len(buf) == 0 {
		return
	}
	isTuiRedraw := bytes.Contains(buf, tuiHomeClearBytes) || bytes.Contains(buf, tuiLineClearBytes)
	lastED3 := -1
	if h.clearOnED3 {
		lastED3 = bytes.LastIndex(buf, ed3ClearBytes)
	}
	if lastED3 != -1 {
		h.chunks = nil
		h.chunkLineCounts = nil
		h.totalBytes = 0
		h.totalLines = 0
		sliced := append([]byte(nil), buf[lastED3:]...)
		lines := 0
		if !isTuiRedraw {
			lines = countNewlines(sliced)
		}
		h.chunks = append(h.chunks, sliced)
		h.chunkLineCounts = append(h.chunkLineCounts, lines)
		h.totalBytes = len(sliced)
		h.totalLines = lines
	} else {
		copied := append([]byte(nil), buf...)
		lines := 0
		if !isTuiRedraw {
			lines = countNewlines(copied)
		}
		h.chunks = append(h.chunks, copied)
		h.chunkLineCounts = append(h.chunkLineCounts, lines)
		h.totalBytes += len(copied)
		h.totalLines += lines
	}

	effectiveMax := h.maxBytes - len(h.pendingEsc)
	if effectiveMax < 1 {
		effectiveMax = 1
	}
	for h.totalBytes > effectiveMax && len(h.chunks) > 0 {
		head := h.chunks[0]
		excess := h.totalBytes - effectiveMax
		if len(head) <= excess {
			h.totalBytes -= len(head)
			h.totalLines -= h.chunkLineCounts[0]
			h.chunks = h.chunks[1:]
			h.chunkLineCounts = h.chunkLineCounts[1:]
		} else {
			slicedHead := head[excess:]
			newHeadLines := countNewlines(slicedHead)
			h.totalLines -= h.chunkLineCounts[0] - newHeadLines
			h.chunkLineCounts[0] = newHeadLines
			h.chunks[0] = slicedHead
			h.totalBytes -= excess
			break
		}
	}

	for h.totalLines > h.maxLines && len(h.chunks) > 0 {
		head := h.chunks[0]
		headLines := h.chunkLineCounts[0]
		excessLines := h.totalLines - h.maxLines

		if headLines == 0 || headLines < excessLines {
			h.totalBytes -= len(head)
			h.totalLines -= headLines
			h.chunks = h.chunks[1:]
			h.chunkLineCounts = h.chunkLineCounts[1:]
			continue
		}

		cutIdx := findNthNewlineIndex(head, excessLines)
		if cutIdx == -1 || cutIdx == len(head)-1 {
			h.totalBytes -= len(head)
			h.totalLines -= headLines
			h.chunks = h.chunks[1:]
			h.chunkLineCounts = h.chunkLineCounts[1:]
		} else {
			remaining := head[cutIdx+1:]
			h.totalBytes -= cutIdx + 1
			h.totalLines -= excessLines
			h.chunkLineCounts[0] = headLines - excessLines
			h.chunks[0] = remaining
		}
		break
	}
}

func (h *HistoryBuffer) altHeaderBytesLocked() []byte {
	var sb strings.Builder
	sb.WriteString("\x1b[?")
	sb.WriteString(h.altScreenMode)
	sb.WriteByte('h')
	for _, mode := range orderedAltMouseModes {
		if h.altMouseModes[mode] {
			sb.WriteString("\x1b[?")
			sb.WriteString(mode)
			sb.WriteByte('h')
		}
	}
	return []byte(sb.String())
}

func (h *HistoryBuffer) pushAltLocked(buf []byte) {
	if len(buf) == 0 {
		return
	}
	copied := append([]byte(nil), buf...)
	h.altChunks = append(h.altChunks, copied)
	h.altBytes += len(copied)

	headerLen := len(h.altHeaderBytesLocked())
	effectiveMaxAlt := h.maxAltBytes - headerLen - len(h.pendingEsc)
	if effectiveMaxAlt < 1 {
		effectiveMaxAlt = 1
	}
	for h.altBytes > effectiveMaxAlt && len(h.altChunks) > 0 {
		head := h.altChunks[0]
		excess := h.altBytes - effectiveMaxAlt
		if len(head) <= excess {
			h.altBytes -= len(head)
			h.altChunks = h.altChunks[1:]
		} else {
			cut := excess
			skipped := 0
			for cut < len(head) && skipped < 3 && (head[cut]&0xc0) == 0x80 {
				cut++
				skipped++
			}
			if cut >= len(head) {
				h.altBytes -= len(head)
				h.altChunks = h.altChunks[1:]
			} else {
				h.altChunks[0] = head[cut:]
				h.altBytes -= cut
			}
			break
		}
	}
}

func (h *HistoryBuffer) Bytes() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.inAltScreen {
		total := h.totalBytes + len(h.pendingEsc)
		if total == 0 {
			return nil
		}
		out := make([]byte, 0, total)
		for _, c := range h.chunks {
			out = append(out, c...)
		}
		if len(h.pendingEsc) > 0 {
			out = append(out, h.pendingEsc...)
		}
		return out
	}

	altHeader := h.altHeaderBytesLocked()
	total := h.totalBytes + len(altHeader) + h.altBytes + len(h.pendingEsc)
	out := make([]byte, 0, total)
	for _, c := range h.chunks {
		out = append(out, c...)
	}
	out = append(out, altHeader...)
	for _, c := range h.altChunks {
		out = append(out, c...)
	}
	if len(h.pendingEsc) > 0 {
		out = append(out, h.pendingEsc...)
	}
	return out
}

func (h *HistoryBuffer) Size() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	size := h.totalBytes + len(h.pendingEsc)
	if h.inAltScreen {
		size += len(h.altHeaderBytesLocked()) + h.altBytes
	}
	return size
}

func (h *HistoryBuffer) Reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.resetLocked()
}

func (h *HistoryBuffer) resetLocked() {
	h.chunks = nil
	h.chunkLineCounts = nil
	h.totalBytes = 0
	h.totalLines = 0
	h.altChunks = nil
	h.altBytes = 0
	h.altScreenMode = "1049"
	h.altMouseModes = map[string]bool{}
	h.inAltScreen = false
	h.pendingEsc = nil
}
