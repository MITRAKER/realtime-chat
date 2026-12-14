// k6 load test for the chat server: many people in many rooms, each sending
// a message every few seconds, through the load balancer.
//
//   k6 run loadtest/chat.js                          smoke: 10 people, 30 s
//   k6 run -e PROFILE=load loadtest/chat.js          ramp to 300 people
//   k6 run -e PROFILE=spike loadtest/chat.js         jump to 1000 people
//   k6 run -e BASE_URL=http://host:8080 ...          another server
//   k6 run -e BASE_URL=http://a:8081,http://b:8082   no load balancer: each
//                                                    VU picks a server
//
// Or with Docker, no install needed (see loadtest/README.md):
//   docker run --rm --network host -v "$PWD/loadtest:/scripts:ro" \
//     grafana/k6:2.4.0 run /scripts/chat.js
//
// What it measures, besides k6's built-in ws_* metrics:
//   message_latency   send -> delivery to every member of the room, in ms.
//                     Members are spread over all servers, so this includes
//                     the hop through Redis to the other servers.
//   ws_ready          share of connections that logged in
//   messages_received chat messages delivered (each send fans out to the room)
//   error_frames      error frames from the server (rate limits, for one)
import http from 'k6/http'
import { check, fail } from 'k6'
import { Counter, Rate, Trend } from 'k6/metrics'
import { clearInterval, setInterval, setTimeout } from 'k6/timers'
import { WebSocket } from 'k6/websockets'

const BASE_URLS = (__ENV.BASE_URL || 'http://localhost:8080').split(',').map(url => url.trim().replace(/\/$/, ''))
const BASE_URL = BASE_URLS[0] // accounts are made here; every server shares them
const WS_URLS = BASE_URLS.map(url => url.replace(/^http/, 'ws') + '/ws')
const PROFILE = __ENV.PROFILE || 'smoke'
// About 15 people per room unless ROOMS says otherwise, so each message
// fans out to a realistic crowd.
const ROOMS_SET = Number(__ENV.ROOMS || 0)
const SEND_EVERY_MS = Number(__ENV.SEND_EVERY_MS || 3000)
const SESSION_MS = Number(__ENV.SESSION_MS || 30000) // one connection's lifetime
// Several VUs share an account, as one person has several tabs. Keep
// PER_ACCOUNT * (10 s / SEND_EVERY_MS) under the server's 30 messages per
// 10 s per account, or the rate limit (correctly) refuses messages.
const PER_ACCOUNT = 4

const profiles = {
  smoke: { executor: 'constant-vus', vus: 10, duration: '30s' },
  load: {
    executor: 'ramping-vus',
    startVUs: 0,
    gracefulRampDown: '35s',
    stages: [
      { duration: '1m', target: 300 },
      { duration: '2m', target: 300 },
      { duration: '30s', target: 0 },
    ],
  },
  spike: {
    executor: 'ramping-vus',
    startVUs: 0,
    gracefulRampDown: '35s',
    stages: [
      { duration: '20s', target: 1000 },
      { duration: '40s', target: 1000 },
      { duration: '20s', target: 0 },
    ],
  },
}
if (!profiles[PROFILE]) fail(`unknown PROFILE ${PROFILE}: use ${Object.keys(profiles).join(', ')}`)
const scenario = profiles[PROFILE]
const maxVUs = scenario.vus || Math.max(...scenario.stages.map(stage => stage.target))
const ROOMS = ROOMS_SET || Math.max(1, Math.ceil(maxVUs / 15))

export const options = {
  scenarios: { chat: { ...scenario, gracefulStop: '15s' } },
  setupTimeout: '10m',
  thresholds: {
    // These are the pass/fail criteria: k6 exits non-zero if one fails.
    ws_ready: ['rate>0.99'],
    message_latency: ['p(95)<250', 'p(99)<1000'],
    checks: ['rate>0.99'],
    error_frames: ['count<10'],
  },
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
}

const messageLatency = new Trend('message_latency', true)
const wsReady = new Rate('ws_ready')
const messagesReceived = new Counter('messages_received')
const messagesSent = new Counter('messages_sent')
const errorFrames = new Counter('error_frames')

// register creates one account, retrying while the server is busy hashing
// other passwords (it answers 503 when too many logins arrive at once).
function register(username) {
  const body = JSON.stringify({ username, password: 'load-test-password' })
  const params = { headers: { 'Content-Type': 'application/json' }, tags: { name: 'register' } }
  for (let attempt = 0; attempt < 20; attempt++) {
    const res = http.post(`${BASE_URL}/api/register`, body, params)
    if (res.status === 201) return res.json('token')
    if (res.status !== 503) fail(`register ${username}: ${res.status} ${res.body}`)
    const wait = Date.now() + 250 * (attempt + 1)
    while (Date.now() < wait) { /* back off; setup has no timers */ }
  }
  fail(`register ${username}: server stayed busy`)
}

// setup runs once, before the VUs start: it makes the accounts they share.
export function setup() {
  const run = Date.now().toString(36).slice(-6)
  const accounts = Math.ceil(maxVUs / PER_ACCOUNT)
  const tokens = []
  for (let i = 0; i < accounts; i++) tokens.push(register(`k6_${run}_${i}`))
  return { tokens }
}

// The default function is one VU's session: connect, log in, join a room,
// chat for SESSION_MS, leave. k6 then starts another session for the VU.
export default function (data) {
  const token = data.tokens[(__VU - 1) % data.tokens.length]
  const room = `load-${__VU % ROOMS}`
  const ws = new WebSocket(WS_URLS[__VU % WS_URLS.length])
  let ready = false
  let closing = false
  let sender = null

  ws.onopen = () => ws.send(JSON.stringify({ type: 'auth', token }))

  ws.onmessage = event => {
    const frame = JSON.parse(event.data)
    switch (frame.type) {
      case 'ready':
        ready = true
        wsReady.add(true)
        ws.send(JSON.stringify({ type: 'join', room }))
        ws.send(JSON.stringify({ type: 'presence', room }))
        sender = setInterval(() => {
          ws.send(JSON.stringify({ type: 'typing', room }))
          ws.send(JSON.stringify({ type: 'send', room, text: `t=${Date.now()} vu=${__VU}` }))
          messagesSent.add(1)
        }, SEND_EVERY_MS)
        break
      case 'history':
        check(frame, { 'joined with history': f => f.room === room })
        break
      case 'presence':
        if (frame.users) check(frame, { 'presence lists people': f => f.users.length > 0 })
        break
      case 'message': {
        const sent = /^t=(\d+) /.exec(frame.text || '')
        if (sent) {
          messageLatency.add(Date.now() - Number(sent[1]))
          messagesReceived.add(1)
        }
        break
      }
      case 'error':
        errorFrames.add(1)
        console.warn(`VU ${__VU}: error frame: ${frame.text}`)
        break
    }
  }

  ws.onerror = event => {
    if (closing) return // frames still in flight after our own close
    if (!ready) wsReady.add(false)
    console.warn(`VU ${__VU}: websocket error: ${event.error}`)
  }

  ws.onclose = event => {
    if (sender) clearInterval(sender)
    if (!ready) wsReady.add(false)
    // 1000: we closed it. 1001: the server is shutting down. Anything else
    // (4401 unauthorized, 4429 too many connections, 1008 too slow) is a
    // failure worth seeing.
    check(event, { 'closed normally': e => !ready || e.code === 1000 || e.code === 1005 })
  }

  setTimeout(() => {
    if (sender) clearInterval(sender)
    closing = true
    ws.close()
  }, SESSION_MS)
}
