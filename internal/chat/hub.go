package chat

import (
	"cmp"
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/MITRAKER/realtime-chat/internal/auth"
)

// hubQueueSize is how many commands may wait for the hub. When the queue is
// full, senders wait their turn: memory use stays bounded (JPL rule 3)
// and a burst slows everyone down a little instead of crashing the server.
const hubQueueSize = 1024

// Hub is the heart of the server. It knows which clients are in which room
// and delivers messages to them.
//
// Only the hub's own goroutine (Run) ever reads or writes its maps.
// Everyone else asks it to do things by sending a command on one channel.
// This is Go's motto in action: "Don't communicate by sharing memory;
// share memory by communicating." Because one goroutine owns the maps,
// they need no locks and can't have data races.
//
// The hub never waits for anything slow: no database, no network. Saving
// to the database happens in each client's own goroutine (see client.go),
// and the hub only fans already-saved messages out from memory. One slow
// query can't hold up every room.
type Hub struct {
	commands chan command
	stopped  chan struct{}  // closed when Run returns
	conns    sync.WaitGroup // connections still being served: see Wait
	rooms    map[string]map[*Client]bool
	clients  map[*Client]bool
	accounts map[int64]map[*Client]bool
	now      func() time.Time

	// maxPerAccount is how many connections one account may have open on
	// this server at once (JPL rule 3: every count has a maximum).
	maxPerAccount int

	// local counts, for each room, how many of this server's connections
	// each account has in it: the account is "here" while its count is
	// above zero. See presence.go.
	local map[string]map[int64]*member

	// The cluster: other servers this hub keeps in sync with through bus.
	// bus is nil when the server runs alone. See cluster.go.
	node     string                // this server's name in the cluster
	bus      Bus                   // nil: a single server
	outbox   chan Event            // events waiting to be published
	remote   map[string]*nodeState // what each other server last told us
	busLoops sync.WaitGroup        // publish and subscribe goroutines
}

type commandKind int

const (
	cmdRegister   commandKind = iota // a client connected
	cmdUnregister                    // a client disconnected
	cmdJoin                          // client joins room
	cmdLeave                         // client leaves room
	cmdBroadcast                     // send msg to everyone in room (client is unused)
	cmdDirect                        // send msg to one client
	cmdPrivate                       // send a saved direct message to both accounts
	cmdTyping                        // client is typing in a room
	cmdAccount                       // send msg to every connection of account peer
	cmdWho                           // client asks who is online in a room
	cmdRemote                        // an event from another server
	cmdHello                         // subscribed to the bus: introduce ourselves
	cmdSync                          // time to tell the cluster who is here
)

// command is one request to the hub. Every kind goes through the same
// channel on purpose: a channel is first-in, first-out, so if a client
// sends "join" and then "send", the hub is guaranteed to process them in
// that order. Separate channels would not guarantee that.
type command struct {
	kind   commandKind
	client *Client
	room   string
	msg    Outbound
	peer   auth.User
	event  Event // only in cmdRemote
}

// closeReason is the WebSocket close code and text a removed client's
// connection is closed with, so the browser knows why it was dropped.
type closeReason struct {
	code websocket.StatusCode
	text string
}

var (
	byeNormal   = closeReason{websocket.StatusNormalClosure, ""}
	byeSlow     = closeReason{websocket.StatusPolicyViolation, "too slow to keep up"}
	byeShutdown = closeReason{websocket.StatusGoingAway, "server shutting down"}
	byeTooMany  = closeReason{StatusTooManyConnections, "too many connections for this account"}
)

// StatusTooManyConnections closes a connection that would take its account
// over the per-account limit. Like 4401, it borrows the HTTP status code
// (429 Too Many Requests) so it's easy to recognise.
const StatusTooManyConnections websocket.StatusCode = 4429

// defaultMaxPerAccount allows a person a few devices and plenty of tabs,
// but stops one stolen token from opening thousands of connections.
const defaultMaxPerAccount = 20

// HubOptions configures a hub. The zero value is a single server with the
// default limits.
type HubOptions struct {
	// Node names this server in the cluster. Each server needs a different
	// one: events carry it, so a server can ignore its own.
	Node string
	// Bus connects this hub to the other servers. Nil runs it alone.
	Bus Bus
	// MaxConnsPerAccount caps one account's connections to this server.
	// Zero means defaultMaxPerAccount.
	MaxConnsPerAccount int
}

// NewHub returns a single-server hub with no clients. Start it with Run.
func NewHub() *Hub {
	return NewHubWith(HubOptions{})
}

// NewHubWith returns a hub configured by o. Start it with Run.
func NewHubWith(o HubOptions) *Hub {
	return &Hub{
		commands:      make(chan command, hubQueueSize),
		stopped:       make(chan struct{}),
		rooms:         make(map[string]map[*Client]bool),
		clients:       make(map[*Client]bool),
		accounts:      make(map[int64]map[*Client]bool),
		now:           time.Now,
		maxPerAccount: cmp.Or(o.MaxConnsPerAccount, defaultMaxPerAccount),
		local:         make(map[string]map[int64]*member),
		node:          o.Node,
		bus:           o.Bus,
		outbox:        make(chan Event, outboxSize),
		remote:        make(map[string]*nodeState),
	}
}

// Run is the hub's event loop. Start it once with `go hub.Run(done)`.
// When done is closed it disconnects everyone and returns.
func (h *Hub) Run(done <-chan struct{}) {
	defer close(h.stopped)
	// A nil channel is never ready, so a hub without a bus never syncs.
	var syncTick <-chan time.Time
	if h.bus != nil {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel() // stops the bus goroutines once the hub has stopped
		h.startBus(ctx)
		ticker := time.NewTicker(syncInterval)
		defer ticker.Stop()
		syncTick = ticker.C
	}
	// jpl:loop runs for the life of the server; returns when done is closed.
	for {
		select {
		case cmd := <-h.commands:
			h.apply(cmd)
		case <-syncTick:
			h.apply(command{kind: cmdSync})
		case <-done:
			h.shutdown()
			return
		}
	}
}

// Wait blocks until the hub has stopped and every connection it served has
// closed, or until ctx ends.
//
// When Run stops, it only starts the goodbyes: each connection's writeLoop
// then sends a close frame (1001, "going away") and waits for the browser
// to answer it. A server that exited right after Run would cut many of
// them off, and those browsers would see the connection simply drop
// (1006) instead. So main calls Wait before it returns.
func (h *Hub) Wait(ctx context.Context) error {
	finished := make(chan struct{})
	// If ctx ends first, this goroutine stays until the connections have
	// closed, but by then the program is exiting anyway.
	go func() {
		<-h.stopped
		h.conns.Wait()
		h.busLoops.Wait() // the last events, such as "bye", are published
		close(finished)
	}()
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// shutdown says goodbye to every client. It doesn't announce "X left" in
// each room: everyone is leaving at once, and with n people in a room
// that would be n*n messages nobody reads.
func (h *Hub) shutdown() {
	for c := range h.clients {
		c.goodbye = byeShutdown
		close(c.send)
	}
	clear(h.clients)
	clear(h.rooms)
	clear(h.accounts)
	clear(h.local)
	// Tell the other servers at once that everyone here is gone, instead
	// of letting them find out when our presence expires.
	h.publish(Event{Kind: EventBye})
}

// submit hands a command to the hub. It waits while the hub's queue is
// full, and returns false if the hub has stopped (server shutdown).
//
// It deliberately doesn't watch the connection's context: a message that
// was already saved must still be broadcast, and an unregister must still
// happen, even if the sender's connection has just died.
func (h *Hub) submit(cmd command) bool {
	// When both cases of a select are ready, Go picks one at random. Check
	// "stopped" on its own first, so a stopped hub reliably says no instead
	// of queueing commands that nobody will ever read.
	select {
	case <-h.stopped:
		return false
	default:
	}
	select {
	case h.commands <- cmd:
		return true
	case <-h.stopped:
		return false
	}
}

// apply carries out one command. Only Run calls it, so it may use the
// hub's maps freely.
func (h *Hub) apply(cmd command) {
	switch cmd.kind {
	case cmdRegister:
		h.register(cmd.client, cmd.msg)
	case cmdBroadcast:
		// The message is already saved, so deliver it even if its sender
		// has disconnected in the meantime.
		h.dropSlow(h.broadcast(cmd.room, cmd.msg))
		h.publish(Event{Kind: EventRoom, Room: cmd.room, Msg: cmd.msg})
	case cmdPrivate:
		h.deliverPrivate(cmd.msg, cmd.peer)
		h.publish(Event{Kind: EventPrivate, Msg: cmd.msg, Peer: cmd.peer.ID, PeerName: cmd.peer.Username})
	case cmdAccount:
		h.sendAccount(cmd.peer.ID, cmd.msg)
		h.publish(Event{Kind: EventAccount, Msg: cmd.msg, Peer: cmd.peer.ID})
	case cmdRemote:
		h.applyRemote(cmd.event)
	case cmdHello:
		h.publish(Event{Kind: EventHello})
		h.publishSync()
	case cmdSync:
		h.expireNodes()
		h.publishSync()
	case cmdUnregister, cmdJoin, cmdLeave, cmdDirect, cmdTyping, cmdWho:
		h.applyFromClient(cmd)
	default:
		// Impossible unless someone adds a command kind and forgets it
		// here. Say so loudly, and carry on serving everyone else
		// (JPL rule 5: check for "can't happen", and recover).
		slog.Error("hub: unknown command kind", "kind", int(cmd.kind))
	}
}

func (h *Hub) register(c *Client, ready Outbound) {
	if len(h.accounts[c.user.ID]) >= h.maxPerAccount {
		// Not registered, so no other command can reach it: closing send
		// here is the only close.
		c.goodbye = byeTooMany
		close(c.send)
		return
	}
	h.clients[c] = true
	if h.accounts[c.user.ID] == nil {
		h.accounts[c.user.ID] = make(map[*Client]bool)
	}
	h.accounts[c.user.ID][c] = true
	// The client is now discoverable for private delivery. Queue ready
	// here so the browser cannot observe it before registration.
	if ready.Type != "" && !c.trySend(ready) {
		h.removeClient(c, byeSlow)
	}
}

func (h *Hub) deliverPrivate(msg Outbound, peer auth.User) {
	h.sendAccount(msg.UserID, privateMessage(msg, peer.Username))
	h.sendAccount(peer.ID, privateMessage(msg, msg.User))
}

func (h *Hub) sendAccount(userID int64, msg Outbound) {
	var slow []*Client
	for c := range h.accounts[userID] {
		if !c.trySend(msg) {
			slow = append(slow, c)
		}
	}
	h.dropSlow(slow)
}

// applyFromClient carries out a command that only makes sense while its
// client is still connected.
func (h *Hub) applyFromClient(cmd command) {
	c := cmd.client
	if !h.clients[c] {
		// The client was already removed (for example it was too slow) and
		// its send channel is closed. A command from it can still be queued,
		// so ignore it: sending on a closed channel would crash the server.
		return
	}
	switch cmd.kind {
	case cmdUnregister:
		h.removeClient(c, byeNormal)
	case cmdJoin:
		h.dropSlow(h.join(c, cmd.room))
	case cmdLeave:
		h.dropSlow(h.leave(c, cmd.room))
	case cmdDirect:
		if !c.trySend(cmd.msg) {
			h.removeClient(c, byeSlow)
		}
	case cmdTyping:
		if c.rooms[cmd.room] {
			h.dropSlow(h.broadcast(cmd.room, cmd.msg))
			h.publish(Event{Kind: EventRoom, Room: cmd.room, Msg: cmd.msg})
		}
	case cmdWho:
		if !c.trySend(Outbound{Type: TypePresence, Room: cmd.room, Users: h.whoIsHere(cmd.room)}) {
			h.removeClient(c, byeSlow)
		}
	case cmdRegister, cmdBroadcast, cmdPrivate, cmdAccount, cmdRemote, cmdHello, cmdSync:
		// Handled in apply. They're listed so the exhaustive linter can
		// check that every kind has been thought about.
	}
}

// join adds c to a room and announces it. It returns the clients that were
// too slow to take the announcement.
func (h *Hub) join(c *Client, room string) []*Client {
	members, ok := h.rooms[room]
	if !ok {
		members = make(map[*Client]bool)
		h.rooms[room] = members
	}
	if members[c] {
		return nil // already in the room
	}
	members[c] = true
	c.rooms[room] = true
	h.addLocal(room, c.user)
	return h.announce(room, h.systemMessage(c, room, "joined"))
}

// leave takes c out of a room and announces it. It returns the clients that
// were too slow to take the announcement.
func (h *Hub) leave(c *Client, room string) []*Client {
	members := h.rooms[room]
	if !members[c] {
		return nil
	}
	delete(members, c)
	delete(c.rooms, room)
	h.removeLocal(room, c.user.ID)
	msg := h.systemMessage(c, room, "left")
	if len(members) == 0 {
		delete(h.rooms, room) // don't keep empty rooms around forever
		// Nobody here hears it, but the other servers must.
		h.publishSystem(room, msg)
		return nil
	}
	return h.announce(room, msg)
}

// announce sends a "joined" or "left" message to the room, here and on
// every other server. It returns the clients that were too slow to take it.
func (h *Hub) announce(room string, msg Outbound) []*Client {
	msg.Online = h.isOnline(room, msg.UserID)
	h.publishSystem(room, msg)
	return h.broadcast(room, msg)
}

func (h *Hub) systemMessage(c *Client, room, verb string) Outbound {
	return Outbound{
		Type: TypeSystem, Room: room, UserID: c.user.ID, User: c.user.Username,
		Text: c.user.Username + " " + verb, Time: h.now().UTC(),
	}
}

// broadcast fans a message out to every client in the room. It never
// blocks: a client whose send buffer is full is too slow, and instead of
// waiting for it (which would stall the whole hub) broadcast returns it so
// the caller can drop it.
//
// "Someone is typing" goes to everyone except the account that is typing:
// its other tabs know already.
func (h *Hub) broadcast(room string, msg Outbound) []*Client {
	var slow []*Client
	for c := range h.rooms[room] {
		if msg.Type == TypeTyping && c.user.ID == msg.UserID {
			continue
		}
		if !c.trySend(msg) {
			slow = append(slow, c)
		}
	}
	return slow
}

// dropSlow disconnects clients that couldn't keep up.
func (h *Hub) dropSlow(slow []*Client) {
	for _, c := range slow {
		h.removeClient(c, byeSlow)
	}
}

// removal is one client waiting to be removed, and why.
type removal struct {
	client *Client
	why    closeReason
}

// removeClient disconnects c and takes it out of every room.
//
// Leaving a room announces "c left" to the others. That announcement can
// find more clients too slow to take it, who must be removed too, which
// announces more leaves, and so on. Instead of calling itself for those
// (recursion, which JPL rule 1 bans), removeClient keeps a queue of
// clients still to remove.
//
// queued remembers who is already in the queue. Without it, a slow client
// would be added again by every announcement it misses while it waits its
// turn: with n slow clients sharing r rooms that is about r*n*n/2 entries,
// a gigabyte of memory for a few thousand clients. With it, each client
// enters the queue at most once, so the queue never holds more entries
// than there are clients, and the loop ends (JPL rules 2 and 3).
func (h *Hub) removeClient(c *Client, why closeReason) {
	queue := []removal{{c, why}}
	queued := map[*Client]bool{c: true}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		gone := next.client
		if !h.clients[gone] {
			continue // already removed
		}
		if next.why == byeSlow {
			slog.Warn("dropping slow client", "user", gone.user.Username)
		}
		delete(h.clients, gone)
		h.deleteAccountClient(gone)
		for room := range gone.rooms {
			for _, slow := range h.leave(gone, room) {
				if !queued[slow] {
					queued[slow] = true
					queue = append(queue, removal{slow, byeSlow})
				}
			}
		}
		// Closing send tells the client's writeLoop to close the
		// connection with this reason. Setting goodbye first is safe
		// without a lock: closing a channel "happens before" the receive
		// that sees it closed.
		gone.goodbye = next.why
		close(gone.send)
	}
}

func (h *Hub) deleteAccountClient(c *Client) {
	connections := h.accounts[c.user.ID]
	delete(connections, c)
	if len(connections) == 0 {
		delete(h.accounts, c.user.ID)
	}
}
