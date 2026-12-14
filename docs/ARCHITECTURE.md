# Architecture

This is how realtime-chat is built and why: the pieces, how a message
travels, what happens when something fails, and where the limits are.
[LEARNING.md](../LEARNING.md) teaches the same ideas step by step;
this page is the overview.

## The pieces

```mermaid
flowchart LR
    B1[Browser] -- WebSocket --> LB
    B2[Browser] -- WebSocket --> LB
    B3[Browser] -- HTTPS /api --> LB
    LB[nginx<br/>least_conn] --> S1[chat-1]
    LB --> S2[chat-2]
    LB --> S3[chat-3]
    S1 & S2 & S3 -- accounts, messages --> PG[(PostgreSQL)]
    S1 & S2 & S3 -- events, rate-limit counters --> R[(Redis)]
```

| Piece | Job | Holds state? |
|-------|-----|--------------|
| **nginx** (`deploy/nginx.conf`) | one address for browsers; spreads new connections over the servers with the fewest open ones; passes WebSocket upgrades through | no |
| **chat server** (`cmd/server`, one Go binary with the React app embedded) | logs people in, holds their WebSockets, saves and delivers messages | only its own connections, in memory |
| **PostgreSQL** | accounts and every message: the source of truth | yes, on a volume |
| **Redis** | carries events between servers (pub/sub) and counts each account's messages | nothing that has to survive a restart |

The chat servers are identical and interchangeable. Any of them can answer
any request: logins are JWTs signed with a shared secret, so no server needs
to remember a session. That is what makes adding a fourth server a one-line
change.

## Inside one server

```mermaid
flowchart TB
    subgraph conn[each connection]
        RL[readLoop<br/>validate, rate-limit,<br/>save to PostgreSQL] 
        WL[writeLoop<br/>send buffer 64,<br/>pings]
    end
    RL -- command --> HUB
    HUB[hub goroutine<br/>owns rooms, accounts,<br/>presence maps] -- trySend --> WL
    HUB -- event --> OUT[outbox 4096] --> PUB[publisher goroutine] --> REDIS[(Redis)]
    REDIS --> SUB[subscriber goroutine] -- command --> HUB
```

One goroutine, the **hub**, owns every shared map (who is in which room,
which connections belong to which account, who is online). Everything else
asks it to do things by sending commands on one channel, so the maps need no
locks and commands are handled in the order they arrive. The hub never waits
for anything slow:

- the database is called from each connection's own goroutine, before the
  hub hears about a message;
- writing to a socket happens in each connection's write goroutine; a
  connection whose 64-message buffer is full is dropped rather than waited
  for;
- Redis is called from a publisher goroutine fed by a bounded outbox; if
  Redis stalls, events are dropped rather than waited for.

## How a message travels

```mermaid
sequenceDiagram
    participant A as alice (on chat-1)
    participant S1 as chat-1
    participant PG as PostgreSQL
    participant R as Redis
    participant S2 as chat-2
    participant B as bob (on chat-2)
    A->>S1: {"type":"send","room":"general","text":"hi"}
    S1->>S1: frame limit, account limit (Redis INCR)
    S1->>PG: INSERT ... RETURNING id
    S1->>A: {"type":"message","id":42,...}
    S1->>R: PUBLISH realtime-chat:events {room event, id 42}
    R->>S2: event
    S2->>B: {"type":"message","id":42,...}
```

The message is saved **before** it is published, so its ID comes from
PostgreSQL and is the same on every server. A browser that sees a message
both live and in a history page keeps one copy, by ID.

Direct messages travel the same way, addressed to both accounts' connections
on every server. Typing indicators and "joined"/"left" notices travel the
same way but are never saved.

## Presence

Each server knows its own connections exactly. Every "joined"/"left" event
says whether the sending server still has a connection of that person in the
room, and every 5 seconds each server publishes a snapshot of everyone
connected to it. Snapshots repair any missed event and double as a heartbeat:
a server not heard from for 15 seconds is presumed dead, and its people go
offline everywhere. A server that shuts down cleanly says "bye" instead, so
nobody has to wait. Nothing about presence is stored in Redis, so there is
nothing to clean up after a crash.

## When things fail

| Failure | What users see | Why |
|---------|----------------|-----|
| A chat server crashes | its users' browsers reconnect within seconds (backoff 0.8 to 8 s) and nginx sends them to a healthy server; others see those users go offline within 15 s, then online again | servers hold no state that isn't in PostgreSQL; presence expires |
| A chat server is deployed or restarted | its users are closed with 1001 "going away" and reconnect at once | graceful shutdown waits up to 10 s for goodbyes and says "bye" to the cluster |
| Redis goes down | people on the same server still chat; messages between servers stop arriving live but appear in history; the account limit fails open; `/readyz` reports not ready | Redis carries only live events and counters; messages are in PostgreSQL |
| PostgreSQL goes down | sending and history fail with an error frame; live connections stay open; `/readyz` reports not ready | the database is the source of truth, so nothing is delivered that wasn't saved |
| A slow client | it is disconnected (1008) once 64 messages are waiting for it | one slow reader must never slow down the room |
| A flood | error frames after 10 frames/s per connection or 30 messages/10 s per account; 4429 after 20 connections per account; 503 past `MAX_CONNECTIONS` | see the limits in [CODING_STANDARDS.md](CODING_STANDARDS.md) |

## Deployment

[`deploy/compose.yaml`](../deploy/compose.yaml) runs the whole picture
above on one machine: three chat servers built from the repository's
Dockerfile, nginx, PostgreSQL and Redis.

```sh
export JWT_SECRET=$(openssl rand -hex 32)
docker compose -f deploy/compose.yaml up -d --build --wait
open http://localhost:8080
```

- Only nginx publishes a port, and only on `127.0.0.1`. Put TLS in front of
  it (Caddy, a cloud load balancer) before exposing it.
- The chat containers are read-only, drop every Linux capability, run as a
  non-root user in a distroless image, and have CPU and memory limits.
- Health checks: the chat image has no shell, so the binary checks itself
  (`realtime-chat healthcheck`). Compose starts nginx only once all three
  servers are healthy, and the servers only once PostgreSQL and Redis are.
- All three servers run database migrations at start; an advisory lock in
  PostgreSQL makes them take turns.
- To add a server, copy a `chat-N` block with a new `NODE_ID` and add it to
  the `upstream` in `nginx.conf`.

On Kubernetes the same shape becomes a Deployment with N replicas, a Service,
an Ingress with WebSocket support, and managed PostgreSQL and Redis. Each pod
uses its pod name as `NODE_ID` (the default, the host name, already is).

CI starts this exact stack on every pull request and runs the k6 smoke test
through nginx against it (the "Deploy and smoke-test" job in
[ci.yml](../.github/workflows/ci.yml)).

## Load testing

[`loadtest/chat.js`](../loadtest/chat.js) is a k6 script that plays
people chatting: each virtual user logs in, joins a room of about 15 people,
and sends a message (and a typing notice) every 3 seconds. It measures the
time from sending a message to its delivery to *every* member of the room,
wherever they are connected, so the Redis hop between servers is included.
[`loadtest/README.md`](../loadtest/README.md) has the commands and
the latest results.

## Scaling further

The design has known next steps, in the order they would be needed:

1. **One Redis channel for everything.** Every server receives every event,
   even for rooms where it has nobody. Past a few dozen servers, subscribe
   per room (`room:<name>`) when the first local member joins and
   unsubscribe when the last leaves.
2. **PostgreSQL writes.** Every message is one `INSERT`. A single
   PostgreSQL instance handles thousands per second; beyond that, batch
   inserts, or partition the messages table by room.
3. **Presence snapshots** grow with the number of people per server. Past
   tens of thousands per server, send only changes plus a checksum.
4. **Redis availability.** One Redis is a single point of failure for live
   delivery between servers (not for data). Redis Sentinel or a managed
   Redis with a replica removes it.
