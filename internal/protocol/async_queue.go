package protocol

import (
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
	MaxBytes int64
	WriteFn  func(AsyncFrame) error
	OnAbort  func()
	OnError  func(error)
}

// AsyncWriter is a bounded, non-blocking FIFO writer backed by a single drain goroutine.
// It never holds its internal mutex while calling WriteFn, OnAbort, or OnError.
type AsyncWriter struct {
	maxBytes int64
	writeFn  func(AsyncFrame) error
	onAbort  func()
	onError  func(error)

	mu       sync.Mutex
	cond     *sync.Cond
	queue    []AsyncFrame
	closed   bool
	aborted  bool
	failed   bool
	buffered atomic.Int64

	abortOnce sync.Once
	errOnce   sync.Once
	done      chan struct{}
}

func NewAsyncWriter(opts AsyncWriterOptions) *AsyncWriter {
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultWSQueueMaxBytes
	}
	w := &AsyncWriter{
		maxBytes: maxBytes,
		writeFn:  opts.WriteFn,
		onAbort:  opts.OnAbort,
		onError:  opts.OnError,
		done:     make(chan struct{}),
	}
	w.cond = sync.NewCond(&w.mu)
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
	if w.buffered.Load()+frameLen > w.maxBytes {
		w.mu.Unlock()
		return false
	}
	w.queue = append(w.queue, AsyncFrame{
		Binary: frame.Binary,
		Data:   cp,
	})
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
		w.queue = nil
		w.buffered.Store(0)
		shouldAbort = true
	}
	w.cond.Broadcast()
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
		for len(w.queue) == 0 && !w.closed && !w.aborted && !w.failed {
			w.cond.Wait()
		}
		if w.aborted || w.failed || (len(w.queue) == 0 && w.closed) {
			if w.aborted || w.failed {
				w.queue = nil
				w.buffered.Store(0)
			}
			w.mu.Unlock()
			return
		}
		frame := w.queue[0]
		w.queue[0] = AsyncFrame{}
		w.queue = w.queue[1:]
		if len(w.queue) == 0 {
			w.queue = nil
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
			w.queue = nil
			w.buffered.Store(0)
			w.cond.Broadcast()
			w.mu.Unlock()
			if w.onError != nil {
				w.errOnce.Do(func() { w.onError(err) })
			}
			return
		}
	}
}
