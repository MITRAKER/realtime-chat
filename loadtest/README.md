# Load tests

[`chat.js`](chat.js) is a [k6](https://k6.io) script that plays people
chatting. Each virtual user (VU):

1. logs in (VUs share accounts four at a time, like tabs of one person),
2. opens a WebSocket, joins a room of about 15 people and asks who is online,
3. sends a typing notice and a message every 3 seconds,
4. closes after 30 seconds, then starts again with a new connection.

Every message carries the time it was sent, and every member of the room that
receives it records how long it took. Members are spread over all the
servers, so **`message_latency` includes the trip through Redis** to the
other servers.

## Run it

Start the deployment, then run k6 in Docker (nothing to install):

```sh
export JWT_SECRET=$(openssl rand -hex 32)
make deploy-up
make loadtest                       # smoke: 10 VUs for 30 s
make loadtest PROFILE=load          # ramp to 300 VUs, hold 2 min
make loadtest PROFILE=spike         # 0 to 1000 VUs in 20 s, hold 40 s
```

Without the load balancer, list the servers and each VU picks one:

```sh
make loadtest PROFILE=load BASE_URL=http://127.0.0.1:8081,http://127.0.0.1:8082,http://127.0.0.1:8083
```

Other settings, as `-e NAME=value` to `k6 run`: `ROOMS` (default: about 15
people per room), `SEND_EVERY_MS` (3000) and `SESSION_MS` (30000).

## Pass or fail

The thresholds in `chat.js` decide whether a run passes. k6 exits non-zero
when one fails, so CI can use them:

| Metric | Threshold | Meaning |
|--------|-----------|---------|
| `ws_ready` | > 99% | connections that logged in |
| `message_latency` | p95 < 250 ms, p99 < 1 s | send to delivery, to every room member |
| `checks` | > 99% | joined with history, presence listed, closed normally |
| `error_frames` | < 10 | error frames from the server, such as rate limits |

## Results

Run on 14 December 2026 with k6 2.4.0 against three servers (from this
branch) sharing PostgreSQL 16 and Redis 7, **all on one 4-core, 16 GB
machine together with k6 itself**. Each VU connected to one of the three
servers directly, by VU number.

| | load | spike |
|---|------|-------|
| Virtual users | 0 to 300 in 1 min, held 2 min | 0 to 1,000 in 20 s, held 40 s |
| WebSocket sessions | 1,800, all logged in | 2,500, all logged in |
| Messages sent | 15,900 | 22,399 |
| Deliveries (sent x room size) | 218,129 (920/s) | 297,534 (1,962/s) |
| `message_latency` median | 4 ms | 3 ms |
| `message_latency` p95 | **11 ms** | **5 ms** |
| `message_latency` p99 | **18 ms** | **8 ms** |
| `message_latency` max | 38 ms | 30 ms |
| WebSocket connect p95 | 3.3 ms | 1.2 ms |
| Error frames, failed checks, failed HTTP requests | 0 | 0 |

Every threshold passed with a wide margin. The spike's latency is lower than
the load run's although it has more people: with 1,000 VUs the script makes
67 rooms instead of 20, so each message fans out to the same ~15 people, and
the machine was not yet the bottleneck at either size.

**What this does and doesn't show.** Everything shared one machine, so these
numbers show that the design has no obvious bottleneck at a thousand
concurrent users; they are not a capacity figure for a production cluster.
To find that, run k6 from separate machines, raise the load until a
threshold fails, and watch which resource runs out first (`docker stats`,
PostgreSQL's insert rate, Redis CPU).
