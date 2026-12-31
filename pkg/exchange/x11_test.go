package exchange

import (
	"context"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jumpserver/koko/pkg/common"
)

func TestX11Watching(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		room := CreateRoom("x11", nil)
		var captures int
		var active context.Context
		room.SetX11Source(func(ctx context.Context, send func([]byte)) {
			captures++
			active = ctx
			send([]byte("frame"))
			<-ctx.Done()
			send([]byte("stale"))
		})
		go room.run()
		defer room.stop()
		var frame string
		watch := func() func() {
			return room.WatchX11(func(p []byte) { frame = string(p) })
		}
		stop := watch()
		synctest.Wait()
		frame = ""
		leave := watch()
		stop()
		synctest.Wait()
		if captures != 1 || active.Err() != nil || frame != "frame" {
			t.Fatal("late viewer did not share the active source and its snapshot")
		}
		room.Broadcast(&RoomMessage{Event: PermExpiredEvent})
		synctest.Wait()
		stop = watch()
		synctest.Wait()
		if captures != 1 || active.Err() == nil || frame != "" {
			t.Fatal("expired permission retained a frame or active source")
		}
		room.Broadcast(&RoomMessage{Event: PermValidEvent})
		synctest.Wait()
		if captures != 2 || frame != "frame" {
			t.Fatal("viewers did not resume")
		}
		stop()
		leave()
		synctest.Wait()
		if active.Err() == nil {
			t.Fatal("capture continued without viewers")
		}
	})
}

func TestRedisX11Snapshot(t *testing.T) {
	socket := os.Getenv("KOKO_TEST_REDIS_SOCKET")
	if socket == "" {
		t.Skip("requires a dedicated Redis test socket")
	}
	node := func() *redisRoomManager {
		m, err := newRedisManager(Config{Network: "unix", Addr: socket, DialTimeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		return m
	}
	owner := node()
	room := CreateRoom(common.UUID(), nil)
	const image = "\xff\xd8\x00\xff\xd9"
	stopped := make(chan struct{}, 2)
	room.SetX11Source(func(ctx context.Context, send func([]byte)) {
		send([]byte(image))
		<-ctx.Done()
		stopped <- struct{}{}
	})
	owner.Add(room)
	defer owner.Delete(room)
	watch := func(m *redisRoomManager) func() {
		remote := m.Get(room.Id)
		if remote == nil {
			t.Fatal("remote room unavailable")
		}
		got := make(chan struct{})
		received := sync.OnceFunc(func() { close(got) })
		stop := remote.WatchX11(func(p []byte) {
			if string(p) == image {
				received()
			}
		})
		select {
		case <-got:
		case <-time.After(3 * time.Second):
			t.Fatal("missing static X11 snapshot")
		}
		return stop
	}
	first, second := node(), node()
	leave := watch(first)
	stop := watch(second)
	leave()
	watch(first)()
	stop()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("remote viewers left but source is still running")
	}
}
