package faults_test

import (
	"context"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
)

// pusherStub is a recording publisher.Pusher.
type pusherStub struct{ rec *recorder }

func (s *pusherStub) Push(ctx context.Context, mode ports.WriteMode, r publisher.PushRequest) error {
	return s.rec.call("Push", ctx, mode, r)
}
