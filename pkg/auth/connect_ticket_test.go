package auth

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/sdk-go/model"
)

func TestRedisConnectTicketStoreRoundTripAndEncryption(t *testing.T) {
	addr := strings.TrimSpace(os.Getenv("TEST_REDIS_ADDR"))
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	host, port, ok := strings.Cut(addr, ":")
	if !ok {
		t.Fatalf("invalid TEST_REDIS_ADDR: %q", addr)
	}
	cfgA := config.Config{
		RedisHost:           host,
		RedisPort:           port,
		SessionCookieSecret: "shared-secret-a",
	}
	storeA, err := NewRedisConnectTicketStore(cfgA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeA.Close() })

	storeB, err := NewRedisConnectTicketStore(cfgA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeB.Close() })

	cfgWrong := cfgA
	cfgWrong.SessionCookieSecret = "different-secret"
	storeWrong, err := NewRedisConnectTicketStore(cfgWrong)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeWrong.Close() })

	headers := map[string]string{
		"Authorization": "Bearer super-secret-token",
		"Cookie":        "jms_sessionid=secret-cookie",
	}
	ticket, err := storeA.Create(&model.User{ID: "u-1", Name: "Alice"}, headers, "tok-1", "org-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { storeA.Delete(ticket.ID) })

	// Raw Redis payload must not contain plaintext credentials.
	rawClient := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rawClient.Close() })
	raw, err := rawClient.Get(context.Background(), connectTicketRedisPrefix+ticket.ID).Result()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "super-secret-token") || strings.Contains(raw, "secret-cookie") {
		t.Fatal("redis ticket value leaked plaintext auth headers")
	}

	got, ok := storeB.Get(ticket.ID)
	if !ok || got.User == nil || got.User.ID != "u-1" || got.Headers["Authorization"] != headers["Authorization"] || got.TokenID != "tok-1" || got.OrgID != "org-1" {
		t.Fatalf("unexpected ticket from peer store: ok=%v ticket=%+v", ok, got)
	}
	if _, ok := storeWrong.Get(ticket.ID); ok {
		t.Fatal("store with mismatched secret must not decrypt ticket")
	}

	storeA.Delete(ticket.ID)
	if _, ok := storeB.Get(ticket.ID); ok {
		t.Fatal("deleted ticket must not remain readable")
	}

	storeTTL, err := NewRedisConnectTicketStore(cfgA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeTTL.Close() })
	storeTTL.ttl = 150 * time.Millisecond
	ephemeral, err := storeTTL.Create(&model.User{ID: "u-2"}, headers, "", "")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if _, ok := storeB.Get(ephemeral.ID); ok {
		t.Fatal("expired ticket must not be readable")
	}
}
