package donation

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
	"time"
)

// Memory — хранилище в памяти для быстрых тестов обработчиков.
type Memory struct {
	mu     sync.Mutex
	byKey  map[string]memEntry
	byID   map[string]Donation
	PingFn func() error
}

type memEntry struct {
	hash string
	id   string
}

func NewMemory() *Memory {
	return &Memory{byKey: map[string]memEntry{}, byID: map[string]Donation{}}
}

func (m *Memory) Create(_ context.Context, key, hash string, n NewDonation) (Donation, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if e, ok := m.byKey[key]; ok {
		if e.hash != hash {
			return Donation{}, false, ErrKeyReuse
		}
		return m.byID[e.id], false, nil
	}
	d := Donation{
		ID:          newID(),
		AmountMinor: n.AmountMinor,
		Currency:    n.Currency,
		CampaignID:  n.CampaignID,
		Status:      StatusPending,
		CreatedAt:   time.Now().UTC(),
	}
	m.byKey[key] = memEntry{hash: hash, id: d.ID}
	m.byID[d.ID] = d
	return d, true, nil
}

func (m *Memory) Get(_ context.Context, id string) (Donation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.byID[id]
	if !ok {
		return Donation{}, ErrNotFound
	}
	return d, nil
}

func (m *Memory) Ping(context.Context) error {
	if m.PingFn != nil {
		return m.PingFn()
	}
	return nil
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
