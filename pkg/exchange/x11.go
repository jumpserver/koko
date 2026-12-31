package exchange

import (
	"context"
	"sync"
)

// X11 watches share one source and one immutable JPEG, outside terminal history.
type x11Stream struct {
	mu       sync.Mutex
	source   func(context.Context, func([]byte))
	watchers map[uint64]func([]byte)
	nextID   uint64
	cancel   context.CancelFunc
	latest   []byte
	paused   bool
}

// SetX11Source must be called before registering the room.
func (r *Room) SetX11Source(source func(context.Context, func([]byte))) {
	r.x11 = &x11Stream{source: source, watchers: make(map[uint64]func([]byte))}
}

// WatchX11 subscribes an authorized viewer. send must enqueue without blocking
// or reentering the room. A nil frame clears the viewer.
func (r *Room) WatchX11(send func([]byte)) func() {
	s := r.x11
	if s == nil {
		return func() {}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watchers == nil {
		return func() {}
	}
	s.nextID++
	id := s.nextID
	s.watchers[id] = send
	if s.latest != nil {
		send(s.latest)
	}
	s.update()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.watchers, id)
		if len(s.watchers) == 0 {
			s.update()
		}
	}
}

func (r *Room) pauseX11(paused bool) {
	s := r.x11
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-r.done:
		s.emit(nil)
		s.watchers = nil
	default:
		s.paused = paused
		if paused {
			s.emit(nil)
		}
	}
	s.update()
}

func (s *x11Stream) emit(frame []byte) {
	s.latest = frame
	for _, send := range s.watchers {
		send(frame)
	}
}

// Called with the lock held. Wait for the old source to exit before starting
// another one, including when a viewer rejoins during cancellation.
func (s *x11Stream) update() {
	if s.paused || len(s.watchers) == 0 {
		s.latest = nil
		if s.cancel != nil {
			s.cancel()
		}
		return
	}
	if s.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go func() {
		defer cancel()
		s.source(ctx, func(frame []byte) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if ctx.Err() == nil {
				s.emit(frame)
			}
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		s.cancel = nil
		if ctx.Err() != nil {
			s.update()
		} else if s.latest != nil {
			s.emit(nil)
		}
	}()
}
