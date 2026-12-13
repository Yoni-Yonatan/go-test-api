package store

import (
	"crypto/rand"
	"fmt"
	"sync"

	"server/models"
)

type MemoryStore struct {
	mu       sync.RWMutex
	payments map[string]*models.Payment
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		payments: make(map[string]*models.Payment),
	}
}

func (s *MemoryStore) Create(payment *models.Payment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.payments[payment.ID] = payment
}

func (s *MemoryStore) Get(id string) (*models.Payment, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	payment, ok := s.payments[id]
	return payment, ok
}

func (s *MemoryStore) UpdateStatus(id, status string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if payment, ok := s.payments[id]; ok {
		payment.Status = status
		return true
	}
	return false
}

func (s *MemoryStore) List() []*models.Payment {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]*models.Payment, 0, len(s.payments))
	for _, p := range s.payments {
		result = append(result, p)
	}
	return result
}

func GenerateID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}