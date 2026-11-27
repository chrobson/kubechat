package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/check"
	"github.com/ctx42/testing/pkg/mock"
	"github.com/ctx42/testing/pkg/must"
	"github.com/ctx42/testing/pkg/tester"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/nats-io/nats.go"
	dto "github.com/prometheus/client_model/go"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	chat "kubechat/proto/chat"
	presence "kubechat/proto/presence"
	users "kubechat/proto/users"
)

var testSecret = []byte("test-secret")

// --- message bus ---------------------------------------------------------

// fakeBus records published messages and lets tests deliver messages to
// subscribed handlers, like NATS would.
type fakeBus struct {
	mu        sync.Mutex
	published []*nats.Msg
	handlers  map[string][]nats.MsgHandler
	subErr    error // returned by Subscribe when set
}

func newFakeBus() *fakeBus {
	return &fakeBus{handlers: make(map[string][]nats.MsgHandler)}
}

func (b *fakeBus) Publish(subject string, data []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.published = append(b.published, &nats.Msg{Subject: subject, Data: data})
	return nil
}

func (b *fakeBus) Subscribe(subject string, cb nats.MsgHandler) (*nats.Subscription, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subErr != nil {
		return nil, b.subErr
	}
	b.handlers[subject] = append(b.handlers[subject], cb)
	return nil, nil
}

// deliver invokes every handler subscribed to subject.
func (b *fakeBus) deliver(subject string, data []byte) {
	b.mu.Lock()
	hs := append([]nats.MsgHandler(nil), b.handlers[subject]...)
	b.mu.Unlock()
	for _, h := range hs {
		h(&nats.Msg{Subject: subject, Data: data})
	}
}

func (b *fakeBus) messages() []*nats.Msg {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]*nats.Msg(nil), b.published...)
}

// subjects returns the subscribed subjects, sorted.
func (b *fakeBus) subjects() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var subjects []string
	for s := range b.handlers {
		subjects = append(subjects, s)
	}
	slices.Sort(subjects)
	return subjects
}

// --- gRPC clients --------------------------------------------------------

type usersMock struct {
	users.UsersServiceClient
	*mock.Mock
}

func newUsersMock(t tester.T) *usersMock {
	t.Helper()
	return &usersMock{Mock: mock.NewMock(t)}
}

func (m *usersMock) LoginUser(ctx context.Context, in *users.LoginUserRequest, _ ...grpc.CallOption) (*users.LoginUserResponse, error) {
	rets := m.Called(ctx, in)
	resp, _ := rets.Get(0).(*users.LoginUserResponse)
	return resp, rets.Error(1)
}

func (m *usersMock) CreateUser(ctx context.Context, in *users.CreateUserRequest, _ ...grpc.CallOption) (*users.CreateUserResponse, error) {
	rets := m.Called(ctx, in)
	resp, _ := rets.Get(0).(*users.CreateUserResponse)
	return resp, rets.Error(1)
}

func (m *usersMock) GetUser(ctx context.Context, in *users.GetUserRequest, _ ...grpc.CallOption) (*users.GetUserResponse, error) {
	rets := m.Called(ctx, in)
	resp, _ := rets.Get(0).(*users.GetUserResponse)
	return resp, rets.Error(1)
}

type chatMock struct {
	chat.ChatServiceClient
	*mock.Mock
}

func newChatMock(t tester.T) *chatMock {
	t.Helper()
	return &chatMock{Mock: mock.NewMock(t)}
}

func (m *chatMock) SendMessage(ctx context.Context, in *chat.SendMessageRequest, _ ...grpc.CallOption) (*chat.SendMessageResponse, error) {
	rets := m.Called(ctx, in)
	resp, _ := rets.Get(0).(*chat.SendMessageResponse)
	return resp, rets.Error(1)
}

func (m *chatMock) GetMessageHistory(ctx context.Context, in *chat.GetMessageHistoryRequest, _ ...grpc.CallOption) (*chat.GetMessageHistoryResponse, error) {
	rets := m.Called(ctx, in)
	resp, _ := rets.Get(0).(*chat.GetMessageHistoryResponse)
	return resp, rets.Error(1)
}

// protoEq matches a protobuf message equal to want, ignoring the internal
// (unexported) protobuf state.
func protoEq(want proto.Message) *mock.Matcher {
	fn := func(have any) bool {
		return check.Equal(want, have, check.WithSkipUnexported()) == nil
	}
	return mock.NewMatcher(fn, fmt.Sprintf("[protoEq=%T{%v}]", want, want))
}

// fakePresence records presence updates. It is called from the WebSocket
// pumps, so tests poll it rather than set expectations up front.
type fakePresence struct {
	presence.PresenceServiceClient
	mu        sync.Mutex
	online    []string
	offline   []string
	users     []string
	onlineErr error // returned by GetOnlineUsers when set
}

func (f *fakePresence) SetUserOnline(_ context.Context, in *presence.SetUserOnlineRequest, _ ...grpc.CallOption) (*presence.SetUserOnlineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.online = append(f.online, in.GetUserId())
	return &presence.SetUserOnlineResponse{Success: true}, nil
}

func (f *fakePresence) SetUserOffline(_ context.Context, in *presence.SetUserOfflineRequest, _ ...grpc.CallOption) (*presence.SetUserOfflineResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offline = append(f.offline, in.GetUserId())
	return &presence.SetUserOfflineResponse{Success: true}, nil
}

func (f *fakePresence) GetOnlineUsers(_ context.Context, _ *presence.GetOnlineUsersRequest, _ ...grpc.CallOption) (*presence.GetOnlineUsersResponse, error) {
	if f.onlineErr != nil {
		return nil, f.onlineErr
	}
	return &presence.GetOnlineUsersResponse{UserIds: f.users}, nil
}

func (f *fakePresence) onlineCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.online...)
}

func (f *fakePresence) offlineCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.offline...)
}

// --- gateway -------------------------------------------------------------

type testGateway struct {
	*Gateway
	bus      *fakeBus
	users    *usersMock
	chat     *chatMock
	presence *fakePresence
}

func newTestGateway(t *testing.T) *testGateway {
	t.Helper()
	tg := &testGateway{
		bus:      newFakeBus(),
		users:    newUsersMock(t),
		chat:     newChatMock(t),
		presence: &fakePresence{},
	}
	tg.Gateway = &Gateway{
		usersClient:    tg.users,
		chatClient:     tg.chat,
		presenceClient: tg.presence,
		natsConn:       tg.bus,
		clients:        make(map[string]*Client),
		jwtSecret:      testSecret,
	}
	return tg
}

func (g *testGateway) currentClient(userID string) *Client {
	g.clientsMutex.RLock()
	defer g.clientsMutex.RUnlock()
	return g.clients[userID]
}

// registerClient subscribes c and makes it the current client of its user,
// mirroring what handleWebSocket does.
func registerClient(g *testGateway, c *Client) {
	g.subscribeToUserMessages(c.UserID, c)
	g.subscribeToUserEvents(c.UserID, c)
	g.clientsMutex.Lock()
	g.clients[c.UserID] = c
	g.clientsMutex.Unlock()
}

// --- tokens --------------------------------------------------------------

func makeToken(t *testing.T, method jwt.SigningMethod, key any, claims jwt.MapClaims) string {
	t.Helper()
	return must.Value(jwt.NewWithClaims(method, claims).SignedString(key))
}

func validToken(t *testing.T, userID string) string {
	t.Helper()
	return makeToken(t, jwt.SigningMethodHS256, testSecret, jwt.MapClaims{
		"user_id": userID,
		"exp":     time.Now().Add(time.Hour).Unix(),
	})
}

// --- clients -------------------------------------------------------------

func newTestClient(userID string) *Client {
	return &Client{
		UserID:  userID,
		Send:    make(chan []byte, 16),
		Limiter: rate.NewLimiter(rate.Inf, 1),
		done:    make(chan struct{}),
	}
}

// recvMessage returns the next message queued for c.
func recvMessage(t *testing.T, c *Client) Message {
	t.Helper()
	select {
	case data := <-c.Send:
		var m Message
		must.Nil(json.Unmarshal(data, &m))
		return m
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client message")
		return Message{}
	}
}

// recvRaw returns the next payload queued for c, unparsed.
func recvRaw(t *testing.T, c *Client) []byte {
	t.Helper()
	select {
	case data := <-c.Send:
		return data
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client message")
		return nil
	}
}

// assertNoMessage asserts nothing is queued for c. Callers deliver
// synchronously, so there is nothing to wait for.
func assertNoMessage(t *testing.T, c *Client) {
	t.Helper()
	select {
	case data := <-c.Send:
		t.Errorf("unexpected message sent to client: %s", data)
	default:
	}
}

// --- WebSocket -----------------------------------------------------------

func wsURL(srv *httptest.Server, path string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + path
}

// startGateway serves g.handleWebSocket and, at cleanup, waits until every
// connection the test opened has been fully torn down, so no pump of one
// test outlives it.
func startGateway(t *testing.T, g *testGateway) *httptest.Server {
	t.Helper()
	base := gaugeValue(wsConnections)
	srv := httptest.NewServer(http.HandlerFunc(g.handleWebSocket))
	t.Cleanup(func() {
		srv.Close()
		assert.Wait(t, "2s", func() bool { return gaugeValue(wsConnections) == base },
			"WebSocket connections were not torn down")
	})
	return srv
}

func dialWS(t *testing.T, srv *httptest.Server, userID string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv, "/ws?token="+validToken(t, userID)), nil)
	assert.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readWS(t *testing.T, conn *websocket.Conn) Message {
	t.Helper()
	must.Nil(conn.SetReadDeadline(time.Now().Add(2 * time.Second)))
	var m Message
	assert.NoError(t, conn.ReadJSON(&m))
	return m
}

// waitClient waits until userID has a registered client other than prev and
// returns it.
func waitClient(t *testing.T, g *testGateway, userID string, prev *Client) *Client {
	t.Helper()
	var c *Client
	registered := assert.Wait(t, "2s", func() bool {
		c = g.currentClient(userID)
		return c != nil && c != prev
	}, "client %q did not register", userID)
	if !registered {
		t.FailNow()
	}
	return c
}

// wsPair returns both ends of a live WebSocket connection: the gateway side
// and the remote peer.
func wsPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	conns := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
			conns <- conn
		}
	}))
	t.Cleanup(srv.Close)

	peer, _, err := websocket.DefaultDialer.Dial(wsURL(srv, "/"), nil)
	assert.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close() })

	select {
	case conn := <-conns:
		t.Cleanup(func() { _ = conn.Close() })
		return conn, peer
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the server side of the WebSocket")
		return nil, nil
	}
}

// --- logs ----------------------------------------------------------------

// syncBuffer is a buffer that is safe for concurrent use.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog redirects the standard logger to the returned buffer until the
// test ends.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

// --- metrics -------------------------------------------------------------

func gaugeValue(g interface{ Write(*dto.Metric) error }) float64 {
	var m dto.Metric
	must.Nil(g.Write(&m))
	return m.GetGauge().GetValue()
}

func counterValue(c interface{ Write(*dto.Metric) error }) float64 {
	var m dto.Metric
	must.Nil(c.Write(&m))
	return m.GetCounter().GetValue()
}
