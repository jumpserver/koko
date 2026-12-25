package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/jumpserver/koko/pkg/common"
	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/logger"
	"github.com/jumpserver/koko/sdk-go/model"
)

const (
	connectTicketRedisPrefix = "JMS:KOKO:CONNECT_TICKET:"
	connectTicketTimeout     = 10 * time.Second
)

type RedisConnectTicketStore struct {
	client redis.UniversalClient
	aead   cipher.AEAD
	ttl    time.Duration
}

func NewRedisConnectTicketStore(cfg config.Config) (*RedisConnectTicketStore, error) {
	client, err := newTicketRedisClient(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectTicketTimeout)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("ping redis for connect tickets: %w", err)
	}
	key := deriveTicketEncryptionKey(cfg)
	block, err := aes.NewCipher(key)
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	return &RedisConnectTicketStore{
		client: client,
		aead:   aead,
		ttl:    connectTicketDefaultTTL,
	}, nil
}

func (s *RedisConnectTicketStore) Create(user *model.User, headers map[string]string, tokenID string, orgID string) (*ConnectTicket, error) {
	ticket := newConnectTicket(user, headers, tokenID, orgID)
	ticket.ExpiresAt = time.Now().Add(s.ttl)
	raw, err := json.Marshal(ticket)
	if err != nil {
		return nil, err
	}
	ciphertext, err := s.encrypt(raw)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectTicketTimeout)
	defer cancel()
	if err := s.client.Set(ctx, connectTicketRedisPrefix+ticket.ID, ciphertext, s.ttl).Err(); err != nil {
		return nil, err
	}
	return ticket, nil
}

func (s *RedisConnectTicketStore) Get(ticketID string) (*ConnectTicket, bool) {
	if ticketID == "" {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectTicketTimeout)
	defer cancel()
	ciphertext, err := s.client.Get(ctx, connectTicketRedisPrefix+ticketID).Bytes()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			logger.Errorf("Read connect ticket %s from redis failed: %s", ticketID, err)
		}
		return nil, false
	}
	plaintext, err := s.decrypt(ciphertext)
	if err != nil {
		logger.Errorf("Decrypt connect ticket %s failed: %s", ticketID, err)
		return nil, false
	}
	var ticket ConnectTicket
	if err := json.Unmarshal(plaintext, &ticket); err != nil {
		logger.Errorf("Decode connect ticket %s failed: %s", ticketID, err)
		return nil, false
	}
	if time.Now().After(ticket.ExpiresAt) {
		s.Delete(ticketID)
		return nil, false
	}
	return &ticket, true
}

func (s *RedisConnectTicketStore) Delete(ticketID string) {
	if ticketID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectTicketTimeout)
	defer cancel()
	if err := s.client.Del(ctx, connectTicketRedisPrefix+ticketID).Err(); err != nil {
		logger.Errorf("Delete connect ticket %s from redis failed: %s", ticketID, err)
	}
}

func (s *RedisConnectTicketStore) Close() error {
	return s.client.Close()
}

func (s *RedisConnectTicketStore) encrypt(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return s.aead.Seal(nonce, nonce, plaintext, nil), nil
}

func (s *RedisConnectTicketStore) decrypt(ciphertext []byte) ([]byte, error) {
	nonceSize := s.aead.NonceSize()
	if len(ciphertext) < nonceSize {
		return nil, errors.New("connect ticket ciphertext too short")
	}
	nonce, payload := ciphertext[:nonceSize], ciphertext[nonceSize:]
	return s.aead.Open(nil, nonce, payload, nil)
}

func deriveTicketEncryptionKey(cfg config.Config) []byte {
	secret := firstNonEmpty(cfg.SessionCookieSecret, cfg.BootstrapToken, cfg.SecretEncryptKey)
	if secret == "" {
		logger.Warn("SESSION_COOKIE_SECRET, BOOTSTRAP_TOKEN and SECRET_ENCRYPT_KEY are empty; using ephemeral key for Redis connect tickets")
		key := make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, key); err != nil {
			panic(err)
		}
		return key
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("jumpserver/koko/connect-ticket/v1"))
	return mac.Sum(nil)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func newTicketRedisClient(cfg config.Config) (redis.UniversalClient, error) {
	tlsCfg, err := buildTicketRedisTLSConfig(cfg)
	if err != nil {
		return nil, err
	}
	dialTimeout := 30 * time.Second
	if len(cfg.RedisClusters) > 0 {
		if cfg.RedisDBIndex != 0 {
			return nil, fmt.Errorf("Redis cluster mode supports only database 0")
		}
		return redis.NewClusterClient(&redis.ClusterOptions{
			Addrs:        cfg.RedisClusters,
			Password:     cfg.RedisPassword,
			DialTimeout:  dialTimeout,
			ReadTimeout:  connectTicketTimeout,
			WriteTimeout: connectTicketTimeout,
			PoolSize:     10,
			MaxRetries:   -1,
			TLSConfig:    tlsCfg,
			ClusterSlots: common.RedisClusterSlots(cfg.RedisClusters, redis.Options{
				Password:     cfg.RedisPassword,
				DialTimeout:  dialTimeout,
				ReadTimeout:  connectTicketTimeout,
				WriteTimeout: connectTicketTimeout,
				PoolSize:     1,
				MaxRetries:   -1,
				TLSConfig:    tlsCfg,
			}),
		}), nil
	}
	if cfg.RedisSentinelHosts != "" {
		sentinels := strings.SplitN(cfg.RedisSentinelHosts, "/", 2)
		if len(sentinels) != 2 {
			return nil, fmt.Errorf("invalid sentinel host: %s", cfg.RedisSentinelHosts)
		}
		return redis.NewFailoverClient(&redis.FailoverOptions{
			MasterName:       sentinels[0],
			SentinelAddrs:    strings.Split(sentinels[1], ","),
			SentinelPassword: cfg.RedisSentinelPassword,
			Password:         cfg.RedisPassword,
			DB:               cfg.RedisDBIndex,
			DialTimeout:      dialTimeout,
			ReadTimeout:      connectTicketTimeout,
			WriteTimeout:     connectTicketTimeout,
			PoolSize:         10,
			MaxRetries:       -1,
			TLSConfig:        tlsCfg,
		}), nil
	}
	host := cfg.RedisHost
	port := cfg.RedisPort
	if host == "" {
		host = "127.0.0.1"
	}
	if port == "" {
		port = "6379"
	}
	return redis.NewClient(&redis.Options{
		Addr:         net.JoinHostPort(host, port),
		Password:     cfg.RedisPassword,
		DB:           cfg.RedisDBIndex,
		DialTimeout:  dialTimeout,
		ReadTimeout:  connectTicketTimeout,
		WriteTimeout: connectTicketTimeout,
		PoolSize:     10,
		MaxRetries:   -1,
		TLSConfig:    tlsCfg,
	}), nil
}

func buildTicketRedisTLSConfig(cfg config.Config) (*tls.Config, error) {
	if !cfg.RedisUseSSL {
		return nil, nil
	}
	existFile := func(path string) string {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
		return ""
	}
	sslCa := existFile(filepath.Join(cfg.CertsFolderPath, "redis_ca.crt"))
	sslCert := existFile(filepath.Join(cfg.CertsFolderPath, "redis_client.crt"))
	sslKey := existFile(filepath.Join(cfg.CertsFolderPath, "redis_client.key"))

	tlsConfig := tls.Config{MinVersion: tls.VersionTLS12}
	if sslCert != "" && sslKey != "" {
		cert, err := tls.LoadX509KeyPair(sslCert, sslKey)
		if err != nil {
			return nil, err
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}
	if sslCa != "" {
		certPool := x509.NewCertPool()
		buf, err := os.ReadFile(sslCa)
		if err != nil {
			return nil, err
		}
		if ok := certPool.AppendCertsFromPEM(buf); !ok {
			return nil, fmt.Errorf("invalid Redis SSL CA: %s", sslCa)
		}
		tlsConfig.RootCAs = certPool
	}
	return &tlsConfig, nil
}
