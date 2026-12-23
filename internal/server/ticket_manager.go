package server

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

type ticketEntry struct {
	ticket    string
	createdAt time.Time
	expiresAt time.Time
	reusable  bool
}

type TicketManager struct {
	mu         sync.Mutex
	tickets    map[string]*ticketEntry
	defaultTTL time.Duration
	stopCh     chan struct{}
	closeOnce  sync.Once
}

func NewTicketManager(defaultTTL, sweepInterval time.Duration) *TicketManager {
	if defaultTTL <= 0 {
		defaultTTL = 30 * time.Second
	}
	tm := &TicketManager{
		tickets:    make(map[string]*ticketEntry),
		defaultTTL: defaultTTL,
		stopCh:     make(chan struct{}),
	}
	if sweepInterval > 0 {
		ticker := time.NewTicker(sweepInterval)
		go func() {
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					tm.Sweep()
				case <-tm.stopCh:
					return
				}
			}
		}()
	}
	return tm
}

func (tm *TicketManager) CreateTicket(ttl time.Duration, reusable bool) string {
	var buf [24]byte
	_, _ = rand.Read(buf[:])
	ticket := hex.EncodeToString(buf[:])
	if ttl <= 0 {
		ttl = tm.defaultTTL
	}
	now := time.Now()

	tm.mu.Lock()
	tm.tickets[ticket] = &ticketEntry{
		ticket:    ticket,
		createdAt: now,
		expiresAt: now.Add(ttl),
		reusable:  reusable,
	}
	tm.mu.Unlock()
	return ticket
}

func (tm *TicketManager) ConsumeTicket(ticket string) bool {
	if ticket == "" {
		return false
	}
	now := time.Now()

	tm.mu.Lock()
	defer tm.mu.Unlock()
	entry := tm.tickets[ticket]
	if entry == nil {
		return false
	}
	if now.After(entry.expiresAt) {
		delete(tm.tickets, ticket)
		return false
	}
	if !entry.reusable {
		delete(tm.tickets, ticket)
	}
	return true
}

func (tm *TicketManager) Sweep() {
	now := time.Now()
	tm.mu.Lock()
	defer tm.mu.Unlock()
	for k, entry := range tm.tickets {
		if now.After(entry.expiresAt) {
			delete(tm.tickets, k)
		}
	}
}

func (tm *TicketManager) Size() int {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return len(tm.tickets)
}

func (tm *TicketManager) Close() {
	tm.closeOnce.Do(func() {
		close(tm.stopCh)
		tm.mu.Lock()
		tm.tickets = make(map[string]*ticketEntry)
		tm.mu.Unlock()
	})
}
