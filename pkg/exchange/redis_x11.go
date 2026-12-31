package exchange

import (
	"context"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/jumpserver/koko/pkg/logger"
)

const (
	x11Watch   = "X11Watch"
	x11Unwatch = "X11Unwatch"
	x11MaxSize = 2 << 20
)

type x11Lease struct {
	id   string
	last time.Time
}

// One publisher for all remote nodes watching this room. Only a wake-up is
// queued: a slow Publish never blocks capture or accumulates obsolete frames.
type redisX11 struct {
	watchers map[string]x11Lease
	changed  chan struct{}
	cancel   context.CancelFunc
}

func (s *redisUserConState) handleX11(room *Room, req subscribeRequest) {
	if _, joined := s.subscribers[req.ManagerId]; !joined || room == nil || room.x11 == nil {
		return
	}
	if req.Event == x11Unwatch {
		if s.x11 != nil && s.x11.watchers[req.ManagerId].id == req.ReqId {
			s.stopX11(req.ManagerId)
		}
		return
	}
	if s.x11 == nil {
		ctx, cancel := context.WithCancel(context.Background())
		s.x11 = &redisX11{
			watchers: make(map[string]x11Lease),
			changed:  make(chan struct{}, 1),
			cancel:   cancel,
		}
		go s.x11.publish(ctx, room, s.channel)
	} else if s.x11.watchers[req.ManagerId].id != req.ReqId {
		// A new subscriber also needs the last frame of a static desktop.
		s.x11.notify(nil)
	}
	s.x11.watchers[req.ManagerId] = x11Lease{req.ReqId, time.Now()}
}

func (s *redisUserConState) stopX11(manager string) {
	if s.x11 == nil {
		return
	}
	delete(s.x11.watchers, manager)
	if len(s.x11.watchers) == 0 {
		s.x11.cancel()
		s.x11 = nil
	}
}

func (p *redisX11) notify([]byte) {
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

func (p *redisX11) publish(ctx context.Context, room *Room, ch *redisChannel) {
	defer room.WatchX11(p.notify)()
	channel := createSessionChannel(room.Id + ".x11")
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-room.Done():
			return
		case <-ch.done:
			return
		case <-p.changed:
		case <-retry:
		}
		retry = nil
		room.x11.mu.Lock()
		frame := room.x11.latest
		room.x11.mu.Unlock()
		if len(frame) > x11MaxSize {
			continue
		}
		if err := ch.manager.client.Publish(ctx, channel, frame).Err(); err != nil && ctx.Err() == nil {
			logger.Errorf("Redis room %s X11 publish: %s", room.Id, err)
			retry = time.After(time.Second)
		}
	}
}

// The proxy subscribes before requesting a snapshot, including on reconnect.
// No image is stored in Redis or forwarded to the terminal input channel.
func (m *redisRoomManager) watchX11(ctx context.Context, roomID string, send func([]byte)) {
	channel := createSessionChannel(roomID + ".x11")
	sub := m.client.Subscribe(ctx, channel)
	defer sub.Close()
	events := sub.ChannelWithSubscriptions(ctx, 1)
	ticker := time.NewTicker(managerHeartbeat)
	defer ticker.Stop()
	var req subscribeRequest
	defer func() {
		if req.ReqId != "" {
			req.Event = x11Unwatch
			_ = m.publishRequest(&req)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if req.ReqId == "" {
				continue
			}
		case event, ok := <-events:
			if !ok {
				return
			}
			switch msg := event.(type) {
			case *redis.Subscription:
				if req.ReqId != "" {
					send(nil)
				}
				req = m.createRoomEventRequest(roomID, x11Watch)
			case *redis.Message:
				if len(msg.Payload) == 0 {
					send(nil)
				} else if len(msg.Payload) <= x11MaxSize {
					send([]byte(msg.Payload))
				}
				continue
			}
		}
		if err := m.publishRequest(&req); err != nil && ctx.Err() == nil {
			logger.Errorf("Redis room %s X11 subscribe: %s", roomID, err)
		}
	}
}
