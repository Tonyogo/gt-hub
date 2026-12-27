package terminal

import (
	"sync"
	"sync/atomic"
	"time"
)

type LogEntry struct {
	ID        int64  `json:"id"`
	Timestamp string `json:"timestamp"`
	Level     string `json:"level"`
	Message   string `json:"message"`
}

const logSubscriberBufferSize = 256

type logSubscriber struct {
	ch      chan LogEntry
	dropped atomic.Uint64
}

type LogService struct {
	mu          sync.RWMutex
	logs        []LogEntry
	nextID      int64
	maxCapacity int
	subs        map[int]*logSubscriber
	nextSubID   int
}

func NewLogService() *LogService {
	return &LogService{
		nextID:      1,
		maxCapacity: 100,
		subs:        make(map[int]*logSubscriber),
	}
}

func (s *LogService) AddLog(level, message string) LogEntry {
	switch level {
	case "error", "warn", "info", "debug":
	default:
		level = "info"
	}

	s.mu.Lock()
	entry := LogEntry{
		ID:        s.nextID,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Level:     level,
		Message:   message,
	}
	s.nextID++
	s.logs = append(s.logs, entry)
	if len(s.logs) > s.maxCapacity {
		s.logs = s.logs[len(s.logs)-s.maxCapacity:]
	}
	subs := make([]*logSubscriber, 0, len(s.subs))
	for _, sub := range s.subs {
		subs = append(subs, sub)
	}
	s.mu.Unlock()

	for _, sub := range subs {
		select {
		case sub.ch <- entry:
		default:
			sub.dropped.Add(1)
		}
	}
	return entry
}

func (s *LogService) History() []LogEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]LogEntry, len(s.logs))
	copy(out, s.logs)
	return out
}

func (s *LogService) ClearHistory() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = nil
}

func (s *LogService) SubscribeWithStats() (ch <-chan LogEntry, takeDropped func() uint64, unsub func()) {
	sub := &logSubscriber{
		ch: make(chan LogEntry, logSubscriberBufferSize),
	}
	s.mu.Lock()
	id := s.nextSubID
	s.nextSubID++
	s.subs[id] = sub
	s.mu.Unlock()

	takeDropped = func() uint64 {
		return sub.dropped.Swap(0)
	}
	unsub = func() {
		s.mu.Lock()
		if _, ok := s.subs[id]; ok {
			delete(s.subs, id)
			close(sub.ch)
		}
		s.mu.Unlock()
	}
	return sub.ch, takeDropped, unsub
}

func (s *LogService) Subscribe() (<-chan LogEntry, func()) {
	ch, _, unsub := s.SubscribeWithStats()
	return ch, unsub
}
