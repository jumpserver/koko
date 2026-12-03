package koko

import (
	"slices"
	"testing"

	"github.com/jumpserver/koko/pkg/config"
)

func TestInternalWebProxyTargets(t *testing.T) {
	got := internalWebProxyTargets(config.Config{
		CoreHost:           "http://core:8080",
		VideoWorkerHost:    "http://video-worker:9000",
		RedisHost:          "10.1.2.3",
		RedisPort:          "6379",
		GuaHost:            "127.0.0.1",
		GuaPort:            "4822",
		GuacdAddrs:         "guacd-a:4822,guacd-b:4822",
		RedisSentinelHosts: "mymaster/10.1.2.4:26379,10.1.2.5:26380",
		RedisClusters:      []string{"10.1.2.6:7000"},
	})
	want := []string{
		"http://core:8080",
		"http://video-worker:9000",
		"10.1.2.3:6379",
		"127.0.0.1:4822",
		"guacd-a:4822,guacd-b:4822",
		"10.1.2.4:26379,10.1.2.5:26380",
		"10.1.2.6:7000",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("internalWebProxyTargets() = %q, want %q", got, want)
	}
}
