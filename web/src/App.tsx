import { type FormEvent, useLayoutEffect, useRef, useState } from 'react'
import { type Session, type Thread, useChat } from './chat'

const usernamePattern = '[A-Za-z0-9_\\-]{3,32}'
const roomPattern = '[A-Za-z0-9_\\-]{1,64}'
const timeFormat = new Intl.DateTimeFormat(undefined, { hour: 'numeric', minute: '2-digit' })

function Brand() {
  return <div className="brand"><span className="brand-mark" aria-hidden="true">↳</span>Realtime Chat</div>
}

export function App() {
  const [session, setSession] = useState<Session | null>(null)
  return session
    ? <Workspace session={session} signOut={() => setSession(null)} />
    : <SignIn signedIn={setSession} />
}

function SignIn({ signedIn }: { signedIn: (session: Session) => void }) {
  const [action, setAction] = useState<'login' | 'register'>('login')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    setError('')
    setBusy(true)
    const data = Object.fromEntries(new FormData(event.currentTarget))
    try {
      const response = await fetch('/api/' + action, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(data),
      })
      const body = await response.json() as Session & { error?: string }
      if (!response.ok) {
        setError(body.error ?? 'Try again in a moment.')
        return
      }
      signedIn(body)
    } catch {
      setError('Could not reach the chat server. Try again in a moment.')
    } finally {
      setBusy(false)
    }
  }

  const login = action === 'login'
  return (
    <main className="sign-in">
      <section className="account">
        <Brand />
        <div className="account-title">
          <h1>{login ? 'Sign in to chat' : 'Create your account'}</h1>
          <p>Talk in a room or start a private conversation.</p>
        </div>
        <form className="account-form" onSubmit={submit}>
          <label>Username
            <input name="username" autoComplete="username" pattern={usernamePattern}
              title="3 to 32 letters, digits, underscores or hyphens" required />
          </label>
          <label>Password
            <input type="password" name="password"
              autoComplete={login ? 'current-password' : 'new-password'} minLength={login ? undefined : 8} required />
          </label>
          {error && <p className="form-error" role="alert">{error}</p>}
          <button className="primary" type="submit" disabled={busy}>
            {busy ? 'Connecting…' : login ? 'Sign in' : 'Create account'}
          </button>
        </form>
        <div className="account-switch">
          <span>{login ? 'New here?' : 'Already have an account?'}</span>
          <button type="button" className="subtle" disabled={busy} onClick={() => {
            setAction(login ? 'register' : 'login')
            setError('')
          }}>{login ? 'Create an account' : 'Sign in'}</button>
        </div>
      </section>
    </main>
  )
}

function Workspace({ session, signOut }: { session: Session; signOut: () => void }) {
  const chat = useChat(session)
  const online = chat.status === 'Online'
  const { conversation, threads } = chat
  const privateChat = conversation.scope === 'direct'
  const [room, setRoom] = useState('')
  const [peer, setPeer] = useState('')

  return (
    <div className="workspace">
      <aside className="sidebar" aria-label="Chat navigation">
        <Brand />
        <nav aria-label="Conversations">
          <div className="nav-group">
            <h2>Rooms</h2>
            <ThreadLinks threads={threads.filter(item => item.scope === 'room')}
              active={conversation.key} open={chat.open} />
            <form className="nav-form" onSubmit={event => {
              event.preventDefault()
              chat.joinRoom(room.trim())
              setRoom('')
            }}>
              <input aria-label="Room name" placeholder="Room name" required pattern={roomPattern}
                value={room} onChange={event => setRoom(event.target.value)} disabled={!online} />
              <button className="sidebar-button" type="submit" disabled={!online}>Join</button>
            </form>
          </div>
          <div className="nav-group">
            <h2>Direct messages</h2>
            <ThreadLinks threads={threads.filter(item => item.scope === 'direct')}
              active={conversation.key} open={chat.open} />
            <form className="nav-form" onSubmit={event => {
              event.preventDefault()
              chat.startDirect(peer.trim())
            }}>
              <input aria-label="Recipient username" placeholder="Username" required pattern={usernamePattern}
                value={peer} onChange={event => setPeer(event.target.value)} disabled={!online} />
              <button className="sidebar-button" type="submit" disabled={!online}>Open</button>
            </form>
            {chat.directError && <p className="nav-error" role="alert">{chat.directError}</p>}
          </div>
        </nav>
        <footer className="profile">
          <span className="avatar profile-avatar" aria-hidden="true">{initials(session.user.username)}</span>
          <span className="profile-name">{session.user.username}</span>
          <button type="button" className="sidebar-button" onClick={signOut}>Sign out</button>
        </footer>
      </aside>
      <main className="conversation" aria-label={privateChat ? 'Direct conversation' : 'Room conversation'}>
        <header className="conversation-head">
          <div>
            <p className="conversation-kind">{privateChat ? 'Direct message' : 'Room'}</p>
            <h1>{privateChat ? '@' : '#'}{conversation.name}</h1>
            {!privateChat && online && <Presence users={conversation.online} />}
          </div>
          <div className="connection" data-online={online} role="status">
            <span aria-hidden="true" />{chat.status}
          </div>
        </header>
        <Transcript key={'transcript:' + conversation.key} thread={conversation} userId={session.user.id}
          online={online} loadOlder={chat.loadOlder} />
        <Typing users={chat.typists} />
        <Composer key={'composer:' + conversation.key} online={online} expired={chat.status === 'Session expired'}
          thread={conversation} error={chat.error} post={chat.post} typing={chat.typing} />
      </main>
    </div>
  )
}

// Presence lists who is in the room right now, on any server.
function Presence({ users }: { users: string[] }) {
  if (users.length === 0) return null
  const shown = users.slice(0, 5)
  return (
    <p className="presence" aria-label={users.length + ' online: ' + users.join(', ')}>
      <span className="presence-dot" aria-hidden="true" />
      {users.length} online
      <span className="presence-names" aria-hidden="true">
        {shown.join(', ')}{users.length > shown.length ? ' and ' + (users.length - shown.length) + ' more' : ''}
      </span>
    </p>
  )
}

function Typing({ users }: { users: string[] }) {
  let text = ''
  if (users.length === 1) text = users[0] + ' is typing…'
  else if (users.length === 2) text = users[0] + ' and ' + users[1] + ' are typing…'
  else if (users.length > 2) text = 'Several people are typing…'
  return <p className="typing" aria-live="polite">{text}</p>
}

function ThreadLinks({ threads, active, open }: { threads: Thread[]; active: string; open: (thread: Thread) => void }) {
  return (
    <ul className="thread-links">
      {threads.map(thread => (
        <li key={thread.key}>
          <button className="thread-link" type="button" onClick={() => open(thread)}
            aria-current={active === thread.key ? 'true' : undefined}>
            <span aria-hidden="true" className="thread-prefix">{thread.scope === 'direct' ? '@' : '#'}</span>
            <span className="thread-name">{thread.name}</span>
            {thread.unread > 0 && <span className="unread" aria-label={thread.unread + ' unread'}>{thread.unread}</span>}
          </button>
        </li>
      ))}
    </ul>
  )
}

function initials(name: string) {
  return name.split(/[-_]+/).map(part => part[0] ?? '').join('').slice(0, 2).toUpperCase()
}

function Transcript({ thread, userId, online, loadOlder }: {
  thread: Thread; userId: number; online: boolean; loadOlder: () => boolean
}) {
  const pane = useRef<HTMLElement>(null)
  const pinned = useRef(true)
  const previousFirst = useRef<number | undefined>(undefined)
  const previousHeight = useRef(0)
  useLayoutEffect(() => {
    if (!pane.current) return
    const newFirst = thread.messages[0]?.id
    if (previousFirst.current && newFirst && newFirst < previousFirst.current) {
      pane.current.scrollTop += pane.current.scrollHeight - previousHeight.current
    } else if (pinned.current) {
      pane.current.scrollTop = pane.current.scrollHeight
    }
    previousFirst.current = newFirst
    previousHeight.current = pane.current.scrollHeight
  }, [thread.messages])
  return (
    <section className="transcript" ref={pane} aria-label="Messages" role="log"
      onScroll={event => {
        const { scrollTop, scrollHeight, clientHeight } = event.currentTarget
        pinned.current = scrollHeight - (scrollTop + clientHeight) < 50
      }}>
      {thread.more && <button className="older" type="button" onClick={loadOlder} disabled={!online}>Load older messages</button>}
      {thread.messages.length === 0 && (
        <div className="empty">
          <span aria-hidden="true">{thread.scope === 'direct' ? '@' : '#'}</span>
          <h2>{online ? 'No messages yet' : 'Waiting for a connection'}</h2>
          {online && <p>{thread.scope === 'direct' ? 'Send a message to ' + thread.name + '.' : 'Send the first message in this room.'}</p>}
        </div>
      )}
      <ol className="messages">
        {thread.messages.map(message => {
          const own = message.userId === userId
          return (
            <li key={message.id} className={own ? 'message own' : 'message'}>
              <span className="avatar" aria-hidden="true">{initials(message.user)}</span>
              <div className="message-body">
                <div className="message-meta">
                  <span>{own ? 'You' : message.user}</span>
                  <time dateTime={message.time}>{timeFormat.format(new Date(message.time))}</time>
                </div>
                <p>{message.text}</p>
              </div>
            </li>
          )
        })}
      </ol>
    </section>
  )
}

function Composer({ thread, online, expired, error, post, typing }: {
  thread: Thread; online: boolean; expired: boolean; error: string; post: (text: string) => boolean; typing: () => void
}) {
  const [draft, setDraft] = useState('')
  const place = thread.scope === 'room' ? '#' + thread.name : '@' + thread.name
  const tooLong = new TextEncoder().encode(draft.trim()).length > 2000
  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (online && !tooLong && draft.trim() && post(draft)) setDraft('')
  }
  return (
    <form className="composer" onSubmit={submit}>
      {error && <p className="form-error" role="alert">{error}</p>}
      {tooLong && <p className="form-error" role="alert">Shorten the message to 2,000 bytes.</p>}
      <div className="composer-row">
        <input aria-label="Message" placeholder={expired ? 'Sign out and sign in to reconnect' : 'Message ' + place}
          autoComplete="off" value={draft} disabled={expired} onChange={event => {
            setDraft(event.target.value)
            if (event.target.value.trim()) typing()
          }} />
        <button className="primary" type="submit" disabled={!online || !draft.trim() || tooLong}>Send <span aria-hidden="true">↗</span></button>
      </div>
    </form>
  )
}
