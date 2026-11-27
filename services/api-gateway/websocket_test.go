package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/mock"
	"github.com/ctx42/testing/pkg/must"
	"github.com/gorilla/websocket"
	"golang.org/x/time/rate"

	chat "kubechat/proto/chat"
)

// --- message routing -----------------------------------------------------

func Test_Gateway_handleMessage_sendMessage_tabular(t *testing.T) {
	tt := []struct {
		testN string

		content any
		want    *chat.SendMessageRequest // nil: chat service must not be called
	}{
		{
			testN:   "valid",
			content: map[string]any{"recipient_id": "bob", "message": "hi"},
			want:    &chat.SendMessageRequest{SenderId: "alice", RecipientId: "bob", Message: "hi"},
		},
		{
			testN:   "extra fields are ignored",
			content: map[string]any{"recipient_id": "bob", "message": "hi", "priority": 1},
			want:    &chat.SendMessageRequest{SenderId: "alice", RecipientId: "bob", Message: "hi"},
		},
		{testN: "missing recipient", content: map[string]any{"message": "hi"}},
		{testN: "missing message", content: map[string]any{"recipient_id": "bob"}},
		{testN: "non-string recipient", content: map[string]any{"recipient_id": 7, "message": "hi"}},
		{testN: "non-string message", content: map[string]any{"recipient_id": "bob", "message": 5}},
		{testN: "empty object", content: map[string]any{}},
		{testN: "wrong content type", content: "hi bob"},
		{testN: "no content", content: nil},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			g := newTestGateway(t)
			if tc.want != nil {
				g.chat.On("SendMessage", mock.AnyCtx, protoEq(tc.want)).
					Return(&chat.SendMessageResponse{MessageId: "m1", Success: true}, nil).Once()
			}
			c := newTestClient("alice")

			// --- When ---
			g.handleMessage(c, &Message{Type: "send_message", Content: tc.content})

			// --- Then ---
			assertNoMessage(t, c)
			assert.Len(t, 0, g.bus.messages())
		})
	}
}

func Test_Gateway_handleMessage(t *testing.T) {
	t.Run("sender cannot be spoofed", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		want := &chat.SendMessageRequest{SenderId: "alice", RecipientId: "bob", Message: "hi"}
		g.chat.On("SendMessage", mock.AnyCtx, protoEq(want)).
			Return(&chat.SendMessageResponse{MessageId: "m1", Success: true}, nil).Once()
		c := newTestClient("alice")

		// --- When ---
		g.handleMessage(c, &Message{
			Type:    "send_message",
			UserID:  "mallory",
			Content: map[string]any{"recipient_id": "bob", "message": "hi", "sender_id": "mallory"},
		})

		// --- Then ---
		assert.True(t, g.chat.AssertCallCount("SendMessage", 1))
	})

	t.Run("chat service error is not reported to the client", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		want := &chat.SendMessageRequest{SenderId: "alice", RecipientId: "bob", Message: "hi"}
		g.chat.On("SendMessage", mock.AnyCtx, protoEq(want)).Return(nil, errors.New("down")).Once()
		c := newTestClient("alice")

		// --- When ---
		g.handleMessage(c, &Message{
			Type:    "send_message",
			Content: map[string]any{"recipient_id": "bob", "message": "hi"},
		})

		// --- Then ---
		assertNoMessage(t, c)
	})

	t.Run("get online users", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		g.presence.users = []string{"alice", "bob"}
		c := newTestClient("alice")
		before := counterValue(wsMessages)

		// --- When ---
		g.handleMessage(c, &Message{Type: "get_online_users"})

		// --- Then ---
		assert.JSON(t, `{"type":"online_users","content":["alice","bob"]}`, string(recvRaw(t, c)))
		assert.Equal(t, before+1, counterValue(wsMessages))
	})

	t.Run("get online users with a full buffer does not block", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c := &Client{UserID: "alice", Send: make(chan []byte, 1)}
		c.Send <- []byte("pending")
		before := counterValue(wsMessages)

		// --- When ---
		done := make(chan struct{})
		go func() {
			g.handleMessage(c, &Message{Type: "get_online_users"})
			close(done)
		}()

		// --- Then ---
		assert.ChannelWillClose(t, "1s", done, "handleMessage blocked on a full send buffer")
		assert.Equal(t, "pending", string(<-c.Send))
		assert.Equal(t, before, counterValue(wsMessages))
	})

	t.Run("get online users fails", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		g.presence.onlineErr = errors.New("down")
		c := newTestClient("alice")
		before := counterValue(wsMessages)

		// --- When ---
		g.handleMessage(c, &Message{Type: "get_online_users"})

		// --- Then ---
		assertNoMessage(t, c)
		assert.Equal(t, before, counterValue(wsMessages))
	})

	t.Run("unknown type is ignored", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c := newTestClient("alice")

		// --- When ---
		g.handleMessage(c, &Message{Type: "nope", Content: map[string]any{"recipient_id": "bob"}})

		// --- Then ---
		assertNoMessage(t, c)
		assert.Len(t, 0, g.bus.messages())
	})

	t.Run("empty type is ignored", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c := newTestClient("alice")

		// --- When ---
		g.handleMessage(c, &Message{})

		// --- Then ---
		assertNoMessage(t, c)
		assert.Len(t, 0, g.bus.messages())
	})
}

func Test_Gateway_handleMessage_events_tabular(t *testing.T) {
	tt := []struct {
		testN string

		msg         Message
		wantPayload string // "" means nothing is published
	}{
		{
			testN:       "typing started",
			msg:         Message{Type: "typing_event", Content: map[string]any{"recipient_id": "bob", "is_typing": true}},
			wantPayload: `{"sender_id":"alice","recipient_id":"bob","is_typing":true}`,
		},
		{
			testN:       "typing stopped",
			msg:         Message{Type: "typing_event", Content: map[string]any{"recipient_id": "bob", "is_typing": false}},
			wantPayload: `{"sender_id":"alice","recipient_id":"bob"}`,
		},
		{
			testN:       "non-bool is_typing counts as stopped",
			msg:         Message{Type: "typing_event", Content: map[string]any{"recipient_id": "bob", "is_typing": "yes"}},
			wantPayload: `{"sender_id":"alice","recipient_id":"bob"}`,
		},
		{
			testN: "typing sender cannot be spoofed",
			msg: Message{Type: "typing_event", UserID: "mallory", Content: map[string]any{
				"recipient_id": "bob", "is_typing": true, "sender_id": "mallory",
			}},
			wantPayload: `{"sender_id":"alice","recipient_id":"bob","is_typing":true}`,
		},
		{
			testN:       "read receipt",
			msg:         Message{Type: "read_receipt", Content: map[string]any{"recipient_id": "bob", "message_id": "m1"}},
			wantPayload: `{"sender_id":"alice","recipient_id":"bob","message_id":"m1"}`,
		},
		{
			testN: "read receipt sender cannot be spoofed",
			msg: Message{Type: "read_receipt", Content: map[string]any{
				"recipient_id": "bob", "message_id": "m1", "sender_id": "mallory",
			}},
			wantPayload: `{"sender_id":"alice","recipient_id":"bob","message_id":"m1"}`,
		},
		{testN: "typing with non-object content", msg: Message{Type: "typing_event", Content: "bob"}},
		{testN: "read receipt with non-object content", msg: Message{Type: "read_receipt", Content: []any{"bob"}}},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			g := newTestGateway(t)

			// --- When ---
			g.handleMessage(newTestClient("alice"), &tc.msg)

			// --- Then ---
			msgs := g.bus.messages()
			if tc.wantPayload == "" {
				assert.Len(t, 0, msgs)
				return
			}
			assert.Len(t, 1, msgs)
			assert.Equal(t, "chat.events.bob", msgs[0].Subject)
			assert.JSON(t, tc.wantPayload, string(msgs[0].Data))
		})
	}
}

func Test_trySend(t *testing.T) {
	t.Run("space available", func(t *testing.T) {
		// --- Given ---
		c := &Client{Send: make(chan []byte, 1)}

		// --- When ---
		have := trySend(c, []byte("a"))

		// --- Then ---
		assert.True(t, have)
		assert.Equal(t, "a", string(<-c.Send))
	})

	t.Run("buffer full", func(t *testing.T) {
		// --- Given ---
		c := &Client{Send: make(chan []byte, 1)}
		c.Send <- []byte("a")

		// --- When ---
		have := trySend(c, []byte("b"))

		// --- Then ---
		assert.False(t, have)
		assert.Len(t, 1, c.Send)
		assert.Equal(t, "a", string(<-c.Send))
	})
}

// --- pumps ---------------------------------------------------------------

// pumpClient returns a registered client whose connection is the gateway side
// of a live WebSocket, and the remote peer.
func pumpClient(t *testing.T, g *testGateway, userID string) (*Client, *websocket.Conn) {
	t.Helper()
	server, peer := wsPair(t)
	c := newTestClient(userID)
	c.Conn = server
	g.clientsMutex.Lock()
	g.clients[userID] = c
	g.clientsMutex.Unlock()
	return c, peer
}

// startReadPump runs g.readPump the way handleWebSocket does, including the
// connection gauge increment readPump undoes on exit. Cleanup waits for the
// pump to finish entirely so it cannot skew the gauge for later tests.
func startReadPump(t *testing.T, g *testGateway, c *Client) {
	t.Helper()
	base := gaugeValue(wsConnections)
	wsConnections.Inc()
	go g.readPump(c)
	t.Cleanup(func() {
		assert.ChannelWillClose(t, "2s", c.done, "read pump did not exit")
		assert.Wait(t, "2s", func() bool { return gaugeValue(wsConnections) == base },
			"read pump did not release the connection gauge")
	})
}

func Test_Gateway_readPump(t *testing.T) {
	t.Run("routes messages and cleans up when the peer disconnects", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		want := &chat.SendMessageRequest{SenderId: "alice", RecipientId: "bob", Message: "hi"}
		g.chat.On("SendMessage", mock.AnyCtx, protoEq(want)).
			Return(&chat.SendMessageResponse{MessageId: "m1"}, nil).Once()
		c, peer := pumpClient(t, g, "alice")
		base := gaugeValue(wsConnections)
		startReadPump(t, g, c)

		// --- When ---
		must.Nil(peer.WriteJSON(Message{Type: "send_message", Content: map[string]string{"recipient_id": "bob", "message": "hi"}}))
		must.Nil(peer.Close())

		// --- Then ---
		assert.ChannelWillClose(t, "2s", c.done)
		assert.Nil(t, g.currentClient("alice"))
		assert.Equal(t, []string{"alice"}, g.presence.offlineCalls())
		assert.Wait(t, "2s", func() bool { return gaugeValue(wsConnections) == base })
	})

	t.Run("rate limited messages are dropped", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		for _, text := range []string{"1", "2"} {
			want := &chat.SendMessageRequest{SenderId: "alice", RecipientId: "bob", Message: text}
			g.chat.On("SendMessage", mock.AnyCtx, protoEq(want)).
				Return(&chat.SendMessageResponse{MessageId: "m" + text}, nil).Once()
		}
		c, peer := pumpClient(t, g, "alice")
		c.Limiter = rate.NewLimiter(0, 2) // a burst of two, never refilled
		startReadPump(t, g, c)

		// --- When ---
		for _, text := range []string{"1", "2", "3", "4"} {
			msg := Message{Type: "send_message", Content: map[string]string{"recipient_id": "bob", "message": text}}
			must.Nil(peer.WriteJSON(msg))
		}
		must.Nil(peer.Close())

		// --- Then ---
		assert.ChannelWillClose(t, "2s", c.done)
		assert.True(t, g.chat.AssertCallCount("SendMessage", 2))
	})

	t.Run("session continues after a rate limited message", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		logs := captureLog(t)
		routed := make(chan struct{})
		want := &chat.SendMessageRequest{SenderId: "alice", RecipientId: "bob", Message: "after"}
		g.chat.On("SendMessage", mock.AnyCtx, protoEq(want)).
			Return(&chat.SendMessageResponse{MessageId: "m1"}, nil).Once().
			Alter(func(mock.Arguments) { close(routed) })
		c, peer := pumpClient(t, g, "alice")
		c.Limiter = rate.NewLimiter(0, 0) // rejects everything until reconfigured
		startReadPump(t, g, c)

		// --- When ---
		dropped := Message{Type: "send_message", Content: map[string]string{"recipient_id": "bob", "message": "dropped"}}
		must.Nil(peer.WriteJSON(dropped))
		limited := assert.Wait(t, "2s", func() bool {
			return strings.Contains(logs.String(), "Rate limit exceeded for user alice")
		}, "message was not rate limited")
		c.Limiter.SetLimit(rate.Inf)
		after := Message{Type: "send_message", Content: map[string]string{"recipient_id": "bob", "message": "after"}}
		must.Nil(peer.WriteJSON(after))

		// --- Then ---
		if limited {
			assert.ChannelWillClose(t, "2s", routed, "message after the dropped one was not routed")
		}
		assert.Same(t, c, g.currentClient("alice"))
		must.Nil(peer.Close())
	})

	t.Run("replaced client leaves the new registration alone", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		old, peer := pumpClient(t, g, "alice")
		current := newTestClient("alice")
		g.clientsMutex.Lock()
		g.clients["alice"] = current
		g.clientsMutex.Unlock()
		startReadPump(t, g, old)

		// --- When ---
		must.Nil(peer.Close())

		// --- Then ---
		assert.ChannelWillClose(t, "2s", old.done)
		assert.Same(t, current, g.currentClient("alice"))
		assert.Len(t, 0, g.presence.offlineCalls())
	})

	t.Run("close frame from the peer ends the session", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c, peer := pumpClient(t, g, "alice")
		startReadPump(t, g, c)

		// --- When ---
		msg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
		must.Nil(peer.WriteControl(websocket.CloseMessage, msg, time.Now().Add(time.Second)))

		// --- Then ---
		assert.ChannelWillClose(t, "2s", c.done)
		assert.Nil(t, g.currentClient("alice"))
		assert.Equal(t, []string{"alice"}, g.presence.offlineCalls())
		assert.Wait(t, "2s", func() bool {
			// Fails only once the underlying connection is closed.
			return c.Conn.NetConn().SetReadDeadline(time.Now()) != nil
		}, "connection was not closed")
	})
}

func Test_Gateway_writePump(t *testing.T) {
	// startWritePump runs g.writePump and returns a channel closed when it
	// returns.
	startWritePump := func(t *testing.T, g *testGateway, c *Client) <-chan struct{} {
		t.Helper()
		returned := make(chan struct{})
		go func() {
			g.writePump(c)
			close(returned)
		}()
		t.Cleanup(func() {
			assert.ChannelWillClose(t, "2s", returned, "write pump did not exit")
		})
		return returned
	}

	read := func(t *testing.T, peer *websocket.Conn) (int, string, error) {
		t.Helper()
		must.Nil(peer.SetReadDeadline(time.Now().Add(2 * time.Second)))
		typ, data, err := peer.ReadMessage()
		return typ, string(data), err
	}

	t.Run("writes queued messages in order", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c, peer := pumpClient(t, g, "alice")
		startWritePump(t, g, c)

		// --- When ---
		c.Send <- []byte(`{"n":1}`)
		c.Send <- []byte(`{"n":2}`)

		// --- Then ---
		for _, want := range []string{`{"n":1}`, `{"n":2}`} {
			typ, data, err := read(t, peer)
			assert.NoError(t, err)
			assert.Equal(t, websocket.TextMessage, typ)
			assert.Equal(t, want, data)
		}
		close(c.done)
	})

	t.Run("done stops the pump and closes the connection", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c, peer := pumpClient(t, g, "alice")
		returned := startWritePump(t, g, c)

		// --- When ---
		close(c.done)

		// --- Then ---
		assert.ChannelWillClose(t, "2s", returned)
		_, _, err := read(t, peer)
		assert.True(t, websocket.IsCloseError(err, websocket.CloseAbnormalClosure), "error: %v", err)
	})

	t.Run("closed send channel sends a close frame", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c, peer := pumpClient(t, g, "alice")
		returned := startWritePump(t, g, c)

		// --- When ---
		close(c.Send)

		// --- Then ---
		assert.ChannelWillClose(t, "2s", returned)
		_, _, err := read(t, peer)
		assert.True(t, websocket.IsCloseError(err, websocket.CloseNoStatusReceived), "error: %v", err)
	})

	t.Run("write error stops the pump", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c, _ := pumpClient(t, g, "alice")
		must.Nil(c.Conn.Close())
		returned := startWritePump(t, g, c)

		// --- When ---
		c.Send <- []byte("lost")

		// --- Then ---
		assert.ChannelWillClose(t, "2s", returned)
		assert.Len(t, 0, c.Send)
	})
}

// --- end-to-end ----------------------------------------------------------

func Test_Gateway_handleWebSocket(t *testing.T) {
	t.Run("rejects missing or invalid token", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		srv := startGateway(t, g)

		for query, wantBody := range map[string]string{
			"":               "Token required\n",
			"?token=bad":     "Unauthorized\n",
			"?token=a.b.c":   "Unauthorized\n",
			"?other=ignored": "Token required\n",
		} {
			// --- When ---
			resp, err := http.Get(srv.URL + "/ws" + query)

			// --- Then ---
			assert.NoError(t, err)
			body := string(must.Value(io.ReadAll(resp.Body)))
			must.Nil(resp.Body.Close())
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "query %q", query)
			assert.Equal(t, wantBody, body, "query %q", query)
		}
		assert.Len(t, 0, g.presence.onlineCalls())
		assert.Len(t, 0, g.bus.subjects())
	})

	t.Run("rejects token in the authorization header only", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		srv := startGateway(t, g)
		req := must.Value(http.NewRequest(http.MethodGet, srv.URL+"/ws", nil))
		req.Header.Set("Authorization", "Bearer "+validToken(t, "bob"))

		// --- When ---
		resp, err := http.DefaultClient.Do(req)

		// --- Then ---
		assert.NoError(t, err)
		must.Nil(resp.Body.Close())
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("plain HTTP request with a valid token is not upgraded", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		srv := startGateway(t, g)

		// --- When ---
		resp, err := http.Get(srv.URL + "/ws?token=" + validToken(t, "bob"))

		// --- Then ---
		assert.NoError(t, err)
		must.Nil(resp.Body.Close())
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Nil(t, g.currentClient("bob"))
		assert.Len(t, 0, g.presence.onlineCalls())
		assert.Len(t, 0, g.bus.subjects())
	})

	t.Run("delivers messages", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		sent := make(chan struct{})
		want := &chat.SendMessageRequest{SenderId: "bob", RecipientId: "alice", Message: "yo"}
		g.chat.On("SendMessage", mock.AnyCtx, protoEq(want)).
			Return(&chat.SendMessageResponse{MessageId: "m2", Success: true}, nil).Once().
			Alter(func(mock.Arguments) { close(sent) })
		srv := startGateway(t, g)
		base := gaugeValue(wsConnections)

		conn := dialWS(t, srv, "bob")
		waitClient(t, g, "bob", nil)

		// --- When ---
		data := must.Value(json.Marshal(&chat.Message{MessageId: "m1", SenderId: "alice", Content: "hi"}))
		g.bus.deliver("chat.messages.bob", data)

		// --- Then ---
		m := readWS(t, conn)
		assert.Equal(t, "new_message", m.Type)
		assert.Equal(t, map[string]any{"message_id": "m1", "sender_id": "alice", "content": "hi"}, m.Content)
		assert.Equal(t, []string{"bob"}, g.presence.onlineCalls())
		assert.Equal(t, base+1, gaugeValue(wsConnections))
		assert.Equal(t, []string{"chat.events.bob", "chat.messages.bob"}, g.bus.subjects())

		// Client -> server: send_message is routed to the chat service.
		must.Nil(conn.WriteJSON(Message{Type: "send_message", Content: map[string]string{"recipient_id": "alice", "message": "yo"}}))
		assert.ChannelWillClose(t, "2s", sent, "SendMessage was not called")

		// Disconnect marks the user offline and unregisters it.
		must.Nil(conn.Close())
		assert.Wait(t, "2s", func() bool { return g.currentClient("bob") == nil }, "bob did not unregister")
		assert.Wait(t, "2s", func() bool { return len(g.presence.offlineCalls()) == 1 }, "SetUserOffline was not called")
		assert.Equal(t, []string{"bob"}, g.presence.offlineCalls())
		assert.Wait(t, "2s", func() bool { return gaugeValue(wsConnections) == base })
	})

	t.Run("configures the client", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		srv := startGateway(t, g)

		// --- When ---
		dialWS(t, srv, "bob")
		c := waitClient(t, g, "bob", nil)

		// --- Then ---
		assert.Equal(t, "bob", c.UserID)
		assert.Equal(t, 256, cap(c.Send))
		assert.Equal(t, rate.Every(200*time.Millisecond), c.Limiter.Limit())
		assert.Equal(t, 5, c.Limiter.Burst())
		assert.Len(t, 2, c.Subscriptions)
	})

	t.Run("answers get_online_users", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		g.presence.users = []string{"alice", "bob"}
		srv := startGateway(t, g)
		conn := dialWS(t, srv, "bob")
		waitClient(t, g, "bob", nil)

		// --- When ---
		must.Nil(conn.WriteJSON(Message{Type: "get_online_users"}))

		// --- Then ---
		m := readWS(t, conn)
		assert.Equal(t, "online_users", m.Type)
		assert.Equal(t, []any{"alice", "bob"}, m.Content)
	})

	t.Run("reconnect keeps the new connection", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		srv := startGateway(t, g)

		first := dialWS(t, srv, "bob")
		firstClient := waitClient(t, g, "bob", nil)

		// --- When ---
		second := dialWS(t, srv, "bob")
		waitClient(t, g, "bob", firstClient)

		// --- Then ---
		// The gateway closes the old socket; wait for its read loop to finish.
		must.Nil(first.SetReadDeadline(time.Now().Add(2 * time.Second)))
		for {
			if _, _, err := first.ReadMessage(); err != nil {
				break
			}
		}
		assert.ChannelWillClose(t, "2s", firstClient.done, "old read loop did not exit")

		assert.NotNil(t, g.currentClient("bob"), "old connection teardown unregistered the new connection")
		assert.Len(t, 0, g.presence.offlineCalls(), "user marked offline while still connected")

		data := must.Value(json.Marshal(&chat.Message{MessageId: "m1", Content: "hi"}))
		g.bus.deliver("chat.messages.bob", data)
		assert.Equal(t, "new_message", readWS(t, second).Type)
		// The write pump starts after SetUserOnline, so both calls are done.
		assert.Equal(t, []string{"bob", "bob"}, g.presence.onlineCalls())
	})

	t.Run("disconnect stops goroutines", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		srv := startGateway(t, g)
		srv.Client() // start any lazily created server goroutines up front
		base := runtime.NumGoroutine()

		// --- When ---
		for range 5 {
			conn := dialWS(t, srv, "bob")
			waitClient(t, g, "bob", nil)
			must.Nil(conn.Close())
			assert.Wait(t, "2s", func() bool { return g.currentClient("bob") == nil }, "bob did not unregister")
		}

		// --- Then ---
		// Both pumps must exit once the client disconnects.
		assert.Wait(t, "2s", func() bool { return runtime.NumGoroutine() <= base }, "pump goroutines did not exit")
	})
}
