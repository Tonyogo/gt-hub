package protocol

import (
	"context"
	"sync"
	"sync/atomic"
)

const (
	DefaultWSQueueMaxBytes     int64 = 8 * 1024 * 1024
	DefaultStreamQueueMaxBytes int64 = 4 * 1024 * 1024
)

type AsyncFrame struct {
	Binary  bool
	Data    []byte
	Release func() // Optional hook invoked exactly once after Data is written or dropped.
}

type frameRing struct {
	buf   []AsyncFrame
	head  int
	tail  int
	count int
}

func (r *frameRing) len() int {
	return r.count
}

func (r *frameRing) push(f AsyncFrame) {
	if r.count == len(r.buf) {
		newCap := len(r.buf) * 2
		if newCap == 0 {
			newCap = 16
		}
		nb := make([]AsyncFrame, newCap)
		if r.count > 0 {
			first := copy(nb, r.buf[r.head:])
			if r.head > 0 && first < r.count {
				copy(nb[first:], r.buf[:r.tail])
			}
		}
		r.buf = nb
		r.head = 0
		r.tail = r.count
	}
	r.buf[r.tail] = f
	r.tail++
	if r.tail == len(r.buf) {
		r.tail = 0
	}
	r.count++
}

func (r *frameRing) pop() AsyncFrame {
	f := r.buf[r.head]
	r.buf[r.head] = AsyncFrame{}
	r.head++
	if r.head == len(r.buf) {
		r.head = 0
	}
	r.count--
	if r.count == 0 {
		if len(r.buf) > 1024 {
			r.buf = nil
		}
		r.head = 0
		r.tail = 0
	}
	return f
}

func (r *frameRing) drainReleases(dst []func()) []func() {
	if r.count == 0 {
		return dst
	}
	idx := r.head
	for i := 0; i < r.count; i++ {
		if rel := r.buf[idx].Release; rel != nil {
			dst = append(dst, rel)
		}
		r.buf[idx] = AsyncFrame{}
		idx++
		if idx == len(r.buf) {
			idx = 0
		}
	}
	r.head = 0
	r.tail = 0
	r.count = 0
	if len(r.buf) > 1024 {
		r.buf = nil
	}
	return dst
}

type AsyncWriterOptions struct {
	MaxBytes             int64
	EnablePriority       bool
	HighPriorityMaxBytes int64
	WriteFn              func(AsyncFrame) error
	OnAbort              func()
	OnError              func(error)
}

// AsyncWriter is a bounded, non-blocking FIFO writer backed by a single drain goroutine.
// When EnablePriority is true, high-priority frames enqueued via EnqueuePriority* are always
// drained before normal frames enqueued via Enqueue*, and maintain their own headroom.
// It never holds its internal mutex while calling WriteFn, OnAbort, OnError, or Release hooks.
type AsyncWriter struct {
	maxBytes       int64
	enablePriority bool
	highMaxBytes   int64
	writeFn        func(AsyncFrame) error
	onAbort        func()
	onError        func(error)

	mu             sync.Mutex
	cond           *sync.Cond
	spaceCond      *sync.Cond
	highQueue      frameRing
	queue          frameRing
	highBuffered   int64
	normalBuffered int64
	spaceWaiters   int
	closed         bool
	aborted        bool
	failed         bool
	buffered       atomic.Int64

	abortOnce sync.Once
	errOnce   sync.Once
	done      chan struct{}
}

func NewAsyncWriter(opts AsyncWriterOptions) *AsyncWriter {
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultWSQueueMaxBytes
	}
	highMaxBytes := opts.HighPriorityMaxBytes
	if opts.EnablePriority && highMaxBytes <= 0 {
		highMaxBytes = maxBytes
	}
	w := &AsyncWriter{
		maxBytes:       maxBytes,
		enablePriority: opts.EnablePriority,
		highMaxBytes:   highMaxBytes,
		writeFn:        opts.WriteFn,
		onAbort:        opts.OnAbort,
		onError:        opts.OnError,
		done:           make(chan struct{}),
	}
	w.cond = sync.NewCond(&w.mu)
	w.spaceCond = sync.NewCond(&w.mu)
	go w.drainLoop()
	return w
}

// Enqueue appends a copy of frame.Data to the FIFO queue.
// It returns false without blocking if the writer is closed/failed or if adding
// frame.Data would exceed MaxBytes. Caller's Release hook is never invoked.
func (w *AsyncWriter) Enqueue(frame AsyncFrame) bool {
	return w.enqueueInternal(frame, true)
}

// EnqueueOwned transfers ownership of frame.Data to the AsyncWriter without copying.
// If EnqueueOwned returns true, frame.Release (if non-nil) is invoked exactly once
// outside the mutex after WriteFn finishes or when dropped. If false, frame.Release
// is NOT invoked and the caller remains responsible for releasing it.
func (w *AsyncWriter) EnqueueOwned(frame AsyncFrame) bool {
	return w.enqueueInternal(frame, false)
}

func (w *AsyncWriter) enqueueInternal(frame AsyncFrame, copyData bool) bool {
	if w == nil {
		return false
	}
	frameLen := int64(len(frame.Data))
	queued := frame
	if copyData {
		cp := make([]byte, len(frame.Data))
		copy(cp, frame.Data)
		queued = AsyncFrame{Binary: frame.Binary, Data: cp}
	}

	w.mu.Lock()
	if w.closed || w.aborted || w.failed || w.normalBuffered+frameLen > w.maxBytes {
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

// EnqueuePriority appends a copy of frame.Data to the high-priority FIFO queue when
// EnablePriority is enabled (or falls back to Enqueue otherwise).
func (w *AsyncWriter) EnqueuePriority(frame AsyncFrame) bool {
	return w.enqueuePriorityInternal(frame, true)
}

// EnqueuePriorityOwned transfers ownership of frame.Data to the high-priority FIFO
// queue without copying (or falls back to EnqueueOwned when priority is disabled).
// On true return, frame.Release is invoked exactly once outside the mutex; on false,
// it is NOT invoked.
func (w *AsyncWriter) EnqueuePriorityOwned(frame AsyncFrame) bool {
	return w.enqueuePriorityInternal(frame, false)
}

func (w *AsyncWriter) enqueuePriorityInternal(frame AsyncFrame, copyData bool) bool {
	if w == nil {
		return false
	}
	if !w.enablePriority {
		return w.enqueueInternal(frame, copyData)
	}
	frameLen := int64(len(frame.Data))
	queued := frame
	if copyData {
		cp := make([]byte, len(frame.Data))
		copy(cp, frame.Data)
		queued = AsyncFrame{Binary: frame.Binary, Data: cp}
	}

	w.mu.Lock()
	if w.closed || w.aborted || w.failed || w.highBuffered+frameLen > w.highMaxBytes {
		w.mu.Unlock()
		return false
	}
	w.highQueue.push(queued)
	w.highBuffered += frameLen
	w.buffered.Add(frameLen)
	w.cond.Signal()
	w.mu.Unlock()
	return true
}

// EnqueueWait appends a copy of frame.Data to the normal FIFO queue, blocking only until
// normalBuffered + len(frame.Data) <= MaxBytes - reserveBytes, the context is
// canceled, or the writer closes/fails.
func (w *AsyncWriter) EnqueueWait(ctx context.Context, frame AsyncFrame, reserveBytes int64) bool {
	return w.enqueueWaitInternal(ctx, frame, reserveBytes, true)
}

// EnqueueWaitOwned transfers ownership of frame.Data without copying, blocking until
// space is available, ctx is canceled, or the writer closes/fails. On true return,
// frame.Release is invoked exactly once outside the mutex; on false, it is NOT invoked.
func (w *AsyncWriter) EnqueueWaitOwned(ctx context.Context, frame AsyncFrame, reserveBytes int64) bool {
	return w.enqueueWaitInternal(ctx, frame, reserveBytes, false)
}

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

	queued := frame
	if copyData {
		cp := make([]byte, len(frame.Data))
		copy(cp, frame.Data)
		queued = AsyncFrame{Binary: frame.Binary, Data: cp}
	}

	w.mu.Lock()
	// Fast path: room available immediately -> zero context.AfterFunc overhead.
	if !w.closed && !w.aborted && !w.failed && w.normalBuffered+frameLen <= limit {
		w.queue.push(queued)
		w.normalBuffered += frameLen
		w.buffered.Add(frameLen)
		w.cond.Signal()
		w.mu.Unlock()
		return true
	}

	// Slow path: need to wait. Register context cancellation only once.
	if ctx != nil && ctx.Done() != nil {
		w.mu.Unlock()
		stopCancel := context.AfterFunc(ctx, func() {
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

func (w *AsyncWriter) BufferedBytes() int64 {
	if w == nil {
		return 0
	}
	return w.buffered.Load()
}

func (w *AsyncWriter) dropQueuesLocked(dst []func()) []func() {
	dst = w.highQueue.drainReleases(dst)
	dst = w.queue.drainReleases(dst)
	w.highBuffered = 0
	w.normalBuffered = 0
	w.buffered.Store(0)
	return dst
}

// Close stops accepting new frames. If drain is true, previously queued frames
// are written before the drain goroutine exits. If drain is false, queued frames
// are dropped, their Release hooks are called outside the mutex, and OnAbort is
// invoked to unblock an active write.
func (w *AsyncWriter) Close(drain bool) {
	if w == nil {
		return
	}
	shouldAbort := false
	var releases []func()
	w.mu.Lock()
	if !w.closed {
		w.closed = true
	}
	if !drain && !w.aborted {
		w.aborted = true
		releases = w.dropQueuesLocked(releases)
		shouldAbort = true
	}
	w.cond.Broadcast()
	if w.spaceCond != nil {
		w.spaceCond.Broadcast()
	}
	w.mu.Unlock()

	for _, rel := range releases {
		rel()
	}
	if shouldAbort && w.onAbort != nil {
		w.abortOnce.Do(w.onAbort)
	}
}

func (w *AsyncWriter) Wait() {
	if w == nil {
		return
	}
	<-w.done
}

func (w *AsyncWriter) drainLoop() {
	defer close(w.done)
	for {
		w.mu.Lock()
		for w.highQueue.len() == 0 && w.queue.len() == 0 && !w.closed && !w.aborted && !w.failed {
			w.cond.Wait()
		}
		if w.aborted || w.failed || (w.highQueue.len() == 0 && w.queue.len() == 0 && w.closed) {
			var releases []func()
			if w.aborted || w.failed {
				releases = w.dropQueuesLocked(releases)
				if w.spaceCond != nil {
					w.spaceCond.Broadcast()
				}
			}
			w.mu.Unlock()
			for _, rel := range releases {
				rel()
			}
			return
		}
		var frame AsyncFrame
		if w.highQueue.len() > 0 {
			frame = w.highQueue.pop()
			w.highBuffered -= int64(len(frame.Data))
		} else {
			frame = w.queue.pop()
			w.normalBuffered -= int64(len(frame.Data))
			if w.spaceWaiters > 0 && w.spaceCond != nil {
				w.spaceCond.Signal()
			}
		}
		w.buffered.Add(-int64(len(frame.Data)))
		w.mu.Unlock()

		var err error
		if w.writeFn != nil {
			err = w.writeFn(frame)
		}
		if frame.Release != nil {
			frame.Release()
		}
		if err != nil {
			w.mu.Lock()
			w.failed = true
			w.closed = true
			releases := w.dropQueuesLocked(nil)
			w.cond.Broadcast()
			if w.spaceCond != nil {
				w.spaceCond.Broadcast()
			}
			w.mu.Unlock()
			for _, rel := range releases {
				rel()
			}
			if w.onError != nil {
				w.errOnce.Do(func() { w.onError(err) })
			}
			return
		}
	}
}
