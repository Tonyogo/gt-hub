package protocol

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

const (
	MaxBinaryHeaderBytes = 2 + 255
	PooledProxyFrameCap  = MaxBinaryHeaderBytes + MaxProxyChunkBytes // 257 + 65536
)

// PooledFrameBuf holds a pooled packet buffer sized for a maximum-length binary
// header plus MaxProxyChunkBytes payload. Release is pre-bound once per allocated
// wrapper and guarded by atomic.Bool so acquiring and releasing incur 0 allocs/op.
type PooledFrameBuf struct {
	Buf       []byte
	returned  atomic.Bool
	releaseFn func()
}

// Release returns the buffer to the pool exactly once.
func (p *PooledFrameBuf) Release() {
	if p == nil {
		return
	}
	p.releaseFn()
}

func (p *PooledFrameBuf) release() {
	if p.returned.CompareAndSwap(false, true) {
		p.Buf = p.Buf[:cap(p.Buf)]
		proxyFramePool.Put(p)
	}
}

// ReleaseFn returns the pre-bound one-shot release callback without allocating.
func (p *PooledFrameBuf) ReleaseFn() func() {
	if p == nil {
		return nil
	}
	return p.releaseFn
}

var proxyFramePool sync.Pool

func init() {
	proxyFramePool.New = func() any {
		p := &PooledFrameBuf{
			Buf: make([]byte, PooledProxyFrameCap),
		}
		p.releaseFn = p.release
		return p
	}
}

// AcquireProxyFrameBuf borrows a PooledFrameBuf from the shared pool.
func AcquireProxyFrameBuf() *PooledFrameBuf {
	p := proxyFramePool.Get().(*PooledFrameBuf)
	p.returned.Store(false)
	p.Buf = p.Buf[:cap(p.Buf)]
	return p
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
