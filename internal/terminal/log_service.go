package terminal

import (
	"sync"
	"time"
)

type LogEntry struct {
	ID        int64  `json:"id"`
	Timestamp string `json:"timestamp"`
	Level     string `json:"level"`
	Message   string `json:"message"`
}

type LogService struct {
	mu          sync.RWMutex
	logs        []LogEntry
	nextID      int64
	maxCapacity int
	subs        map[int]chan LogEntry
	nextSubID   int
}

func NewLogService() *LogService {
	return &LogService{
		nextID:      1,
		maxCapacity: 100,
		subs:        make(map[int]chan LogEntry),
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
	subs := make([]chan LogEntry, 0, len(s.subs))
	for _, ch := range s.subs {
		subs = append(subs, ch)
	}
	s.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- entry:
		default:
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

func (s *LogService) Subscribe() (<-chan LogEntry, func()) {
	ch := make(chan LogEntry, 64)
	s.mu.Lock()
	id := s.nextSubID
	s.nextSubID++
	s.subs[id] = ch
	s.mu.Unlock()

	unsub := func() {
		s.mu.Lock()
		if _, ok := s.subs[id]; ok {
			delete(s.subs, id)
			close(ch)
		}
		s.mu.Unlock()
	}
	return ch, unsub
}
