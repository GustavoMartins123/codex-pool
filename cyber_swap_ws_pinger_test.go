package main

import (
	"context"
	"testing"
)

type contextRecordingPinger struct{ seen context.Context }

func (p *contextRecordingPinger) Ping(ctx context.Context) error {
	p.seen = ctx
	return ctx.Err()
}

func TestRelayContextPingerOutlivesTheRound(t *testing.T) {
	relay, stopRelay := context.WithCancel(context.Background())
	defer stopRelay()
	round, endRound := context.WithCancel(relay)
	endRound()

	inner := &contextRecordingPinger{}
	if err := (relayContextPinger{pinger: inner, ctx: relay}).Ping(round); err != nil {
		t.Fatalf("a ping started by an ended round failed: %v", err)
	}
	if inner.seen != relay {
		t.Fatal("the ping did not write under the relay context")
	}
	stopRelay()
	if err := (relayContextPinger{pinger: inner, ctx: relay}).Ping(context.Background()); err == nil {
		t.Fatal("a ping after the relay ended succeeded")
	}
}
