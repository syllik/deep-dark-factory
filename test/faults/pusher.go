package faults

import (
	"context"

	"github.com/syllik/deep-dark-factory/internal/core/ports"
	"github.com/syllik/deep-dark-factory/internal/core/publisher"
)

// pusherWrites returns the publisher.Pusher methods that write.
func pusherWrites() []string {
	return []string{"Push"}
}

// pusher is the wrapped pusher.
type pusher struct {
	in    *Injector
	inner publisher.Pusher
}

var _ publisher.Pusher = (*pusher)(nil)

// Pusher returns inner with the fault of in.
func (in *Injector) Pusher(inner publisher.Pusher) publisher.Pusher {
	return &pusher{in: in, inner: inner}
}

func (p *pusher) Push(ctx context.Context, mode ports.WriteMode, r publisher.PushRequest) error {
	return liveOnly(p.in, write{PortPusher, "Push"}, mode, func() error {
		return p.inner.Push(ctx, mode, r)
	})
}
