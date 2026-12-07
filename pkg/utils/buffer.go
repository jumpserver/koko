package utils

import (
	"bytes"
	"sync"
)

type SyncBuffer struct {
	maxSize int
	mu      sync.Mutex
	b       bytes.Buffer
}

func (s *SyncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := len(p)
	if s.maxSize > 0 {
		p = p[:min(n, s.maxSize-s.b.Len())]
	}
	// Consume the full write even when only its prefix is recorded.
	_, err := s.b.Write(p)
	return n, err
}

func (s *SyncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func NewMaxSizeBuffer(maxSize int) *SyncBuffer {
	return &SyncBuffer{
		maxSize: maxSize,
		b:       bytes.Buffer{},
	}
}
