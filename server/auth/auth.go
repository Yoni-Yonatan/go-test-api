package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"sync"

	"server/models"
)

var (
	ErrInvalidToken = errors.New("invalid API token")
	ErrTokenMissing = errors.New("API token missing")
)

type MerchantStore struct {
	mu        sync.RWMutex
	merchants map[string]*models.Merchant
	byToken   map[string]*models.Merchant
}

func NewMerchantStore() *MerchantStore {
	return &MerchantStore{
		merchants: make(map[string]*models.Merchant),
		byToken:   make(map[string]*models.Merchant),
	}
}

func HashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

func (s *MerchantStore) Create(merchant *models.Merchant) {
	s.mu.Lock()
	defer s.mu.Unlock()
	merchant.APITokenHash = HashToken(merchant.APITokenHash)
	s.merchants[merchant.ID] = merchant
	s.byToken[merchant.APITokenHash] = merchant
}

func (s *MerchantStore) GetByToken(token string) (*models.Merchant, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	hash := HashToken(token)
	merchant, ok := s.byToken[hash]
	return merchant, ok
}

func (s *MerchantStore) VerifyToken(token string) (*models.Merchant, error) {
	if token == "" {
		return nil, ErrTokenMissing
	}
	merchant, ok := s.GetByToken(token)
	if !ok {
		return nil, ErrInvalidToken
	}
	if !merchant.Active {
		return nil, ErrInvalidToken
	}
	return merchant, nil
}

func ConstantTimeCompare(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}