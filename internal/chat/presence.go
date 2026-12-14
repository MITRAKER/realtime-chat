package chat

import (
	"slices"

	"github.com/MITRAKER/realtime-chat/internal/auth"
)

// Presence answers "who is online in this room right now?", across every
// server in the cluster.
//
// A person is online in a room while at least one of their connections,
// on any server, has joined it. Each hub knows its own connections exactly
// (h.local) and what every other server last told it (h.remote, see
// cluster.go). Both are only touched by the hub goroutine, so, like the
// rest of the hub's state, they need no locks.
//
// Browsers learn about presence in two ways:
//
//   - they ask once, after joining: {"type":"presence","room":"general"},
//     and get the full list back: {"type":"presence","room":"general",
//     "users":["alice","bob"]}
//   - after that, every "joined" and "left" system message carries
//     "online": whether that person is still in the room somewhere. Bob
//     closing one of two tabs says "bob left" with online true; closing the
//     last one says online false.
//
// Sending the whole list on every change would be simpler for the browser,
// but in a room of n people each change would cost n frames of n names:
// n*n work per join. One flag per change costs n.

// member is one account's connections to one room on this server.
type member struct {
	name  string
	conns int
}

// addLocal counts one more connection of user in room.
func (h *Hub) addLocal(room string, user auth.User) {
	accounts := h.local[room]
	if accounts == nil {
		accounts = make(map[int64]*member)
		h.local[room] = accounts
	}
	m := accounts[user.ID]
	if m == nil {
		m = &member{name: user.Username}
		accounts[user.ID] = m
	}
	m.conns++
}

// removeLocal counts one connection fewer of user in room, and forgets
// the account and the room once nothing is left of them.
func (h *Hub) removeLocal(room string, userID int64) {
	accounts := h.local[room]
	m := accounts[userID]
	if m == nil {
		return
	}
	m.conns--
	if m.conns > 0 {
		return
	}
	delete(accounts, userID)
	if len(accounts) == 0 {
		delete(h.local, room)
	}
}

// isHere reports whether userID has a connection in room on this server.
func (h *Hub) isHere(room string, userID int64) bool {
	return h.local[room][userID] != nil
}

// isOnline reports whether userID has a connection in room on any server.
func (h *Hub) isOnline(room string, userID int64) bool {
	if h.isHere(room, userID) {
		return true
	}
	for _, n := range h.remote {
		if _, ok := n.rooms[room][userID]; ok {
			return true
		}
	}
	return false
}

// whoIsHere lists, sorted and without repeats, everyone online in room on
// any server.
func (h *Hub) whoIsHere(room string) []string {
	byID := make(map[int64]string)
	for id, m := range h.local[room] {
		byID[id] = m.name
	}
	for _, n := range h.remote {
		for id, name := range n.rooms[room] {
			byID[id] = name
		}
	}
	names := make([]string, 0, len(byID))
	for _, name := range byID {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// localSnapshot is this server's presence in the form other servers keep:
// room -> account ID -> username.
func (h *Hub) localSnapshot() map[string]map[int64]string {
	rooms := make(map[string]map[int64]string, len(h.local))
	for room, accounts := range h.local {
		names := make(map[int64]string, len(accounts))
		for id, m := range accounts {
			names[id] = m.name
		}
		rooms[room] = names
	}
	return rooms
}

// presenceChange tells the room's members on this server that someone
// came online or went offline without a "joined" or "left" message: when
// another server stops answering, or a sync shows a change we missed.
func (h *Hub) presenceChange(room string, userID int64, name string, online bool) {
	h.dropSlow(h.broadcast(room, Outbound{
		Type: TypePresence, Room: room, UserID: userID, User: name, Online: online,
	}))
}
