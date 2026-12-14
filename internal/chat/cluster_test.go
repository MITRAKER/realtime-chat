package chat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/time/rate"

	"github.com/MITRAKER/realtime-chat/internal/auth"
)

// testCluster is several chat servers sharing one message store (like one
// PostgreSQL) and one MemoryBus (like one Redis).
type testCluster struct {
	tokens  *auth.Tokens
	servers []*httptest.Server
	hubs    []*Hub
	mu      sync.Mutex
	users   map[string]auth.User
}

func newTestCluster(t *testing.T, n int, opts ...HandlerOption) *testCluster {
	t.Helper()
	tokens, err := auth.NewTokens(testSecret, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tc := &testCluster{tokens: tokens, users: map[string]auth.User{}}
	bus, store := NewMemoryBus(), NewMemoryStore(500)
	for i := range n {
		hub := NewHubWith(HubOptions{Node: string(rune('A' + i)), Bus: bus})
		done := make(chan struct{})
		go hub.Run(done)
		h := NewHandler(hub, store, tokens, tc.findUser, opts...)
		h.frameRate = rate.Inf
		srv := httptest.NewServer(h)
		t.Cleanup(func() {
			srv.Close()
			close(done)
		})
		tc.servers, tc.hubs = append(tc.servers, srv), append(tc.hubs, hub)
	}
	// Events published before a server has subscribed never reach it,
	// as with Redis. Wait until every server is listening.
	deadline := time.Now().Add(5 * time.Second)
	// jpl:loop bounded by the 5 s deadline.
	for bus.subscribers() < n {
		if time.Now().After(deadline) {
			t.Fatal("the servers did not subscribe to the bus")
		}
		time.Sleep(time.Millisecond)
	}
	return tc
}

func (tc *testCluster) findUser(_ context.Context, name string) (auth.User, error) {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	u, ok := tc.users[strings.ToLower(name)]
	if !ok {
		return auth.User{}, auth.ErrNotFound
	}
	return u, nil
}

// user returns the account called name, making it the first time.
func (tc *testCluster) user(name string) auth.User {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	u, ok := tc.users[name]
	if !ok {
		u = auth.User{ID: int64(len(tc.users) + 1), Username: name}
		tc.users[name] = u
	}
	return u
}

// dial logs name in to server i.
func (tc *testCluster) dial(t *testing.T, i int, name string) *websocket.Conn {
	t.Helper()
	tok, _, err := tc.tokens.Issue(tc.user(name))
	if err != nil {
		t.Fatal(err)
	}
	env := &testEnv{srv: tc.servers[i]}
	return env.dialWithToken(t, tok)
}

// waitForGeneral asks for the presence in "general" until it is want, the
// way a browser that joined a moment ago would see it settle.
func waitForGeneral(t *testing.T, c *websocket.Conn, want ...string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var got []string
	// jpl:loop bounded by the 5 s deadline.
	for time.Now().Before(deadline) {
		write(t, c, Inbound{Type: TypePresence, Room: "general"})
		got = readUntil(t, c, isType(TypePresence)).Users
		if slices.Equal(got, want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("presence in general = %v, want %v", got, want)
}

func TestMessagesCrossServers(t *testing.T) {
	tc := newTestCluster(t, 2)
	alice, bob := tc.dial(t, 0, "alice"), tc.dial(t, 1, "bob")
	join(t, alice, "general")
	join(t, bob, "general")
	waitForGeneral(t, alice, "alice", "bob")

	write(t, alice, Inbound{Type: TypeSend, Room: "general", Text: "hi from A"})
	if got := readUntil(t, bob, isType(TypeMessage)); got.Text != "hi from A" || got.User != "alice" {
		t.Fatalf("bob got %+v", got)
	}
	write(t, bob, Inbound{Type: TypeSend, Room: "general", Text: "hi from B"})
	if got := readUntil(t, alice, isType(TypeMessage)); got.Text != "hi from A" {
		t.Fatalf("alice's own message should come first, got %+v", got)
	}
	if got := readUntil(t, alice, isType(TypeMessage)); got.Text != "hi from B" {
		t.Fatalf("alice got %+v", got)
	}
}

func TestDirectMessagesCrossServers(t *testing.T) {
	tc := newTestCluster(t, 2)
	alice, bob := tc.dial(t, 0, "alice"), tc.dial(t, 1, "bob")
	write(t, alice, Inbound{Type: TypeDirectSend, Peer: "bob", Text: "psst"})
	got := readUntil(t, bob, isType(TypeDirectMessage))
	if got.Text != "psst" || got.Peer != "alice" {
		t.Fatalf("bob got %+v", got)
	}
	write(t, bob, Inbound{Type: TypeTyping, Peer: "alice"})
	if got := readUntil(t, alice, isType(TypeTyping)); got.Peer != "bob" || got.Room != "" {
		t.Fatalf("alice got %+v, want bob typing to her", got)
	}
}

func TestTypingCrossesServersButNotToYourself(t *testing.T) {
	tc := newTestCluster(t, 2)
	alice, aliceTab2, bob := tc.dial(t, 0, "alice"), tc.dial(t, 1, "alice"), tc.dial(t, 1, "bob")
	for _, c := range []*websocket.Conn{alice, aliceTab2, bob} {
		join(t, c, "general")
	}
	waitForGeneral(t, alice, "alice", "bob")
	write(t, alice, Inbound{Type: TypeTyping, Room: "general"})
	if got := readUntil(t, bob, isType(TypeTyping)); got.User != "alice" || got.Room != "general" {
		t.Fatalf("bob got %+v", got)
	}
	// alice's other tab must not hear her typing. The marker message
	// arrives after the typing frame would have.
	write(t, bob, Inbound{Type: TypeSend, Room: "general", Text: "marker"})
	got := readUntil(t, aliceTab2, func(o Outbound) bool { return o.Type == TypeTyping || o.Type == TypeMessage })
	if got.Type != TypeMessage {
		t.Fatalf("alice's second tab got %+v before the marker", got)
	}
}

func TestOnlineFlagFollowsTheLastConnection(t *testing.T) {
	tc := newTestCluster(t, 2)
	bob := tc.dial(t, 1, "bob")
	join(t, bob, "general")
	tab1, tab2 := tc.dial(t, 0, "alice"), tc.dial(t, 0, "alice")
	join(t, tab1, "general")
	join(t, tab2, "general")
	waitForGeneral(t, bob, "alice", "bob")

	isLeft := func(o Outbound) bool {
		return o.Type == TypeSystem && o.User == "alice" && strings.HasSuffix(o.Text, "left")
	}
	write(t, tab1, Inbound{Type: TypeLeave, Room: "general"})
	if got := readUntil(t, bob, isLeft); !got.Online {
		t.Fatalf("alice still has a tab in the room, but bob got %+v", got)
	}
	write(t, tab2, Inbound{Type: TypeLeave, Room: "general"})
	if got := readUntil(t, bob, isLeft); got.Online {
		t.Fatalf("alice has left completely, but bob got %+v", got)
	}
	waitForGeneral(t, bob, "bob")
}

func TestPresenceAndTypingNeedTheRoom(t *testing.T) {
	env := newTestEnv(t)
	alice := env.dial(t, "alice")
	for _, typ := range []string{TypePresence, TypeTyping} {
		write(t, alice, Inbound{Type: typ, Room: "general"})
		if got := readUntil(t, alice, isType(TypeError)); !strings.Contains(got.Text, "join") {
			t.Fatalf("%s before joining: got %+v", typ, got)
		}
	}
}

func TestTypingIsThrottled(t *testing.T) {
	env := newTestEnv(t)
	alice, bob := env.dial(t, "alice"), env.dial(t, "bob")
	join(t, alice, "general")
	join(t, bob, "general")
	for range 5 {
		write(t, alice, Inbound{Type: TypeTyping, Room: "general"})
	}
	write(t, alice, Inbound{Type: TypeSend, Room: "general", Text: "marker"})
	typing := 0
	readUntil(t, bob, func(o Outbound) bool {
		if o.Type == TypeTyping {
			typing++
		}
		return o.Type == TypeMessage
	})
	if typing != 1 {
		t.Fatalf("bob got %d typing frames for 5 sent at once, want 1", typing)
	}
}

func TestAccountMessageLimit(t *testing.T) {
	tc := newTestCluster(t, 2, WithMessageLimiter(NewMemoryLimiter(2, time.Hour)))
	tab1, tab2 := tc.dial(t, 0, "alice"), tc.dial(t, 0, "alice")
	join(t, tab1, "general")
	join(t, tab2, "general")
	write(t, tab1, Inbound{Type: TypeSend, Room: "general", Text: "one"})
	write(t, tab2, Inbound{Type: TypeSend, Room: "general", Text: "two"})
	readUntil(t, tab2, func(o Outbound) bool { return o.Text == "two" })
	write(t, tab1, Inbound{Type: TypeSend, Room: "general", Text: "three"})
	if got := readUntil(t, tab1, isType(TypeError)); got.Text != tooFast {
		t.Fatalf("third message got %+v", got)
	}
	write(t, tab1, Inbound{Type: TypeDirectSend, Peer: "alice", Text: "to me"}) // refused before the limit
	write(t, tab1, Inbound{Type: TypeDirectSend, Peer: tc.user("bob").Username, Text: "four"})
	if got := readUntil(t, tab1, func(o Outbound) bool { return o.Type == TypeError && o.Peer == "bob" }); got.Text != tooFast {
		t.Fatalf("direct message over the limit got %+v", got)
	}
}

type failingLimiter struct{}

func (failingLimiter) Allow(context.Context, string) (bool, error) {
	return false, errors.New("redis is down")
}

func TestBrokenLimiterLetsMessagesThrough(t *testing.T) {
	tc := newTestCluster(t, 1, WithMessageLimiter(failingLimiter{}))
	alice := tc.dial(t, 0, "alice")
	join(t, alice, "general")
	write(t, alice, Inbound{Type: TypeSend, Room: "general", Text: "still works"})
	readUntil(t, alice, isType(TypeMessage))
}

func TestMemoryLimiterWindows(t *testing.T) {
	l := NewMemoryLimiter(2, time.Minute)
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }
	allow := func(key string) bool {
		ok, err := l.Allow(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	for i, want := range []bool{true, true, false} {
		if got := allow("a"); got != want {
			t.Fatalf("message %d: allowed %v, want %v", i+1, got, want)
		}
	}
	if !allow("b") {
		t.Fatal("another key has its own count")
	}
	now = now.Add(time.Minute)
	if !allow("a") {
		t.Fatal("a new window starts from zero")
	}
}

func TestMemoryLimiterStaysBounded(t *testing.T) {
	l := NewMemoryLimiter(1, time.Minute)
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }
	for i := range maxLimiterKeys {
		l.windows[messageKey(int64(i))] = &fixedWindow{start: now}
	}
	if ok, _ := l.Allow(t.Context(), "new"); ok {
		t.Fatal("a full limiter must refuse new keys instead of growing")
	}
	now = now.Add(time.Minute)
	if ok, _ := l.Allow(t.Context(), "new"); !ok || len(l.windows) != 1 {
		t.Fatalf("expired windows should be forgotten, %d left", len(l.windows))
	}
}

func TestServerConnectionCap(t *testing.T) {
	tc := newTestCluster(t, 1, WithMaxConnections(1))
	tc.dial(t, 0, "alice")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	//nolint:bodyclose // coder/websocket closes the body of a failed dial
	_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(tc.servers[0].URL, "http"), nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("second connection: err %v, response %+v; want 503 with Retry-After", err, resp)
	}
}

func TestAccountConnectionCap(t *testing.T) {
	h := NewHubWith(HubOptions{MaxConnsPerAccount: 2})
	tabs := []*Client{newTestClient("a", 10), newTestClient("a", 10), newTestClient("a", 10)}
	for _, c := range tabs {
		h.apply(command{kind: cmdRegister, client: c, msg: Outbound{Type: TypeReady}})
	}
	if len(h.accounts[0]) != 2 {
		t.Fatalf("%d connections registered, want 2", len(h.accounts[0]))
	}
	checkRemoved(t, tabs[2], byeTooMany)
}

// The tests below drive one hub with events, as if they came from other
// servers.

// spyBus records what a hub publishes.
type spyBus struct{}

func (spyBus) Publish(context.Context, Event) error { return nil }
func (spyBus) Subscribe(ctx context.Context, _ func(), _ func(Event)) error {
	<-ctx.Done()
	return nil
}

func newClusterHub(t *testing.T) (*Hub, *time.Time) {
	t.Helper()
	h := NewHubWith(HubOptions{Node: "here", Bus: spyBus{}})
	now := time.Unix(1000, 0)
	h.now = func() time.Time { return now }
	return h, &now
}

// published returns the kinds of the events h has queued, and empties it.
func published(h *Hub) []string {
	var kinds []string
	for len(h.outbox) > 0 {
		kinds = append(kinds, (<-h.outbox).Kind)
	}
	return kinds
}

func drainPresence(c *Client) string {
	var got []string
	for len(c.send) > 0 {
		m := <-c.send
		if m.Type == TypePresence {
			state := "offline"
			if m.Online {
				state = "online"
			}
			got = append(got, m.User+" "+state)
		}
	}
	return strings.Join(got, ",")
}

func TestServerSyncAndTimeout(t *testing.T) {
	h, now := newClusterHub(t)
	me := newTestClient("me", 10)
	h.apply(command{kind: cmdRegister, client: me})
	h.apply(command{kind: cmdJoin, client: me, room: "r"})
	drain(me)
	carol := map[string]map[int64]string{"r": {7: "carol"}}

	h.apply(command{kind: cmdRemote, event: Event{Node: "B", Kind: EventSync, Rooms: carol}})
	if got := drainPresence(me); got != "carol online" {
		t.Fatalf("after B's sync: %q", got)
	}
	if got := h.whoIsHere("r"); !slices.Equal(got, []string{"carol", "me"}) {
		t.Fatalf("whoIsHere = %v", got)
	}
	h.apply(command{kind: cmdRemote, event: Event{Node: "B", Kind: EventSync, Rooms: carol}})
	if got := drainPresence(me); got != "" {
		t.Fatalf("the same sync again should change nothing, got %q", got)
	}

	*now = now.Add(nodeTimeout + time.Second)
	h.apply(command{kind: cmdSync})
	if got := drainPresence(me); got != "carol offline" {
		t.Fatalf("after B went silent: %q", got)
	}
	if got := published(h); !slices.Contains(got, EventSync) {
		t.Fatalf("a sync tick should publish our presence, got %v", got)
	}
}

func TestServerSaysBye(t *testing.T) {
	h, _ := newClusterHub(t)
	me := newTestClient("me", 10)
	h.apply(command{kind: cmdRegister, client: me})
	h.apply(command{kind: cmdJoin, client: me, room: "r"})
	drain(me)
	sys := Outbound{Type: TypeSystem, Room: "r", UserID: 7, User: "carol", Text: "carol joined"}
	h.apply(command{kind: cmdRemote, event: Event{Node: "B", Kind: EventRoom, Room: "r", Msg: sys, Here: true}})
	if got := readClient(me, TypeSystem); !got.Online || got.User != "carol" {
		t.Fatalf("me got %+v", got)
	}
	h.apply(command{kind: cmdRemote, event: Event{Node: "B", Kind: EventBye}})
	if got := drainPresence(me); got != "carol offline" {
		t.Fatalf("after B's bye: %q", got)
	}
}

// readClient returns the next message of type typ in c's buffer.
func readClient(c *Client, typ string) Outbound {
	for len(c.send) > 0 {
		if m := <-c.send; m.Type == typ {
			return m
		}
	}
	return Outbound{}
}

func TestHubIgnoresBadEvents(t *testing.T) {
	h, _ := newClusterHub(t)
	me := newTestClient("me", 10)
	h.apply(command{kind: cmdRegister, client: me})
	h.apply(command{kind: cmdJoin, client: me, room: "r"})
	drain(me)
	msg := Outbound{Type: TypeMessage, Room: "r", Text: "x"}
	for _, e := range []Event{
		{Node: "here", Kind: EventRoom, Room: "r", Msg: msg}, // our own, coming back
		{Kind: EventRoom, Room: "r", Msg: msg},               // no sender
		{Node: "B", Kind: EventRoom, Room: "not a room", Msg: msg},
		{Node: "B", Kind: "dance"},
	} {
		h.apply(command{kind: cmdRemote, event: e})
	}
	if got := drain(me); got != "" {
		t.Fatalf("bad events reached the client: %q", got)
	}
	for i := range maxNodes + 1 {
		h.apply(command{kind: cmdRemote, event: Event{Node: string(rune(0x100 + i)), Kind: EventHello}})
	}
	if len(h.remote) != maxNodes {
		t.Fatalf("tracking %d servers, want at most %d", len(h.remote), maxNodes)
	}
}

func TestHelloIsAnsweredWithASync(t *testing.T) {
	h, _ := newClusterHub(t)
	h.apply(command{kind: cmdHello})
	h.apply(command{kind: cmdRemote, event: Event{Node: "B", Kind: EventHello}})
	if got := published(h); !slices.Equal(got, []string{EventHello, EventSync, EventSync}) {
		t.Fatalf("published %v", got)
	}
}

func TestFullOutboxDropsInsteadOfBlocking(t *testing.T) {
	h, _ := newClusterHub(t)
	for range outboxSize + 10 {
		h.publish(Event{Kind: EventHello})
	}
	if len(h.outbox) != outboxSize {
		t.Fatalf("outbox holds %d, want %d", len(h.outbox), outboxSize)
	}
}

// TestShutdownSaysByeToTheCluster: a stopping server publishes "bye" so
// the others mark its people offline at once.
func TestShutdownSaysByeToTheCluster(t *testing.T) {
	bus := NewMemoryBus()
	got := make(chan Event, 100)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	subscribed := make(chan struct{})
	go func() {
		_ = bus.Subscribe(ctx, func() { close(subscribed) }, func(e Event) { got <- e })
	}()
	<-subscribed

	h := NewHubWith(HubOptions{Node: "A", Bus: bus})
	done := make(chan struct{})
	go h.Run(done)
	close(done)
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if err := h.Wait(wctx); err != nil {
		t.Fatal(err)
	}
	// jpl:loop returns at "bye"; the 5 s timeout fails the test.
	for {
		select {
		case e := <-got:
			if e.Kind == EventBye && e.Node == "A" {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no bye was published")
		}
	}
}
