package engine

import (
	"context"

	"github.com/jumpserver/koko/pkg/chen/dialect"
	"github.com/jumpserver/koko/pkg/chen/mongoservice"
)

func (s *session) connect(ctx context.Context, maxConsoles int) error {
	config := s.grant.Config
	if s.grant.Dialect() == dialect.MongoDB {
		client, err := mongoservice.Open(ctx, config)
		s.mongo = client
		return err
	}
	poolSize := 0
	if maxConsoles > 0 {
		poolSize = maxConsoles + 2
	}
	db, err := openDatabase(config, poolSize)
	if err != nil {
		return err
	}
	s.db = db
	return db.PingContext(ctx)
}

func (s *session) disconnect() error {
	if s.mongo != nil {
		return mongoservice.Close(s.mongo)
	}
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}
