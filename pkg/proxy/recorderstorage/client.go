package recorderstorage

import "sync"

// One immutable configuration per provider keeps pools shared across sessions.
// Failed initializations are retried, and credential changes replace the entry.
type clientCache[C comparable, T any] struct {
	mu     sync.Mutex
	config C
	client *T
}

func (c *clientCache[C, T]) get(config C, create func() (*T, error)) (*T, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client != nil && c.config == config {
		return c.client, nil
	}
	client, err := create()
	if err == nil {
		c.config, c.client = config, client
	}
	return client, err
}
