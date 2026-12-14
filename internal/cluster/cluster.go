// Package cluster lets several chat servers work as one, through Redis:
//
//   - Bus carries every server's events to every other server with Redis
//     pub/sub (see internal/chat/cluster.go for what the events are);
//   - Limiter counts each account's messages in Redis, so the limit holds
//     however many servers and tabs the account uses.
//
// Redis holds nothing that has to survive a restart: messages and accounts
// stay in PostgreSQL. If Redis goes away, each server keeps serving its
// own clients, and they catch up from history once it's back.
package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/MITRAKER/realtime-chat/internal/chat"
)

const (
	// DefaultChannel is the Redis pub/sub channel the servers share.
	DefaultChannel = "realtime-chat:events"
	// maxEventSize is the largest event a server accepts. A sync of a few
	// thousand people is well under it.
	maxEventSize = 4 << 20
	// retryDelay is how long Subscribe waits before trying again after
	// Redis refused it.
	retryDelay = time.Second
)

// Open connects to the Redis at url (redis://user:password@host:6379/0)
// and checks that it answers.
func Open(ctx context.Context, url string) (*redis.Client, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("REDIS_URL: %w", err)
	}
	rdb := redis.NewClient(opts)
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close() // the Ping error is the one worth reporting
		return nil, fmt.Errorf("redis: %w", err)
	}
	return rdb, nil
}

// Bus is a chat.Bus on a Redis pub/sub channel.
//
// Pub/sub is fire and forget: a server that isn't subscribed at the moment
// an event is published never gets it. That suits live chat. A missed
// message is still in PostgreSQL and shows up in history, and presence
// heals at the next sync. Redis Streams would keep events for late
// readers, at the cost of storing and trimming them; nothing here needs it.
type Bus struct {
	rdb     *redis.Client
	channel string
}

// NewBus returns a bus on channel (DefaultChannel if empty).
func NewBus(rdb *redis.Client, channel string) *Bus {
	if channel == "" {
		channel = DefaultChannel
	}
	return &Bus{rdb: rdb, channel: channel}
}

// Publish implements chat.Bus.
func (b *Bus) Publish(ctx context.Context, e chat.Event) error {
	payload, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return b.rdb.Publish(ctx, b.channel, payload).Err()
}

// Subscribe implements chat.Bus. go-redis reconnects a broken subscription
// by itself; Subscribe only has to retry when the first attempt fails.
func (b *Bus) Subscribe(ctx context.Context, ready func(), deliver func(chat.Event)) error {
	// jpl:loop one subscription per pass; returns when ctx ends.
	for {
		err := b.subscribeOnce(ctx, ready, deliver)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // ctx ended: stopping is what was asked, not a failure
		}
		slog.Warn("cluster: subscription failed, retrying", "err", err)
		select {
		case <-time.After(retryDelay):
		case <-ctx.Done():
			return nil
		}
	}
}

func (b *Bus) subscribeOnce(ctx context.Context, ready func(), deliver func(chat.Event)) error {
	sub := b.rdb.Subscribe(ctx, b.channel)
	defer func() { _ = sub.Close() }() // ending anyway; nothing to do about an error
	// Receive waits for Redis to confirm the subscription, so ready runs
	// only when events published from now on will reach us.
	if _, err := sub.Receive(ctx); err != nil {
		return err
	}
	ready()
	ch := sub.Channel()
	// jpl:loop one event per pass; returns when ctx ends or the
	// subscription is closed.
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				return errors.New("subscription closed")
			}
			if e, ok := decode(msg.Payload); ok {
				deliver(e)
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// decode reads one event, refusing ones that are too big or malformed.
func decode(payload string) (chat.Event, bool) {
	var e chat.Event
	if len(payload) > maxEventSize {
		slog.Warn("cluster: event too big, ignored", "bytes", len(payload))
		return e, false
	}
	if err := json.Unmarshal([]byte(payload), &e); err != nil {
		slog.Warn("cluster: malformed event, ignored", "err", err)
		return e, false
	}
	return e, true
}

// countScript adds one to a counter and starts its expiry clock the first
// time, in one step. Two separate commands (INCR, then PEXPIRE) could be
// split by a crash, leaving a counter that never expires and an account
// that can never send again.
var countScript = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
return n
`)

// Limiter is a chat.MessageLimiter shared by every server through Redis:
// limit messages per key in each fixed window.
type Limiter struct {
	rdb    *redis.Client
	limit  int64
	window time.Duration
	prefix string
}

// NewLimiter returns a limiter of limit messages per window.
func NewLimiter(rdb *redis.Client, limit int, window time.Duration) *Limiter {
	return &Limiter{rdb: rdb, limit: int64(limit), window: window, prefix: "realtime-chat:limit:"}
}

// Allow implements chat.MessageLimiter.
func (l *Limiter) Allow(ctx context.Context, key string) (bool, error) {
	n, err := countScript.Run(ctx, l.rdb, []string{l.prefix + key}, l.window.Milliseconds()).Int64()
	if err != nil {
		return false, err
	}
	return n <= l.limit, nil
}
