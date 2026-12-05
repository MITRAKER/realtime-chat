import { useEffect, useRef, useState } from 'react'

export type Session = { token: string; user: { id: number; username: string } }
type Scope = 'room' | 'direct'
type Connection = 'Connecting' | 'Online' | 'Reconnecting' | 'Session expired'
export type Message = { id: number; userId: number; user: string; text: string; time: string }
export type Thread = {
  key: string
  scope: Scope
  name: string
  messages: Message[]
  more: boolean
  unread: number
}

type Frame = {
  type: string
  room?: string
  peer?: string
  id?: number
  userId?: number
  user?: string
  text?: string
  time?: string
  messages?: Message[]
  more?: boolean
  token?: string
  before?: number
}

function thread(scope: Scope, name: string): Thread {
  const key = scope + ':' + (scope === 'direct' ? name.toLowerCase() : name)
  return { key, scope, name, messages: [], more: false, unread: 0 }
}

const general = thread('room', 'general')

function mergeMessages(messages: Message[], incoming: Message[]) {
  const byId = new Map(messages.map(message => [message.id, message]))
  for (const message of incoming) byId.set(message.id, message)
  return [...byId.values()].sort((left, right) => left.id - right.id)
}

function historyFrame(conversation: Thread, before?: number): Frame {
  return conversation.scope === 'direct'
    ? { type: 'direct_history', peer: conversation.name, before }
    : { type: before ? 'history' : 'join', room: conversation.name, before }
}

export function useChat(session: Session) {
  const socket = useRef<WebSocket | null>(null)
  const focused = useRef(general)
  const pendingDirect = useRef<string | null>(null)
  const [active, setActive] = useState(general)
  const [threads, setThreads] = useState<Record<string, Thread>>({ [general.key]: general })
  const [status, setStatus] = useState<Connection>('Connecting')
  const [error, setError] = useState('')
  const [directError, setDirectError] = useState('')

  function select(next: Thread) {
    focused.current = next
    setActive(next)
    setThreads(current => ({
      ...current,
      [next.key]: { ...(current[next.key] ?? next), unread: 0 },
    }))
    setError('')
  }

  useEffect(() => {
    let disposed = false
    let retryTimer = 0
    let delay = 800

    function receive(frame: Frame) {
      if (frame.type === 'ready') {
        setStatus('Online')
        delay = 800
        socket.current?.send(JSON.stringify(historyFrame(focused.current)))
      } else if (frame.type === 'error') {
        if (frame.peer?.toLowerCase() === pendingDirect.current) {
          pendingDirect.current = null
          setDirectError(frame.text ?? 'The conversation could not open.')
        } else {
          setError(frame.text ?? 'The chat server could not complete the action.')
        }
      } else {
        updateThread(frame)
      }
    }

    function updateThread(frame: Frame) {
      if (!['history', 'direct_history', 'message', 'direct_message'].includes(frame.type)) return
      const name = frame.peer ?? frame.room
      if (!name) return
      const next = thread(frame.peer ? 'direct' : 'room', name)
      const incoming = frame.id && frame.userId && frame.user && frame.time && frame.text
        ? [{ id: frame.id, userId: frame.userId, user: frame.user, time: frame.time, text: frame.text }]
        : frame.messages ?? []
      if (frame.type === 'direct_history' && name.toLowerCase() === pendingDirect.current) {
        pendingDirect.current = null
        select(next)
      }
      const unread = frame.id && focused.current.key !== next.key && frame.userId !== session.user.id ? 1 : 0
      setThreads(current => {
        const previous = current[next.key] ?? next
        return {
          ...current,
          [next.key]: {
            ...previous,
            name,
            messages: mergeMessages(previous.messages, incoming),
            more: frame.id ? previous.more : Boolean(frame.more),
            unread: previous.unread + unread,
          },
        }
      })
    }

    function connect() {
      const scheme = location.protocol === 'https:' ? 'wss:' : 'ws:'
      const connection = new WebSocket(scheme + '//' + location.host + '/ws')
      socket.current = connection
      connection.onopen = () => connection.send(JSON.stringify({ type: 'auth', token: session.token }))
      connection.onmessage = event => receive(JSON.parse(event.data) as Frame)
      connection.onclose = event => {
        if (disposed) return
        pendingDirect.current = null
        if (event.code === 4401) {
          setStatus('Session expired')
          return
        }
        setStatus('Reconnecting')
        retryTimer = window.setTimeout(connect, delay)
        delay = Math.min(delay * 2, 8_000)
      }
    }

    connect()
    return () => {
      disposed = true
      window.clearTimeout(retryTimer)
      if (socket.current) {
        socket.current.onmessage = null
        socket.current.close()
      }
    }
  }, [session.token, session.user.id])

  function send(frame: Frame) {
    if (status !== 'Online' || socket.current?.readyState !== WebSocket.OPEN) {
      setError('Chat is disconnected. Try again once it reconnects.')
      return false
    }
    socket.current.send(JSON.stringify(frame))
    return true
  }

  function open(next: Thread) {
    pendingDirect.current = null
    select(next)
    send(historyFrame(next))
  }

  function startDirect(name: string) {
    setDirectError('')
    if (send({ type: 'direct_history', peer: name })) pendingDirect.current = name.toLowerCase()
  }

  const conversation = threads[active.key] ?? active
  return {
    conversation,
    threads: Object.values(threads),
    status,
    error,
    directError,
    open,
    joinRoom: (name: string) => open(thread('room', name)),
    startDirect,
    loadOlder: () => send(historyFrame(conversation, conversation.messages[0]?.id)),
    post: (text: string) => {
      setError('')
      return conversation.scope === 'direct'
        ? send({ type: 'direct_send', peer: conversation.name, text })
        : send({ type: 'send', room: conversation.name, text })
    },
  }
}
