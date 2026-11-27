package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/check"
	"github.com/ctx42/testing/pkg/must"
	"github.com/nats-io/nats.go"

	chat "kubechat/proto/chat"
	presence "kubechat/proto/presence"
)

// --- per-user messages ---------------------------------------------------

func Test_Gateway_subscribeToUserMessages(t *testing.T) {
	t.Run("delivered", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c := newTestClient("bob")
		registerClient(g, c)
		data := must.Value(json.Marshal(&chat.Message{MessageId: "m1", SenderId: "alice", RecipientId: "bob", Content: "hi"}))

		// --- When ---
		g.bus.deliver("chat.messages.bob", data)

		// --- Then ---
		want := `{"type":"new_message","content":{"message_id":"m1","sender_id":"alice","recipient_id":"bob","content":"hi"}}`
		assert.JSON(t, want, string(recvRaw(t, c)))
		assertNoMessage(t, c)
	})

	t.Run("subscribes to the user subject", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)

		// --- When ---
		g.subscribeToUserMessages("bob", newTestClient("bob"))

		// --- Then ---
		assert.Equal(t, []string{"chat.messages.bob"}, g.bus.subjects())
	})

	t.Run("stale client ignores messages", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		old := newTestClient("bob")
		registerClient(g, old)
		current := newTestClient("bob")
		registerClient(g, current)
		data := must.Value(json.Marshal(&chat.Message{MessageId: "m1", Content: "hi"}))

		// --- When ---
		g.bus.deliver("chat.messages.bob", data)

		// --- Then ---
		assert.Equal(t, "new_message", recvMessage(t, current).Type)
		assertNoMessage(t, old)
	})

	t.Run("unregistered client ignores messages", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c := newTestClient("bob")
		g.subscribeToUserMessages("bob", c)
		data := must.Value(json.Marshal(&chat.Message{MessageId: "m1"}))

		// --- When ---
		g.bus.deliver("chat.messages.bob", data)

		// --- Then ---
		assertNoMessage(t, c)
	})

	t.Run("invalid payload is dropped", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c := newTestClient("bob")
		registerClient(g, c)

		// --- When ---
		g.bus.deliver("chat.messages.bob", []byte("{"))
		g.bus.deliver("chat.messages.bob", []byte(`{"message_id":1}`))

		// --- Then ---
		assertNoMessage(t, c)
	})

	t.Run("full buffer drops the message", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c := newTestClient("bob")
		c.Send = make(chan []byte, 1)
		c.Send <- []byte("pending")
		registerClient(g, c)
		data := must.Value(json.Marshal(&chat.Message{MessageId: "m1"}))

		// --- When ---
		g.bus.deliver("chat.messages.bob", data)

		// --- Then ---
		assert.Len(t, 1, c.Send)
		assert.Equal(t, "pending", string(<-c.Send))
	})

	t.Run("subscribe error", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		g.bus.subErr = errors.New("nats down")

		// --- When ---
		have := g.subscribeToUserMessages("bob", newTestClient("bob"))

		// --- Then ---
		assert.Nil(t, have)
		assert.Len(t, 0, g.bus.subjects())
	})
}

// --- per-user events -----------------------------------------------------

func Test_Gateway_subscribeToUserEvents_tabular(t *testing.T) {
	tt := []struct {
		testN string

		payload any
		want    string
	}{
		{
			"typing",
			&chat.TypingEvent{SenderId: "alice", RecipientId: "bob", IsTyping: true},
			`{"type":"typing_event","content":{"sender_id":"alice","recipient_id":"bob","is_typing":true}}`,
		},
		{
			"typing stopped",
			&chat.TypingEvent{SenderId: "alice", RecipientId: "bob"},
			`{"type":"typing_event","content":{"sender_id":"alice","recipient_id":"bob"}}`,
		},
		{
			"receipt",
			&chat.ReadReceipt{SenderId: "alice", RecipientId: "bob", MessageId: "m1"},
			`{"type":"read_receipt","content":{"sender_id":"alice","recipient_id":"bob","message_id":"m1"}}`,
		},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			g := newTestGateway(t)
			c := newTestClient("bob")
			registerClient(g, c)

			// --- When ---
			g.bus.deliver("chat.events.bob", must.Value(json.Marshal(tc.payload)))

			// --- Then ---
			assert.JSON(t, tc.want, string(recvRaw(t, c)))
		})
	}
}

func Test_Gateway_subscribeToUserEvents(t *testing.T) {
	t.Run("subscribes to the user subject", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)

		// --- When ---
		g.subscribeToUserEvents("bob", newTestClient("bob"))

		// --- Then ---
		assert.Equal(t, []string{"chat.events.bob"}, g.bus.subjects())
	})

	t.Run("unrecognised event is dropped", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c := newTestClient("bob")
		registerClient(g, c)

		// --- When ---
		g.bus.deliver("chat.events.bob", []byte("not json"))
		g.bus.deliver("chat.events.bob", []byte(`{"message_id":42}`))

		// --- Then ---
		assertNoMessage(t, c)
	})

	t.Run("stale client ignores events", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		old := newTestClient("bob")
		registerClient(g, old)
		current := newTestClient("bob")
		registerClient(g, current)
		data := must.Value(json.Marshal(&chat.TypingEvent{SenderId: "alice", IsTyping: true}))

		// --- When ---
		g.bus.deliver("chat.events.bob", data)

		// --- Then ---
		assert.Equal(t, "typing_event", recvMessage(t, current).Type)
		assertNoMessage(t, old)
	})

	t.Run("unregistered client ignores events", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c := newTestClient("bob")
		g.subscribeToUserEvents("bob", c)
		data := must.Value(json.Marshal(&chat.TypingEvent{SenderId: "alice", IsTyping: true}))

		// --- When ---
		g.bus.deliver("chat.events.bob", data)

		// --- Then ---
		assertNoMessage(t, c)
	})

	t.Run("full buffer drops the event", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		c := newTestClient("bob")
		c.Send = make(chan []byte, 1)
		c.Send <- []byte("pending")
		registerClient(g, c)
		data := must.Value(json.Marshal(&chat.TypingEvent{SenderId: "alice", IsTyping: true}))

		// --- When ---
		g.bus.deliver("chat.events.bob", data)

		// --- Then ---
		assert.Len(t, 1, c.Send)
		assert.Equal(t, "pending", string(<-c.Send))
	})

	t.Run("subscribe error", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		g.bus.subErr = errors.New("nats down")

		// --- When ---
		have := g.subscribeToUserEvents("bob", newTestClient("bob"))

		// --- Then ---
		assert.Nil(t, have)
		assert.Len(t, 0, g.bus.subjects())
	})

	t.Run("typing stopped reaches the recipient", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		alice, bob := newTestClient("alice"), newTestClient("bob")
		registerClient(g, bob)
		g.handleMessage(alice, &Message{Type: "typing_event", Content: map[string]any{"recipient_id": "bob", "is_typing": false}})

		// --- When ---
		for _, m := range g.bus.messages() {
			g.bus.deliver(m.Subject, m.Data)
		}

		// --- Then ---
		m := recvMessage(t, bob)
		assert.Equal(t, "typing_event", m.Type)
		assert.Equal(t, map[string]any{"sender_id": "alice", "recipient_id": "bob"}, m.Content)
	})

	t.Run("read receipt reaches the recipient", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		alice, bob := newTestClient("alice"), newTestClient("bob")
		registerClient(g, bob)
		g.handleMessage(alice, &Message{Type: "read_receipt", Content: map[string]any{"recipient_id": "bob", "message_id": "m1"}})

		// --- When ---
		for _, m := range g.bus.messages() {
			g.bus.deliver(m.Subject, m.Data)
		}

		// --- Then ---
		m := recvMessage(t, bob)
		assert.Equal(t, "read_receipt", m.Type)
		assert.Equal(t, map[string]any{"sender_id": "alice", "recipient_id": "bob", "message_id": "m1"}, m.Content)
	})
}

func Test_decodeUserEvent_tabular(t *testing.T) {
	marshal := func(v any) []byte { return must.Value(json.Marshal(v)) }

	tt := []struct {
		testN string

		data   []byte
		want   Message
		wantOK bool
	}{
		{
			"typing started",
			marshal(&chat.TypingEvent{SenderId: "a", IsTyping: true}),
			Message{Type: "typing_event", Content: &chat.TypingEvent{SenderId: "a", IsTyping: true}},
			true,
		},
		{
			// is_typing=false is dropped by omitempty, so the payload has no is_typing key.
			"typing stopped",
			marshal(&chat.TypingEvent{SenderId: "a", IsTyping: false}),
			Message{Type: "typing_event", Content: &chat.TypingEvent{SenderId: "a"}},
			true,
		},
		{
			"read receipt",
			marshal(&chat.ReadReceipt{SenderId: "a", MessageId: "m1"}),
			Message{Type: "read_receipt", Content: &chat.ReadReceipt{SenderId: "a", MessageId: "m1"}},
			true,
		},
		{
			"read receipt with empty message_id key",
			[]byte(`{"sender_id":"a","message_id":""}`),
			Message{Type: "read_receipt", Content: &chat.ReadReceipt{SenderId: "a"}},
			true,
		},
		{
			"empty object is a typing event",
			[]byte(`{}`),
			Message{Type: "typing_event", Content: &chat.TypingEvent{}},
			true,
		},
		{
			"unknown fields are ignored",
			[]byte(`{"sender_id":"a","is_typing":true,"extra":1}`),
			Message{Type: "typing_event", Content: &chat.TypingEvent{SenderId: "a", IsTyping: true}},
			true,
		},
		{"invalid json", []byte("{"), Message{}, false},
		{"empty payload", []byte(""), Message{}, false},
		{"json array", []byte(`[{"message_id":"m1"}]`), Message{}, false},
		{"json string", []byte(`"typing"`), Message{}, false},
		{"read receipt with non-string message_id", []byte(`{"message_id":42}`), Message{}, false},
		{"typing event with non-bool is_typing", []byte(`{"is_typing":"yes"}`), Message{}, false},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- When ---
			have, ok := decodeUserEvent(tc.data)

			// --- Then ---
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, have, check.WithSkipUnexported())
		})
	}
}

// --- status broadcast ----------------------------------------------------

func Test_Gateway_subscribeToUserStatus(t *testing.T) {
	t.Run("broadcast to every client", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		g.subscribeToUserStatus()
		a, b := newTestClient("alice"), newTestClient("bob")
		registerClient(g, a)
		registerClient(g, b)
		data := must.Value(json.Marshal(&presence.UserStatusEvent{UserId: "carol", Online: true}))

		// --- When ---
		g.bus.deliver("users.status", data)

		// --- Then ---
		for _, c := range []*Client{a, b} {
			want := `{"type":"user_status","content":{"user_id":"carol","online":true}}`
			assert.JSON(t, want, string(recvRaw(t, c)), "client %s", c.UserID)
		}
	})

	t.Run("subscribes to users.status", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)

		// --- When ---
		g.subscribeToUserStatus()

		// --- Then ---
		assert.Equal(t, []string{"users.status"}, g.bus.subjects())
	})

	t.Run("unregistered client receives nothing", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		g.subscribeToUserStatus()
		c := newTestClient("bob")
		data := must.Value(json.Marshal(&presence.UserStatusEvent{UserId: "carol"}))

		// --- When ---
		g.bus.deliver("users.status", data)

		// --- Then ---
		assertNoMessage(t, c)
	})

	t.Run("invalid payload is dropped", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		g.subscribeToUserStatus()
		c := newTestClient("bob")
		registerClient(g, c)

		// --- When ---
		g.bus.deliver("users.status", []byte("{"))
		g.bus.deliver("users.status", []byte(`{"online":"yes"}`))

		// --- Then ---
		assertNoMessage(t, c)
	})

	t.Run("no clients", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		g.subscribeToUserStatus()
		data := must.Value(json.Marshal(&presence.UserStatusEvent{UserId: "carol"}))

		// --- When ---
		fn := func() { g.bus.deliver("users.status", data) }

		// --- Then ---
		assert.NoPanic(t, fn)
	})

	t.Run("full buffer of one client does not starve the others", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		g.subscribeToUserStatus()
		slow := newTestClient("alice")
		slow.Send = make(chan []byte, 1)
		slow.Send <- []byte("pending")
		healthy := newTestClient("bob")
		healthy.Send = make(chan []byte, 32)
		registerClient(g, slow)
		registerClient(g, healthy)
		data := must.Value(json.Marshal(&presence.UserStatusEvent{UserId: "carol", Online: true}))

		// --- When ---
		// Clients are visited in random order; repeating the broadcast makes
		// sure the slow one comes first at least once.
		for range 20 {
			g.bus.deliver("users.status", data)
		}

		// --- Then ---
		assert.Len(t, 20, healthy.Send)
		assert.Len(t, 1, slow.Send)
		assert.Equal(t, "pending", string(<-slow.Send))
	})

	t.Run("slow client does not panic", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		g.subscribeToUserStatus()
		slow := newTestClient("bob")
		slow.Send = make(chan []byte, 1)
		registerClient(g, slow)
		status := must.Value(json.Marshal(&presence.UserStatusEvent{UserId: "carol", Online: true}))
		msg := must.Value(json.Marshal(&chat.Message{MessageId: "m1"}))

		// --- When ---
		// The buffer holds one message; everything after that must be dropped
		// rather than closing the channel (which would panic on the next send).
		fn := func() {
			for range 3 {
				g.bus.deliver("users.status", status)
				g.bus.deliver("chat.messages.bob", msg)
			}
		}

		// --- Then ---
		assert.NoPanic(t, fn)
		assert.Len(t, 1, slow.Send)
		assert.Same(t, slow, g.currentClient("bob"), "slow client should stay registered until its connection closes")
	})
}

// --- real NATS connection ------------------------------------------------

// natsServer speaks just enough of the NATS client protocol for a real
// *nats.Conn to connect, subscribe, unsubscribe, publish and receive
// messages. It records every SUB, UNSUB and PUB it receives.
type natsServer struct {
	ln net.Listener

	mu    sync.Mutex
	conns []net.Conn
	lines []string    // SUB and UNSUB lines, in arrival order
	pubs  []*nats.Msg // published messages
	wmu   sync.Mutex  // serialises writes to the connections
}

func startNATSServer(t *testing.T) *natsServer {
	t.Helper()
	s := &natsServer{ln: must.Value(net.Listen("tcp", "127.0.0.1:0"))}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.serve()
	}()
	t.Cleanup(func() {
		_ = s.ln.Close()
		s.mu.Lock()
		for _, c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
		<-done
	})
	return s
}

// connect returns a gateway-ready NATS connection to the server.
func (s *natsServer) connect(t *testing.T) *nats.Conn {
	t.Helper()
	nc := must.Value(nats.Connect("nats://"+s.ln.Addr().String(), nats.NoReconnect()))
	t.Cleanup(nc.Close)
	return nc
}

func (s *natsServer) serve() {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns = append(s.conns, c)
		s.mu.Unlock()
		wg.Go(func() { s.handle(c) })
	}
}

func (s *natsServer) write(c net.Conn, format string, args ...any) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, _ = fmt.Fprintf(c, format, args...)
}

func (s *natsServer) handle(c net.Conn) {
	s.write(c, "INFO {\"server_id\":\"test\",\"version\":\"2.10.0\",\"proto\":1,\"headers\":true,\"max_payload\":1048576}\r\n")
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "PING":
			s.write(c, "PONG\r\n")
		case "SUB", "UNSUB":
			s.mu.Lock()
			s.lines = append(s.lines, strings.Join(fields, " "))
			s.mu.Unlock()
		case "PUB": // PUB <subject> [reply-to] <size>
			size, err := strconv.Atoi(fields[len(fields)-1])
			if err != nil {
				return
			}
			payload := make([]byte, size+2) // trailing CRLF
			if _, err := io.ReadFull(r, payload); err != nil {
				return
			}
			s.mu.Lock()
			s.pubs = append(s.pubs, &nats.Msg{Subject: fields[1], Data: payload[:size]})
			s.mu.Unlock()
		}
	}
}

func (s *natsServer) hasLine(line string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.lines, line)
}

func (s *natsServer) published() []*nats.Msg {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*nats.Msg(nil), s.pubs...)
}

// waitSubs waits for n subscriptions to subject and returns their sids in
// subscription order.
func (s *natsServer) waitSubs(t *testing.T, subject string, n int) []string {
	t.Helper()
	var sids []string
	found := assert.Wait(t, "2s", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		sids = sids[:0]
		for _, l := range s.lines {
			if f := strings.Fields(l); f[0] == "SUB" && f[1] == subject {
				sids = append(sids, f[len(f)-1])
			}
		}
		return len(sids) >= n
	}, "expected %d subscriptions to %s", n, subject)
	if !found {
		t.FailNow()
	}
	return sids
}

// deliver sends a message to every connected client for subscription sid.
func (s *natsServer) deliver(subject, sid string, data []byte) {
	s.mu.Lock()
	conns := append([]net.Conn(nil), s.conns...)
	s.mu.Unlock()
	for _, c := range conns {
		s.write(c, "MSG %s %s %d\r\n%s\r\n", subject, sid, len(data), data)
	}
}

func Test_Gateway_natsConn(t *testing.T) {
	t.Run("subscriptions follow the WebSocket session", func(t *testing.T) {
		// --- Given ---
		ns := startNATSServer(t)
		g := newTestGateway(t)
		g.natsConn = ns.connect(t)
		srv := startGateway(t, g)

		// --- When ---
		conn := dialWS(t, srv, "bob")
		waitClient(t, g, "bob", nil)
		msgSid := ns.waitSubs(t, "chat.messages.bob", 1)[0]
		eventSid := ns.waitSubs(t, "chat.events.bob", 1)[0]

		// --- Then ---
		data := must.Value(json.Marshal(&chat.Message{MessageId: "m1", Content: "hi"}))
		ns.deliver("chat.messages.bob", msgSid, data)
		assert.Equal(t, "new_message", readWS(t, conn).Type)

		event := must.Value(json.Marshal(&chat.ReadReceipt{SenderId: "alice", MessageId: "m1"}))
		ns.deliver("chat.events.bob", eventSid, event)
		assert.Equal(t, "read_receipt", readWS(t, conn).Type)

		must.Nil(conn.Close())
		assert.Wait(t, "2s", func() bool {
			return ns.hasLine("UNSUB "+msgSid) && ns.hasLine("UNSUB "+eventSid)
		}, "subscriptions were not removed on disconnect")
	})

	t.Run("replacing a connection unsubscribes only the old one", func(t *testing.T) {
		// --- Given ---
		ns := startNATSServer(t)
		g := newTestGateway(t)
		g.natsConn = ns.connect(t)
		srv := startGateway(t, g)

		dialWS(t, srv, "bob")
		first := waitClient(t, g, "bob", nil)
		oldMsgSid := ns.waitSubs(t, "chat.messages.bob", 1)[0]
		oldEventSid := ns.waitSubs(t, "chat.events.bob", 1)[0]

		// --- When ---
		conn := dialWS(t, srv, "bob")
		second := waitClient(t, g, "bob", first)

		// --- Then ---
		assert.ChannelWillClose(t, "2s", first.done)
		assert.Wait(t, "2s", func() bool {
			return ns.hasLine("UNSUB "+oldMsgSid) && ns.hasLine("UNSUB "+oldEventSid)
		}, "old subscriptions were not removed")
		for _, sub := range first.Subscriptions {
			assert.False(t, sub.IsValid(), "old subscription to %s still valid", sub.Subject)
		}
		for _, sub := range second.Subscriptions {
			assert.True(t, sub.IsValid(), "new subscription to %s was removed", sub.Subject)
		}

		newMsgSid := ns.waitSubs(t, "chat.messages.bob", 2)[1]
		assert.False(t, ns.hasLine("UNSUB "+newMsgSid))
		data := must.Value(json.Marshal(&chat.Message{MessageId: "m2"}))
		ns.deliver("chat.messages.bob", newMsgSid, data)
		assert.Equal(t, "new_message", readWS(t, conn).Type)
		assert.Len(t, 0, g.presence.offlineCalls())
	})

	t.Run("replacing a connection cleans up the old one right away", func(t *testing.T) {
		// --- Given ---
		ns := startNATSServer(t)
		g := newTestGateway(t)
		g.natsConn = ns.connect(t)
		srv := startGateway(t, g)

		// The old client has no read loop running, so nothing but the new
		// connection can clean it up.
		old, _ := pumpClient(t, g, "bob")
		old.Subscriptions = []*nats.Subscription{
			g.subscribeToUserMessages("bob", old),
			g.subscribeToUserEvents("bob", old),
			nil, // a subscription that failed
		}

		// --- When ---
		dialWS(t, srv, "bob")
		current := waitClient(t, g, "bob", old)

		// --- Then ---
		for _, sub := range old.Subscriptions[:2] {
			assert.False(t, sub.IsValid(), "old subscription to %s still valid", sub.Subject)
		}
		for _, sub := range current.Subscriptions {
			assert.True(t, sub.IsValid(), "new subscription to %s was removed", sub.Subject)
		}
		// Setting a deadline fails only once the connection is closed.
		assert.Error(t, old.Conn.NetConn().SetReadDeadline(time.Now()), "old connection was not closed")
		assert.Len(t, 0, g.presence.offlineCalls())
	})

	t.Run("subscriptions are returned to the client", func(t *testing.T) {
		// --- Given ---
		ns := startNATSServer(t)
		g := newTestGateway(t)
		g.natsConn = ns.connect(t)
		c := newTestClient("bob")

		// --- When ---
		msgSub := g.subscribeToUserMessages("bob", c)
		eventSub := g.subscribeToUserEvents("bob", c)

		// --- Then ---
		assert.NotNil(t, msgSub)
		assert.NotNil(t, eventSub)
		assert.Equal(t, "chat.messages.bob", msgSub.Subject)
		assert.Equal(t, "chat.events.bob", eventSub.Subject)
		assert.True(t, msgSub.IsValid())
		assert.True(t, eventSub.IsValid())
	})

	t.Run("events are published on the recipient subject", func(t *testing.T) {
		// --- Given ---
		ns := startNATSServer(t)
		g := newTestGateway(t)
		g.natsConn = ns.connect(t)

		// --- When ---
		g.handleMessage(newTestClient("alice"), &Message{
			Type: "typing_event", Content: map[string]any{"recipient_id": "bob", "is_typing": true},
		})

		// --- Then ---
		var pubs []*nats.Msg
		if assert.Wait(t, "2s", func() bool { pubs = ns.published(); return len(pubs) == 1 }) {
			assert.Equal(t, "chat.events.bob", pubs[0].Subject)
			assert.JSON(t, `{"sender_id":"alice","recipient_id":"bob","is_typing":true}`, string(pubs[0].Data))
		}
	})

	t.Run("status updates are broadcast", func(t *testing.T) {
		// --- Given ---
		ns := startNATSServer(t)
		g := newTestGateway(t)
		g.natsConn = ns.connect(t)
		g.subscribeToUserStatus()
		sid := ns.waitSubs(t, "users.status", 1)[0]
		c := newTestClient("bob")
		registerClient(g, c)

		// --- When ---
		ns.deliver("users.status", sid, must.Value(json.Marshal(&presence.UserStatusEvent{UserId: "carol", Online: true})))

		// --- Then ---
		assert.JSON(t, `{"type":"user_status","content":{"user_id":"carol","online":true}}`, string(recvRaw(t, c)))
	})
}
