package chat

import (
	"context"
	"strconv"
	"sync"
	"time"
)

// There are three rate limits, each against a different abuse:
//
//   - frames per connection (handler.go): a script flooding one socket.
//     A token bucket in memory, because a connection lives on one server.
//   - messages per account (this file): someone opening many tabs, or
//     connecting to every server, to multiply the first limit. The count
//     has to be shared by all servers, so in a cluster it lives in Redis
//     (internal/cluster); MemoryLimiter is the single-server version.
//   - connections, per account (hub.go) and per server (handler.go), so
//     memory use has a ceiling (JPL rule 3).

const (
	// DefaultMessageLimit is how many messages an account may send per
	// DefaultMessageWindow. A fast typist manages one message every two
	// seconds or so.
	DefaultMessageLimit = 30
	// DefaultMessageWindow is the window DefaultMessageLimit counts in.
	DefaultMessageWindow = 10 * time.Second
	// limiterTimeout bounds one check, so a slow Redis can't stall sends.
	limiterTimeout = time.Second
	// maxLimiterKeys caps how many accounts MemoryLimiter remembers.
	maxLimiterKeys = 100_000
)

// MessageLimiter decides whether an account may send another message.
type MessageLimiter interface {
	// Allow counts one message for key and reports whether it is within
	// the limit.
	Allow(ctx context.Context, key string) (bool, error)
}

// messageKey is the limiter key for one account.
func messageKey(userID int64) string {
	return "msg:" + strconv.FormatInt(userID, 10)
}

// MemoryLimiter allows limit messages per key in each fixed window of
// time. It is the single-server MessageLimiter.
//
// A fixed window is the simplest limiter that works: count per key, and
// start again from zero when the window is over. Its known weakness is
// the edge: someone can send limit messages at the end of one window and
// limit more at the start of the next. For "stop floods" that is fine.
type MemoryLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	windows map[string]*fixedWindow
	now     func() time.Time
}

type fixedWindow struct {
	start time.Time
	count int
}

// NewMemoryLimiter returns a limiter of limit messages per window.
func NewMemoryLimiter(limit int, window time.Duration) *MemoryLimiter {
	return &MemoryLimiter{limit: limit, window: window, windows: make(map[string]*fixedWindow), now: time.Now}
}

// Allow implements MessageLimiter. It never fails.
func (l *MemoryLimiter) Allow(_ context.Context, key string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	w := l.windows[key]
	if w == nil || now.Sub(w.start) >= l.window {
		if w == nil && len(l.windows) >= maxLimiterKeys {
			l.forgetExpired(now)
			if len(l.windows) >= maxLimiterKeys {
				return false, nil // full of active senders: refuse, don't grow
			}
		}
		w = &fixedWindow{start: now}
		l.windows[key] = w
	}
	w.count++
	return w.count <= l.limit, nil
}

// forgetExpired drops every window that is over.
func (l *MemoryLimiter) forgetExpired(now time.Time) {
	for key, w := range l.windows {
		if now.Sub(w.start) >= l.window {
			delete(l.windows, key)
		}
	}
}
