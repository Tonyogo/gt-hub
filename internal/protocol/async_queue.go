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
	Binary bool
	Data   []byte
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
// When EnablePriority is true, high-priority frames enqueued via EnqueuePriority are always
// drained before normal frames enqueued via Enqueue, and maintain their own headroom.
// It never holds its internal mutex while calling WriteFn, OnAbort, or OnError.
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
	highQueue      []AsyncFrame
	queue          []AsyncFrame
	highBuffered   int64
	normalBuffered int64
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
// frame.Data would exceed MaxBytes.
func (w *AsyncWriter) Enqueue(frame AsyncFrame) bool {
	if w == nil {
		return false
	}
	frameLen := int64(len(frame.Data))
	cp := make([]byte, len(frame.Data))
	copy(cp, frame.Data)

	w.mu.Lock()
	if w.closed || w.aborted || w.failed {
		w.mu.Unlock()
		return false
	}
	if w.normalBuffered+frameLen > w.maxBytes {
		w.mu.Unlock()
		return false
	}
	w.queue = append(w.queue, AsyncFrame{
		Binary: frame.Binary,
		Data:   cp,
	})
	w.normalBuffered += frameLen
	w.buffered.Add(frameLen)
	w.cond.Signal()
	w.mu.Unlock()
	return true
}

// EnqueuePriority appends a copy of frame.Data to the high-priority FIFO queue when
// EnablePriority is enabled (or falls back to Enqueue otherwise).
func (w *AsyncWriter) EnqueuePriority(frame AsyncFrame) bool {
	if w == nil {
		return false
	}
	if !w.enablePriority {
		return w.Enqueue(frame)
	}
	frameLen := int64(len(frame.Data))
	cp := make([]byte, len(frame.Data))
	copy(cp, frame.Data)

	w.mu.Lock()
	if w.closed || w.aborted || w.failed {
		w.mu.Unlock()
		return false
	}
	if w.highBuffered+frameLen > w.highMaxBytes {
		w.mu.Unlock()
		return false
	}
	w.highQueue = append(w.highQueue, AsyncFrame{
		Binary: frame.Binary,
		Data:   cp,
	})
	w.highBuffered += frameLen
	w.buffered.Add(frameLen)
	w.cond.Signal()
	w.mu.Unlock()
	return true
}

// EnqueueWait appends frame.Data to the normal FIFO queue, blocking only until
// normalBuffered + len(frame.Data) <= MaxBytes - reserveBytes, the context is
// canceled, or the writer closes/fails.
func (w *AsyncWriter) EnqueueWait(ctx context.Context, frame AsyncFrame, reserveBytes int64) bool {
	if w == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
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

	cp := make([]byte, len(frame.Data))
	copy(cp, frame.Data)

	if ctx != nil && ctx.Done() != nil {
		stopCancel := context.AfterFunc(ctx, func() {
			w.mu.Lock()
			if w.spaceCond != nil {
				w.spaceCond.Broadcast()
			}
			w.mu.Unlock()
		})
		defer stopCancel()
	}

	w.mu.Lock()
	for !w.closed && !w.aborted && !w.failed && (ctx == nil || ctx.Err() == nil) && w.normalBuffered+frameLen > limit {
		w.spaceCond.Wait()
	}
	if w.closed || w.aborted || w.failed || (ctx != nil && ctx.Err() != nil) || w.normalBuffered+frameLen > w.maxBytes {
		w.mu.Unlock()
		return false
	}
	w.queue = append(w.queue, AsyncFrame{
		Binary: frame.Binary,
		Data:   cp,
	})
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

// Close stops accepting new frames. If drain is true, previously queued frames
// are written before the drain goroutine exits. If drain is false, queued frames
// are dropped and OnAbort is invoked (outside the mutex) to unblock an active write.
func (w *AsyncWriter) Close(drain bool) {
	if w == nil {
		return
	}
	shouldAbort := false
	w.mu.Lock()
	if !w.closed {
		w.closed = true
	}
	if !drain && !w.aborted {
		w.aborted = true
		w.highQueue = nil
		w.queue = nil
		w.highBuffered = 0
		w.normalBuffered = 0
		w.buffered.Store(0)
		shouldAbort = true
	}
	w.cond.Broadcast()
	if w.spaceCond != nil {
		w.spaceCond.Broadcast()
	}
	w.mu.Unlock()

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
		for len(w.highQueue) == 0 && len(w.queue) == 0 && !w.closed && !w.aborted && !w.failed {
			w.cond.Wait()
		}
		if w.aborted || w.failed || (len(w.highQueue) == 0 && len(w.queue) == 0 && w.closed) {
			if w.aborted || w.failed {
				w.highQueue = nil
				w.queue = nil
				w.highBuffered = 0
				w.normalBuffered = 0
				w.buffered.Store(0)
				if w.spaceCond != nil {
					w.spaceCond.Broadcast()
				}
			}
			w.mu.Unlock()
			return
		}
		var frame AsyncFrame
		if len(w.highQueue) > 0 {
			frame = w.highQueue[0]
			w.highQueue[0] = AsyncFrame{}
			w.highQueue = w.highQueue[1:]
			if len(w.highQueue) == 0 {
				w.highQueue = nil
			}
			w.highBuffered -= int64(len(frame.Data))
		} else {
			frame = w.queue[0]
			w.queue[0] = AsyncFrame{}
			w.queue = w.queue[1:]
			if len(w.queue) == 0 {
				w.queue = nil
			}
			w.normalBuffered -= int64(len(frame.Data))
			if w.spaceCond != nil {
				w.spaceCond.Broadcast()
			}
		}
		w.buffered.Add(-int64(len(frame.Data)))
		w.mu.Unlock()

		if w.writeFn == nil {
			continue
		}
		if err := w.writeFn(frame); err != nil {
			w.mu.Lock()
			w.failed = true
			w.closed = true
			w.highQueue = nil
			w.queue = nil
			w.highBuffered = 0
			w.normalBuffered = 0
			w.buffered.Store(0)
			w.cond.Broadcast()
			if w.spaceCond != nil {
				w.spaceCond.Broadcast()
			}
			w.mu.Unlock()
			if w.onError != nil {
				w.errOnce.Do(func() { w.onError(err) })
			}
			return
		}
	}
}
