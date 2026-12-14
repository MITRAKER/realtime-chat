package chat

import (
	"context"
	"log/slog"
	"time"

	"github.com/MITRAKER/realtime-chat/internal/auth"
)

// Running several servers
//
// One server can only hold so many connections. To serve more people, run
// several behind a load balancer. But then alice may be connected to
// server A and bob to server B, and a message alice sends must still reach
// bob. So every server publishes what happens on it as an Event on a Bus
// (Redis pub/sub in production, see internal/cluster), and every server
// subscribes and replays the other servers' events to its own clients.
//
// The rules that keep this simple and safe:
//
//   - The database stays the one source of truth for messages. A message
//     is saved first, then published, so its ID is the same everywhere and
//     browsers drop the duplicates they might see in history and live.
//   - The hub goroutine never waits for the network. It drops events into
//     a buffered outbox, and a separate goroutine publishes them. If Redis
//     is slow, the outbox fills and new events are dropped with a warning:
//     other servers miss some live messages (they are still in history),
//     but this server keeps serving its own clients at full speed.
//   - Events from other servers arrive as commands on the hub's ordinary
//     queue, so they are handled in order by the one goroutine that owns
//     the maps, exactly like local commands.
//   - Every server says every few seconds who is connected to it (a sync).
//     A server that stops saying it is presumed dead after nodeTimeout, and
//     its people go offline. Nothing has to be cleaned up in Redis.

const (
	// outboxSize is how many events may wait to be published. At a few
	// hundred bytes each this is a few megabytes at most (JPL rule 3).
	outboxSize = 4096
	// syncInterval is how often a server tells the others who is here.
	syncInterval = 5 * time.Second
	// nodeTimeout is how long a silent server is trusted. Three missed
	// syncs means it has crashed or lost its connection to Redis.
	nodeTimeout = 3 * syncInterval
	// maxNodes caps how many other servers a hub keeps track of.
	maxNodes = 256
	// publishTimeout bounds one publish, so a hung Redis can't hold up
	// the outbox forever.
	publishTimeout = 2 * time.Second
)

// Kinds of Event.
const (
	EventRoom    = "room"    // Msg goes to everyone in Room (a message, "joined"/"left", typing)
	EventPrivate = "private" // Msg is a saved direct message between Msg.UserID and Peer
	EventAccount = "account" // Msg goes to every connection of account Peer
	EventSync    = "sync"    // Rooms is everyone connected to the sending server
	EventHello   = "hello"   // a server has just subscribed: please sync
	EventBye     = "bye"     // the sending server is shutting down
)

// Event is something that happened on one server that the others need to
// know about. It travels between servers as JSON.
type Event struct {
	Node     string   `json:"node"` // the server it comes from
	Kind     string   `json:"kind"`
	Room     string   `json:"room,omitempty"`
	Msg      Outbound `json:"msg,omitzero"`
	Peer     int64    `json:"peer,omitempty"`     // EventPrivate, EventAccount: the other account
	PeerName string   `json:"peerName,omitempty"` // EventPrivate: its username
	// Here is set on a "joined" or "left" message: whether the sending
	// server still has a connection of that account in the room.
	Here bool `json:"here,omitempty"`
	// Rooms is set on EventSync: room -> account ID -> username.
	Rooms map[string]map[int64]string `json:"rooms,omitempty"`
}

// Bus carries events between the servers of a cluster.
type Bus interface {
	// Publish sends e to every subscribed server, this one included.
	Publish(ctx context.Context, e Event) error
	// Subscribe calls deliver with every event published by any server,
	// in the order each server published them, until ctx ends. It calls
	// ready each time the subscription starts, including after it has
	// reconnected, so the hub can ask the others for their presence.
	Subscribe(ctx context.Context, ready func(), deliver func(Event)) error
}

// nodeState is what one other server last told us.
type nodeState struct {
	seen  time.Time
	rooms map[string]map[int64]string // room -> account ID -> username
}

// setHere records whether the server has a connection of account id in
// room.
func (n *nodeState) setHere(room string, id int64, name string, here bool) {
	accounts := n.rooms[room]
	if !here {
		delete(accounts, id)
		if len(accounts) == 0 {
			delete(n.rooms, room)
		}
		return
	}
	if accounts == nil {
		accounts = make(map[int64]string)
		n.rooms[room] = accounts
	}
	accounts[id] = name
}

// startBus starts the goroutines that publish the outbox and deliver
// other servers' events. Both stop when ctx ends.
func (h *Hub) startBus(ctx context.Context) {
	h.busLoops.Add(2)
	go func() {
		defer h.busLoops.Done()
		h.publishLoop(ctx)
	}()
	go func() {
		defer h.busLoops.Done()
		err := h.bus.Subscribe(ctx,
			func() { h.submit(command{kind: cmdHello}) },
			func(e Event) { h.submit(command{kind: cmdRemote, event: e}) })
		if err != nil && ctx.Err() == nil {
			slog.Error("cluster: subscription ended", "err", err)
		}
	}()
}

// publishLoop publishes queued events one at a time, in order.
func (h *Hub) publishLoop(ctx context.Context) {
	// jpl:loop returns when ctx ends (the hub has stopped), after
	// publishing what is still queued.
	for {
		select {
		case e := <-h.outbox:
			h.publishNow(ctx, e)
		case <-ctx.Done():
			// The hub has stopped, so nothing new arrives: publish what is
			// left (the "bye", most importantly), at most outboxSize events.
			flush := context.WithoutCancel(ctx)
			for range len(h.outbox) {
				h.publishNow(flush, <-h.outbox)
			}
			return
		}
	}
}

func (h *Hub) publishNow(ctx context.Context, e Event) {
	pctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	if err := h.bus.Publish(pctx, e); err != nil {
		slog.Warn("cluster: publish failed", "kind", e.Kind, "err", err)
	}
}

// publish queues e for the other servers without waiting. Only the hub
// goroutine calls it.
func (h *Hub) publish(e Event) {
	if h.bus == nil {
		return
	}
	e.Node = h.node
	select {
	case h.outbox <- e:
	default:
		slog.Warn("cluster: outbox full, event not published", "kind", e.Kind)
	}
}

// publishSystem publishes a "joined" or "left" message, with whether this
// server still has a connection of that account in the room.
func (h *Hub) publishSystem(room string, msg Outbound) {
	h.publish(Event{Kind: EventRoom, Room: room, Msg: msg, Here: h.isHere(room, msg.UserID)})
}

// publishSync tells the other servers everyone who is connected here.
func (h *Hub) publishSync() {
	if h.bus == nil {
		return
	}
	h.publish(Event{Kind: EventSync, Rooms: h.localSnapshot()})
}

// applyRemote carries out an event from another server. Only Run calls it.
func (h *Hub) applyRemote(e Event) {
	if e.Node == "" || e.Node == h.node {
		return // our own event coming back, or a malformed one
	}
	switch e.Kind {
	case EventBye:
		h.replaceNode(e.Node, nil)
		return
	case EventSync:
		h.replaceNode(e.Node, e.Rooms)
		return
	}
	n := h.nodeFor(e.Node)
	if n == nil {
		return
	}
	n.seen = h.now()
	switch e.Kind {
	case EventRoom:
		h.remoteRoom(n, e)
	case EventPrivate:
		h.deliverPrivate(e.Msg, auth.User{ID: e.Peer, Username: e.PeerName})
	case EventAccount:
		h.sendAccount(e.Peer, e.Msg)
	case EventHello:
		h.publishSync()
	default:
		slog.Warn("cluster: unknown event kind", "kind", e.Kind, "node", e.Node)
	}
}

// remoteRoom delivers a room event from another server to the room's
// members here. A "joined" or "left" message also updates that server's
// presence, and its online flag is worked out again here: this server
// may know of a connection that the sender doesn't yet.
func (h *Hub) remoteRoom(n *nodeState, e Event) {
	if !validRoomName(e.Room) {
		slog.Warn("cluster: event for an invalid room name")
		return
	}
	msg := e.Msg
	if msg.Type == TypeSystem {
		n.setHere(e.Room, msg.UserID, msg.User, e.Here)
		msg.Online = h.isOnline(e.Room, msg.UserID)
	}
	h.dropSlow(h.broadcast(e.Room, msg))
}

// nodeFor returns what we know about server name, adding it if it is new.
// It returns nil if there are already maxNodes other servers.
func (h *Hub) nodeFor(name string) *nodeState {
	if n := h.remote[name]; n != nil {
		return n
	}
	if len(h.remote) >= maxNodes {
		slog.Warn("cluster: too many servers, ignoring one", "node", name)
		return nil
	}
	n := &nodeState{seen: h.now(), rooms: make(map[string]map[int64]string)}
	h.remote[name] = n
	return n
}

// presenceKey is one account in one room.
type presenceKey struct {
	room string
	id   int64
}

// replaceNode replaces everything we know about server name's presence
// with rooms (nil: the server is gone) and tells local members about
// everyone who came online or went offline because of it.
func (h *Hub) replaceNode(name string, rooms map[string]map[int64]string) {
	names := make(map[presenceKey]string)
	if old := h.remote[name]; old != nil {
		collectKeys(names, old.rooms)
	}
	collectKeys(names, rooms)
	before := make(map[presenceKey]bool, len(names))
	for k := range names {
		before[k] = h.isOnline(k.room, k.id)
	}
	if rooms == nil {
		delete(h.remote, name)
	} else if n := h.nodeFor(name); n != nil {
		n.seen, n.rooms = h.now(), rooms
	}
	for k, user := range names {
		if online := h.isOnline(k.room, k.id); online != before[k] {
			h.presenceChange(k.room, k.id, user, online)
		}
	}
}

func collectKeys(into map[presenceKey]string, rooms map[string]map[int64]string) {
	for room, accounts := range rooms {
		for id, name := range accounts {
			into[presenceKey{room, id}] = name
		}
	}
}

// expireNodes forgets servers that have been silent for too long.
func (h *Hub) expireNodes() {
	for name, n := range h.remote {
		if h.now().Sub(n.seen) > nodeTimeout {
			slog.Warn("cluster: server stopped answering, its people go offline", "node", name)
			h.replaceNode(name, nil)
		}
	}
}
