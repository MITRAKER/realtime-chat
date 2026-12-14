package cluster

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/MITRAKER/realtime-chat/internal/auth"
	"github.com/MITRAKER/realtime-chat/internal/chat"
)

// testRedis returns a Redis URL for a test: TEST_REDIS_URL when it is set
// (CI runs a real Redis), otherwise an in-process miniredis. Each test
// gets its own channel name, so tests sharing a real Redis don't mix.
//
// The miniredis is returned too (nil for a real Redis), because it keeps
// its own clock: keys only expire when a test moves it forward.
func testRedis(t *testing.T) (string, *miniredis.Miniredis) {
	t.Helper()
	if url := os.Getenv("TEST_REDIS_URL"); url != "" {
		return url, nil
	}
	mr := miniredis.RunT(t)
	return "redis://" + mr.Addr(), mr
}

func openTest(t *testing.T) *redis.Client {
	t.Helper()
	url, _ := testRedis(t)
	rdb, err := Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func TestOpenRejectsBadURLs(t *testing.T) {
	if _, err := Open(t.Context(), "not a url"); err == nil || !strings.Contains(err.Error(), "REDIS_URL") {
		t.Fatalf("bad URL: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := Open(ctx, "redis://127.0.0.1:1"); err == nil {
		t.Fatal("a Redis that doesn't answer should fail at once")
	}
}

func TestEventsRoundTrip(t *testing.T) {
	rdb := openTest(t)
	bus := NewBus(rdb, "test:"+t.Name())
	got := make(chan chat.Event, 10)
	ready := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error)
	go func() { stopped <- bus.Subscribe(ctx, func() { close(ready) }, func(e chat.Event) { got <- e }) }()
	<-ready

	// Garbage on the channel is skipped, not fatal.
	if err := rdb.Publish(t.Context(), bus.channel, "{not json").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.Publish(t.Context(), bus.channel, strings.Repeat("x", maxEventSize+1)).Err(); err != nil {
		t.Fatal(err)
	}
	want := chat.Event{Node: "A", Kind: chat.EventSync, Rooms: map[string]map[int64]string{"general": {1: "alice"}}}
	if err := bus.Publish(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-got:
		if e.Node != "A" || e.Rooms["general"][1] != "alice" {
			t.Fatalf("got %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event arrived")
	}
	cancel()
	if err := <-stopped; err != nil {
		t.Fatalf("Subscribe returned %v after its context ended", err)
	}
}

func TestSubscribeRetriesUntilCancelled(t *testing.T) {
	bus := NewBus(redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1}), "")
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	if err := bus.Subscribe(ctx, func() { t.Error("ready without a subscription") }, func(chat.Event) {}); err != nil {
		t.Fatalf("Subscribe returned %v", err)
	}
}

func TestLimiterCountsAcrossClients(t *testing.T) {
	url, mr := testRedis(t)
	limit := func() *Limiter {
		rdb, err := Open(t.Context(), url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rdb.Close() })
		l := NewLimiter(rdb, 3, 200*time.Millisecond)
		l.prefix += t.Name() + ":"
		return l
	}
	// Two servers, one account: the count is shared.
	a, b := limit(), limit()
	want := []bool{true, true, true, false}
	for i, ok := range want {
		l := a
		if i%2 == 1 {
			l = b
		}
		got, err := l.Allow(t.Context(), "msg:1")
		if err != nil || got != ok {
			t.Fatalf("message %d: allowed %v, %v; want %v", i+1, got, err, ok)
		}
	}
	if mr != nil {
		mr.FastForward(time.Second)
	} else {
		time.Sleep(250 * time.Millisecond)
	}
	if got, err := a.Allow(t.Context(), "msg:1"); err != nil || !got {
		t.Fatalf("after the window: allowed %v, %v", got, err)
	}
}

func TestLimiterReportsErrors(t *testing.T) {
	l := NewLimiter(redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1}), 1, time.Second)
	if _, err := l.Allow(t.Context(), "k"); err == nil {
		t.Fatal("want an error from a Redis that isn't there")
	}
}

// TestTwoServersThroughRedis runs two hubs connected by the Redis bus and
// checks that a message saved on one reaches a client of the other.
func TestTwoServersThroughRedis(t *testing.T) {
	url, _ := testRedis(t)
	channel := "test:" + t.Name()
	clients := make([]*hubClient, 2)
	for i := range clients {
		rdb, err := Open(t.Context(), url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rdb.Close() })
		clients[i] = startHub(t, string(rune('A'+i)), NewBus(rdb, channel))
	}
	waitForSubscribers(t, url, channel, 2)
	bob := clients[1].connect(t, auth.User{ID: 2, Username: "bob"})
	bob.join(t, "general")
	alice := clients[0].connect(t, auth.User{ID: 1, Username: "alice"})
	alice.join(t, "general")
	bob.waitFor(t, func(o chat.Outbound) bool { return o.Type == chat.TypeSystem && o.User == "alice" })
	alice.send(t, "general", "over redis")
	bob.waitFor(t, func(o chat.Outbound) bool { return o.Type == chat.TypeMessage && o.Text == "over redis" })
}

// waitForSubscribers waits until n servers listen on channel: events
// published before that would never reach them.
func waitForSubscribers(t *testing.T, url, channel string, n int64) {
	t.Helper()
	rdb, err := Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rdb.Close() }()
	deadline := time.Now().Add(5 * time.Second)
	// jpl:loop bounded by the 5 s deadline.
	for time.Now().Before(deadline) {
		counts, err := rdb.PubSubNumSub(t.Context(), channel).Result()
		if err != nil {
			t.Fatal(err)
		}
		if counts[channel] >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("fewer than %d servers subscribed to %s", n, channel)
}
