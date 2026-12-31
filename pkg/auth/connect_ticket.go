package auth

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/sdk-go/model"
)

const (
	connectTicketHeader      = "X-Koko-Connect-Ticket"
	connectTicketQuery       = "ticket"
	connectTicketDefaultTTL  = 30 * time.Minute
	connectTicketCleanupStep = time.Minute
)

type ConnectTicket struct {
	ID        string            `json:"id"`
	User      *model.User       `json:"user"`
	Headers   map[string]string `json:"headers"`
	TokenID   string            `json:"token_id"`
	OrgID     string            `json:"org_id"`
	ExpiresAt time.Time         `json:"expires_at"`
}

type TicketStore interface {
	Create(user *model.User, headers map[string]string, tokenID string, orgID string) (*ConnectTicket, error)
	Get(ticketID string) (*ConnectTicket, bool)
	Delete(ticketID string)
	Close() error
}

type ConnectTicketStore struct {
	mu        sync.RWMutex
	items     map[string]*ConnectTicket
	done      chan struct{}
	closeOnce sync.Once
}

func NewConnectTicketStore() *ConnectTicketStore {
	store := &ConnectTicketStore{
		items: make(map[string]*ConnectTicket),
		done:  make(chan struct{}),
	}
	go store.runGC()
	return store
}

func (s *ConnectTicketStore) Create(user *model.User, headers map[string]string, tokenID string, orgID string) (*ConnectTicket, error) {
	ticket := newConnectTicket(user, headers, tokenID, orgID)

	s.mu.Lock()
	s.items[ticket.ID] = ticket
	s.mu.Unlock()

	return ticket, nil
}

func newConnectTicket(user *model.User, headers map[string]string, tokenID string, orgID string) *ConnectTicket {
	return &ConnectTicket{
		ID:        common.UUID(),
		User:      cloneUser(user),
		Headers:   cloneHeaders(headers),
		TokenID:   strings.TrimSpace(tokenID),
		OrgID:     strings.TrimSpace(orgID),
		ExpiresAt: time.Now().Add(connectTicketDefaultTTL),
	}
}

func (s *ConnectTicketStore) Get(ticketID string) (*ConnectTicket, bool) {
	if ticketID == "" {
		return nil, false
	}

	now := time.Now()

	s.mu.RLock()
	ticket, ok := s.items[ticketID]
	s.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if now.After(ticket.ExpiresAt) {
		s.mu.Lock()
		delete(s.items, ticketID)
		s.mu.Unlock()
		return nil, false
	}

	return ticket, true
}

func (s *ConnectTicketStore) Delete(ticketID string) {
	s.mu.Lock()
	delete(s.items, ticketID)
	s.mu.Unlock()
}

func (s *ConnectTicketStore) Close() error {
	s.closeOnce.Do(func() {
		close(s.done)
	})
	return nil
}

func (s *ConnectTicketStore) runGC() {
	ticker := time.NewTicker(connectTicketCleanupStep)
	defer ticker.Stop()

	for {
		select {
		case <-s.done:
			return
		case now := <-ticker.C:
			s.mu.Lock()
			for id, ticket := range s.items {
				if now.After(ticket.ExpiresAt) {
					delete(s.items, id)
				}
			}
			s.mu.Unlock()
		}
	}
}

type ticketStoreRouter struct {
	mu    sync.RWMutex
	store TicketStore
}

func (r *ticketStoreRouter) current() TicketStore {
	r.mu.RLock()
	store := r.store
	r.mu.RUnlock()
	return store
}

func (r *ticketStoreRouter) swap(next TicketStore) TicketStore {
	r.mu.Lock()
	prev := r.store
	r.store = next
	r.mu.Unlock()
	return prev
}

func (r *ticketStoreRouter) Create(user *model.User, headers map[string]string, tokenID string, orgID string) (*ConnectTicket, error) {
	return r.current().Create(user, headers, tokenID, orgID)
}

func (r *ticketStoreRouter) Get(ticketID string) (*ConnectTicket, bool) {
	return r.current().Get(ticketID)
}

func (r *ticketStoreRouter) Delete(ticketID string) {
	r.current().Delete(ticketID)
}

func (r *ticketStoreRouter) Close() error {
	return r.current().Close()
}

func InitConnectTickets(cfg config.Config) error {
	var (
		next TicketStore
		err  error
	)
	if strings.EqualFold(cfg.ShareRoomType, "redis") {
		next, err = NewRedisConnectTicketStore(cfg)
		if err != nil {
			return err
		}
	} else {
		next = NewConnectTicketStore()
	}
	if prev := ConnectTickets.swap(next); prev != nil {
		_ = prev.Close()
	}
	return nil
}

func CloseConnectTickets() error {
	prev := ConnectTickets.swap(NewConnectTicketStore())
	if prev == nil {
		return nil
	}
	return prev.Close()
}

func RequestConnectTicket(req *http.Request) string {
	if req == nil {
		return ""
	}
	if ticket := strings.TrimSpace(req.Header.Get(connectTicketHeader)); ticket != "" {
		return ticket
	}
	return strings.TrimSpace(req.URL.Query().Get(connectTicketQuery))
}

func cloneHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return map[string]string{}
	}
	cloned := make(map[string]string, len(headers))
	for key, value := range headers {
		cloned[key] = value
	}
	return cloned
}

func cloneUser(user *model.User) *model.User {
	if user == nil {
		return nil
	}
	cloned := *user
	return &cloned
}

var ConnectTickets = &ticketStoreRouter{store: NewConnectTicketStore()}
