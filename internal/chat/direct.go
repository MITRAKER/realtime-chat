package chat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/MITRAKER/realtime-chat/internal/auth"
)

func (c *Client) handleDirect(ctx context.Context, in Inbound) bool {
	name := strings.TrimSpace(in.Peer)
	if auth.ValidateUsername(name) != nil {
		return c.directError(name, "enter a valid username")
	}
	if c.findUser == nil {
		return c.directError(name, "direct messages are unavailable")
	}
	dctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	peer, err := c.findUser(dctx, name)
	if errors.Is(err, auth.ErrNotFound) {
		return c.directError(name, "username not found")
	}
	if err != nil {
		return c.directFailure(ctx, name, "could not look up username", err)
	}
	if peer.ID == c.user.ID {
		return c.directError(peer.Username, "choose another account")
	}
	switch in.Type {
	case TypeDirectHistory:
		return c.directHistory(dctx, peer, in.Before)
	case TypeTyping:
		typing := Outbound{Type: TypeTyping, Peer: c.user.Username, UserID: c.user.ID, User: c.user.Username}
		return c.hub.submit(command{kind: cmdAccount, peer: peer, msg: typing})
	default: // TypeDirectSend, the only type left
		return c.postDirect(dctx, peer, in.Text)
	}
}

func (c *Client) postDirect(ctx context.Context, peer auth.User, text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return true
	}
	if problem := textProblem(text); problem != "" {
		return c.directError(peer.Username, problem)
	}
	if !c.allowMessage(ctx) {
		return c.directError(peer.Username, tooFast)
	}
	msg, err := c.store.SaveMessage(ctx, privateKey(c.user.ID, peer.ID), c.user, text)
	if err != nil {
		return c.directFailure(ctx, peer.Username, "could not save direct message", err)
	}
	return c.hub.submit(command{kind: cmdPrivate, msg: msg, peer: peer})
}

func (c *Client) directHistory(ctx context.Context, peer auth.User, before int64) bool {
	msgs, more, err := c.store.History(ctx, privateKey(c.user.ID, peer.ID), before, historyPageSize)
	if err != nil {
		return c.directFailure(ctx, peer.Username, "could not load direct history", err)
	}
	for i, msg := range msgs {
		msgs[i] = privateMessage(msg, peer.Username)
	}
	return c.reply(Outbound{Type: TypeDirectHistory, Peer: peer.Username, Messages: msgs, More: more})
}

// A private storage key is derived solely from the authenticated account and
// a resolved recipient. Colons cannot appear in a public room name, and the
// internal key is never returned in a WebSocket frame.
func privateKey(first, second int64) string {
	return fmt.Sprintf("dm:%d:%d", min(first, second), max(first, second))
}

func privateMessage(msg Outbound, peer string) Outbound {
	msg.Type, msg.Room, msg.Peer = TypeDirectMessage, "", peer
	return msg
}

func (c *Client) directError(peer, text string) bool {
	return c.reply(Outbound{Type: TypeError, Peer: peer, Text: text})
}

func (c *Client) directFailure(ctx context.Context, peer, problem string, err error) bool {
	if errors.Is(ctx.Err(), context.Canceled) {
		return false
	}
	slog.Error(problem, "err", err)
	return c.directError(peer, problem)
}
