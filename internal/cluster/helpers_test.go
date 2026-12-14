package cluster

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/MITRAKER/realtime-chat/internal/auth"
	"github.com/MITRAKER/realtime-chat/internal/chat"
)

var testSecret = []byte("test-secret-that-is-at-least-32-bytes-long")

// hubClient is one running chat server of a test cluster.
type hubClient struct {
	srv    *httptest.Server
	tokens *auth.Tokens
}

// startHub runs a chat server named node on bus. Every server of a test
// shares one in-memory store, standing in for PostgreSQL.
func startHub(t *testing.T, node string, bus chat.Bus) *hubClient {
	t.Helper()
	tokens, err := auth.NewTokens(testSecret, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	hub := chat.NewHubWith(chat.HubOptions{Node: node, Bus: bus})
	done := make(chan struct{})
	go hub.Run(done)
	srv := httptest.NewServer(chat.NewHandler(hub, sharedStore, tokens, nil))
	t.Cleanup(func() {
		srv.Close()
		close(done)
	})
	return &hubClient{srv: srv, tokens: tokens}
}

var sharedStore = chat.NewMemoryStore(100)

// conn is one logged-in test connection.
type conn struct{ c *websocket.Conn }

func (h *hubClient) connect(t *testing.T, user auth.User) *conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	tok, _, err := h.tokens.Issue(user)
	if err != nil {
		t.Fatal(err)
	}
	cn := &conn{c: c}
	cn.write(t, chat.Inbound{Type: chat.TypeAuth, Token: tok})
	cn.waitFor(t, func(o chat.Outbound) bool { return o.Type == chat.TypeReady })
	return cn
}

func (cn *conn) write(t *testing.T, in chat.Inbound) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, cn.c, in); err != nil {
		t.Fatal(err)
	}
}

func (cn *conn) join(t *testing.T, room string) {
	t.Helper()
	cn.write(t, chat.Inbound{Type: chat.TypeJoin, Room: room})
	cn.waitFor(t, func(o chat.Outbound) bool { return o.Type == chat.TypeHistory })
}

func (cn *conn) send(t *testing.T, room, text string) {
	t.Helper()
	cn.write(t, chat.Inbound{Type: chat.TypeSend, Room: room, Text: text})
}

// waitFor reads frames until one matches, failing after 5 seconds.
func (cn *conn) waitFor(t *testing.T, match func(chat.Outbound) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// jpl:loop returns when a frame matches; a read error (including the
	// timeout) fails the test.
	for {
		var out chat.Outbound
		if err := wsjson.Read(ctx, cn.c, &out); err != nil {
			t.Fatalf("read: %v", err)
		}
		if match(out) {
			return
		}
	}
}
