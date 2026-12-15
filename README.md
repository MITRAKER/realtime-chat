# realtime-chat

[![CI](https://github.com/MITRAKER/realtime-chat/actions/workflows/ci.yml/badge.svg)](https://github.com/MITRAKER/realtime-chat/actions/workflows/ci.yml)
[![CodeQL](https://github.com/MITRAKER/realtime-chat/actions/workflows/codeql.yml/badge.svg)](https://github.com/MITRAKER/realtime-chat/actions/workflows/codeql.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/MITRAKER/realtime-chat)](https://goreportcard.com/report/github.com/MITRAKER/realtime-chat)
[![Go version](https://img.shields.io/github/go-mod/go-version/MITRAKER/realtime-chat)](go.mod)
[![Release](https://img.shields.io/github/v/release/MITRAKER/realtime-chat?sort=semver)](https://github.com/MITRAKER/realtime-chat/releases)
[![License](https://img.shields.io/github/license/MITRAKER/realtime-chat)](LICENSE)

A real-time chat server written in Go, built step by step as a portfolio project
for WebSockets, PostgreSQL, Redis and concurrent programming.

Each step is a pull request, and [LEARNING.md](LEARNING.md) explains how and why
each piece was built.

[Watch the walkthrough](docs/realtime-chat-walkthrough.mp4) for a room
conversation and a live private exchange between two synthetic accounts.

> **Why it's built this way:** [the story behind the build](#the-story-behind-the-build)
> covers the thinking, the tools I chose and the ones I passed on, and what I learned.

## Status

| Step | What | Status |
|------|------|--------|
| 1 | WebSocket hub, rooms, message history, concurrency tests | done |
| 2 | Accounts (bcrypt), JWT login, WebSocket auth, PostgreSQL history with paging | done |
| 3 | Professional repo: CI/CD, linters, security scans, fuzzing, NASA/JPL coding rules, releases | done |
| 4 | React + TypeScript frontend, direct messages | done |
| 5 | Several servers kept in sync with Redis pub/sub, presence, typing indicators, rate limits | done |
| 6 | Load testing with k6, Docker Compose deployment, architecture write-up | done |

## Run it

You need [Go 1.26+](https://go.dev/dl/) and [Node.js 24](https://nodejs.org/) to build from source. Docker is optional.

**Quick start, no database** (everything is kept in memory and lost on restart):

```sh
npm --prefix web ci
npm --prefix web run build
go run ./cmd/server
```

**With PostgreSQL** (accounts and messages are saved):

```sh
docker compose up -d                 # starts PostgreSQL on localhost:5432
cp .env.example .env                 # then put a secret in JWT_SECRET:
#   JWT_SECRET=$(openssl rand -hex 32)
set -a; source .env; set +a
make run                            # builds the frontend and starts Go
```

Open `http://localhost:8080` in two browser windows and create two accounts.
Both start in `#general`. To open a private conversation, enter the other
account's username under **Direct messages**. The recipient can open a thread
from the sidebar when a private message arrives. To see earlier conversations
after signing in again, open the other person's username. Account sessions
live in browser memory, so reloading the page requires signing in again.

**The full deployment** (step 6): three servers behind nginx, with
PostgreSQL and Redis, all in Docker. [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)
explains how it fits together and what happens when a piece fails.

```sh
export JWT_SECRET=$(openssl rand -hex 32)
make deploy-up                       # then open http://localhost:8080
make loadtest PROFILE=smoke          # k6, through nginx (load and spike too)
make deploy-down
```

**With Docker** (the same small image that releases publish):

```sh
docker build -t realtime-chat .
docker run --rm -p 127.0.0.1:8080:8080 realtime-chat
```

Released versions also come as ready-made binaries on the
[releases page](https://github.com/MITRAKER/realtime-chat/releases) and as the
image `ghcr.io/mitraker/realtime-chat`.

**Several servers as one** (step 5). Start PostgreSQL and Redis, then two
servers on different ports that share them. Sign in on each port in a
different browser window: messages, who is online and "is typing" all cross
from one server to the other.

```sh
docker compose up -d                 # PostgreSQL and Redis
export DATABASE_URL='postgres://chat:chat@localhost:5432/chat?sslmode=disable'
export REDIS_URL=redis://localhost:6379/0 JWT_SECRET=$(openssl rand -hex 32)
make frontend
ADDR=:8081 NODE_ID=chat-1 go run ./cmd/server &
ADDR=:8082 NODE_ID=chat-2 go run ./cmd/server &
```

![Two browsers on two servers: presence and a typing indicator](docs/images/two-servers-presence-typing.png)

### Configuration

| Variable | Default | Meaning |
|----------|---------|---------|
| `ADDR` | `:8080` | address to listen on |
| `DATABASE_URL` | empty | PostgreSQL URL; empty means in-memory storage |
| `JWT_SECRET` | random | token signing secret, at least 32 characters |
| `TOKEN_TTL` | `24h` | how long a login lasts |
| `REDIS_URL` | empty | Redis URL; set it on every server to run them as one cluster |
| `NODE_ID` | host name | this server's name in the cluster, different on each server |
| `MAX_CONNECTIONS` | `10000` | WebSocket connections this server serves at once |

## API

| Method and path | Body / headers | Response |
|-----------------|----------------|----------|
| `POST /api/register` | `{"username", "password"}` | `201 {"token", "expiresAt", "user"}` |
| `POST /api/login` | `{"username", "password"}` | `200 {"token", "expiresAt", "user"}` |
| `GET /api/me` | `Authorization: Bearer <token>` | `200 {"id", "username"}` |
| `GET /ws` | WebSocket, see below | |
| `GET /healthz` | | `200` while the process runs |
| `GET /readyz` | | `200` when the database and Redis answer |

**WebSocket protocol.** Every frame is one JSON object with a `type`:

```text
-> {"type":"auth","token":"<jwt>"}            must be the first frame, within 5 s
<- {"type":"ready","userId":1,"user":"alice"}
-> {"type":"join","room":"general"}
<- {"type":"history","room":"general","messages":[...],"more":true}
-> {"type":"send","room":"general","text":"hi"}
<- {"type":"message","room":"general","id":7,"userId":1,"user":"alice","text":"hi","time":"..."}
-> {"type":"history","room":"general","before":7}   older page
-> {"type":"leave","room":"general"}
<- {"type":"system",...}   someone joined or left
-> {"type":"direct_send","peer":"bob","text":"free to review?"}
<- {"type":"direct_message","peer":"bob","id":8,"userId":1,"user":"alice","text":"free to review?","time":"..."}
-> {"type":"direct_history","peer":"bob","before":8}
<- {"type":"direct_history","peer":"bob","messages":[...]}
-> {"type":"presence","room":"general"}             who is online in the room?
<- {"type":"presence","room":"general","users":["alice","bob"]}
-> {"type":"typing","room":"general"}               or {"type":"typing","peer":"bob"}
<- {"type":"typing","room":"general","userId":1,"user":"alice"}
<- {"type":"error","text":"..."}
```

For direct messages, `peer` names the other account from the receiving tab's
perspective. The server resolves that account and uses the authenticated
sender's ID to scope storage and history. Live delivery goes to the signed-in
tabs of both participants. PostgreSQL keeps room and private history across
server restarts.

**Presence.** After joining, ask once for the room's `presence`. From then
on, every `system` frame ("alice joined", "alice left") carries `online`:
whether that person still has a connection in the room, on any server. A
`presence` frame with `user` and `online` reports a change that happened
without a join or leave, such as a server going down. Typing frames go to
everyone in the room except the typist's own tabs; the browser shows them
for a few seconds.

A missing, invalid or expired token closes the socket with code `4401`.
More than 20 connections for one account on one server close with `4429`.
Other close codes: `1001` when the server shuts down (reconnect in a moment),
`1007` for a frame that isn't valid JSON, and `1008` when the server drops a
client that can't keep up.

**Limits.** Each connection may send 10 frames per second on average (bursts
of 20); faster senders get an error frame. Each account may send 30 messages
per 10 seconds, counted across all its tabs and all servers (in Redis), and
one "typing" frame per second per connection is passed on. A server serves at
most `MAX_CONNECTIONS` WebSockets; past that, `/ws` answers `503` with
`Retry-After: 1`. Messages are at most 2000 bytes.
Room names are 1-64 letters, digits, `_` or `-`, and one connection can join
up to 100 rooms. Usernames are 3-32 letters, digits, `_` or `-`; passwords are
at least 8 characters and at most 72 bytes, without the NUL character. When too
many logins arrive at once, `/api/login` and `/api/register` answer `503` with
`Retry-After: 1`.

## Test it

```sh
go test -race ./...
```

Database tests are skipped unless `TEST_DATABASE_URL` is set. Redis tests
use an in-process [miniredis](https://github.com/alicebob/miniredis) unless
`TEST_REDIS_URL` points at a real Redis (CI does both). With
`docker compose up -d` running:

```sh
TEST_DATABASE_URL='postgres://chat:chat@localhost:5432/chat_test?sslmode=disable' \
TEST_REDIS_URL=redis://localhost:6379/1 go test -race ./...
```

The Makefile has a task for each of CI's main checks (`make help` lists them all):

```sh
make check     # tidy modules, go vet, golangci-lint, NASA/JPL rules, tests
make test-db   # all tests, including PostgreSQL (after `make db-up`)
make cover     # coverage report; CI fails below 80%
make fuzz      # each fuzz test for 30 seconds
make vuln      # known vulnerabilities in the code and its dependencies
```

## Performance

[loadtest/chat.js](loadtest/chat.js) is a k6 script in which every virtual
user logs in, joins a room of about 15 people and sends a message every 3
seconds. It measures the time from sending to delivery to every member of the
room, across servers. On three servers sharing one 4-core machine with
PostgreSQL, Redis and k6 itself:

| Profile | People | Messages delivered | Delivery p95 | p99 | Failed logins |
|---------|--------|--------------------|--------------|-----|---------------|
| load | 300 for 2 min | 218,000 (920/s) | 11 ms | 18 ms | 0 |
| spike | 0 to 1,000 in 20 s, held 40 s | 297,000 (1,960/s) | 5 ms | 8 ms | 0 |

[loadtest/README.md](loadtest/README.md) has the commands and the full
numbers. CI runs the smoke profile through nginx against the Docker Compose
deployment on every pull request.

## Quality and security

Every pull request must pass the CI workflow: about 50 linters with zero
findings allowed, a custom analyzer for NASA/JPL's "Power of Ten" rules, tests
with the race detector against a real PostgreSQL on two Go versions, a coverage
minimum, a vulnerability scan and builds for every platform. CodeQL and
dependency review run on every pull request too, fuzz tests run every day, and
Dependabot keeps dependencies current. Pushing a version tag publishes a
release.

- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md): the pieces, how a message
  travels, failure modes, deployment and scaling
- [docs/CODING_STANDARDS.md](docs/CODING_STANDARDS.md): the JPL rules and how
  each one is enforced
- [CONTRIBUTING.md](CONTRIBUTING.md): how to make a change, commit messages,
  releases
- [SECURITY.md](SECURITY.md): how to report a vulnerability
- [CHANGELOG.md](CHANGELOG.md): what changed in each version

## Project layout

```text
cmd/server/            main(): configuration, wiring, graceful shutdown
cmd/jplcheck/          the NASA/JPL rule checker (run: make jpl)
internal/app/          HTTP routes, end-to-end tests
internal/auth/         accounts, password hashing, JWTs, the /api endpoints
internal/chat/         the chat engine: hub, clients, WebSocket handler, protocol,
                       presence, typing, limits, cluster events
internal/cluster/      Redis pub/sub bus and shared rate limiter for several servers
internal/jplcheck/     the analyzer behind cmd/jplcheck
internal/postgres/     PostgreSQL stores and SQL migrations
deploy/                Docker Compose deployment: 3 servers, nginx, PostgreSQL, Redis
loadtest/              k6 load test and its results
web/                   the React + TypeScript client, embedded into the Go binary
scripts/               coverage and fuzzing scripts used by CI and make
docs/                  architecture, coding standards, screenshots
.github/               CI, CodeQL, release and dependency workflows; templates
```

## The story behind the build

### Why I built it

Chat looks simple until you try to run it on more than one server. A message
sent to server A has to reach someone whose socket lives on server B, a slow
phone on a bad network must not freeze a whole room, and "who is online" has
to survive a server crashing mid-sentence. I built this to learn real-time
systems and concurrency in Go the hard way: by writing every piece myself and
then load-testing it.

### How I thought about it

I built it in six steps, each a pull request with a chapter in
[LEARNING.md](LEARNING.md): a single-server WebSocket hub, then accounts and
PostgreSQL, then the engineering standards, then the React frontend and
direct messages, then several servers kept in sync through Redis, and finally
load tests and a Docker Compose deployment.
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) describes the result, including
what users see when each part fails.

The idea at the center is **one goroutine owns the shared state**. The hub
holds every map (rooms, accounts, presence) and everyone else sends it
commands on a channel, so the maps need no locks and the hub never waits for
anything slow: the database, sockets and Redis are all called from other
goroutines.

### The tools I chose, and the ones I didn't

| Need | I chose | I passed on | Why |
|---|---|---|---|
| Server push | WebSockets (`coder/websocket`) | Polling, long polling | Chat needs the server to push the moment someone types. Polling wastes requests and adds delay; long polling still costs a full HTTP request per message. The library checks the `Origin` header by default, which blocks cross-site WebSocket hijacking |
| Shared state | A single hub goroutine and channels | A mutex around the maps | One owner means commands are handled in order and the maps need no locks. It is the Go proverb "share memory by communicating" in practice |
| Login | JWTs signed with a shared secret | Server sessions | Any server can check a token without asking the others, which is what makes adding a fourth server a one-line change. The cost is that a token can't be revoked early, so it has a limited lifetime |
| Passwords | bcrypt | Fast hashes like SHA-256 | A slow hash makes a leaked database expensive to crack |
| Storage | PostgreSQL (`pgx`) | | Accounts and every message, the source of truth. A message is saved before it is published, so its ID is the same on every server |
| History paging | Keyset pagination (`id < $cursor`) | `LIMIT ... OFFSET` | OFFSET gets slower the further back you scroll and shifts pages when new messages arrive. Keyset is as fast on page 10,000 as on page 1 |
| Between servers | Several identical servers sharing Redis pub/sub | One bigger server (scaling up) | One machine can crash, has to restart for every release, and has finite CPU. Once a socket lives on one server, the servers must tell each other what happened, and pub/sub is exactly that. Redis carries only live events and counters, so a Redis outage loses no saved messages |
| Load testing | k6 with a custom delivery-latency metric | Counting only connection times | The number that matters is how long a message takes to reach everyone in the room, across servers. Thresholds written before the run turn numbers into a pass or fail that CI can enforce |
| Frontend | React and TypeScript, built by Vite and embedded in the Go binary | | One binary serves the page, `/api` and `/ws` on the same origin |

### Trade-offs I accepted

- **A slow client is disconnected, not waited for.** When its 64-message
  buffer is full, it is dropped and its browser reconnects and reloads
  history. Protecting the many from the one is what Slack and Discord do too.
- **Every server receives every event.** One Redis channel is simple and
  enough at this size. The architecture write-up lists the next steps in the
  order they would be needed: per-room channels, batched inserts, smaller
  presence snapshots, a Redis replica.
- **Presence is rebuilt from snapshots every 5 seconds**, so a crashed
  server's users go offline everywhere within 15 seconds instead of instantly.
  In return, nothing about presence is stored, so there is nothing to clean up.

### What I learned

- **Review your own code the way an attacker would.** After step 2, I tried to
  break the server and found classics: connections that never finish sending
  headers (Slowloris), bcrypt turned into a weapon by login floods, one client
  flooding a room, and text PostgreSQL can't store. Each one was reproduced with
  a failing test before it was fixed.
- **Claim only what you measured.** 300 people chatting for two minutes got
  218,000 deliveries at a p95 of 11 ms, but everything shared one 4-core
  machine. That shows no obvious bottleneck at this size; it doesn't say how
  many users a production cluster can hold, and the README says so.
- **Percentiles, not averages.** An average of 5 ms can hide one user in a
  hundred waiting a full second.

### Skills this project shows

**Hard skills:** Go concurrency (goroutines, channels, backpressure, graceful
shutdown, the race detector), WebSockets, JWT authentication, PostgreSQL with
migrations and keyset pagination, Redis pub/sub and atomic Lua scripts for
rate limits, distributed presence, load testing with k6, nginx load balancing
for WebSockets, hardened containers (distroless, read-only, no capabilities),
fuzzing, CI/CD with linters, CodeQL and a custom NASA/JPL rule checker
(`jplcheck`), React and TypeScript.

**Soft skills:** designing for failure first (a table of what users see when
each piece fails), being honest about what a benchmark proves, writing an
architecture document someone else can operate from, and breaking a big goal
into steps that each work on their own.

I built this with Claude Code as a pair programmer. I set the direction, made
the design calls, reviewed every change and held it to the checks above.
