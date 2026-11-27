package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/check"
	"github.com/ctx42/testing/pkg/mock"
	"github.com/ctx42/testing/pkg/must"
	"github.com/ctx42/testing/pkg/tester"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	chat "kubechat/proto/chat"
	messagestore "kubechat/proto/messagestore"
)

const (
	recipientSubject = "chat.messages.bob"
	senderSubject    = "chat.messages.alice"
)

// publishedMsg is a message captured by [recordingPublisher].
type publishedMsg struct {
	subject string
	data    []byte
}

// recordingPublisher is a [publisher] which records every publish attempt and
// fails for the subjects listed in failOn.
type recordingPublisher struct {
	published []publishedMsg
	attempts  []string
	failOn    map[string]error
}

func (p *recordingPublisher) Publish(subject string, data []byte) error {
	p.attempts = append(p.attempts, subject)
	if err := p.failOn[subject]; err != nil {
		return err
	}
	p.published = append(p.published, publishedMsg{subject, data})
	return nil
}

// subjects returns the subjects of all successfully published messages.
func (p *recordingPublisher) subjects() []string {
	var ret []string
	for _, msg := range p.published {
		ret = append(ret, msg.subject)
	}
	return ret
}

var _ publisher = (*recordingPublisher)(nil)

// storeMock is a mock of [messagestore.MessageStoreServiceClient]. Methods
// which are not used by the chat service are left unimplemented.
type storeMock struct {
	messagestore.MessageStoreServiceClient
	*mock.Mock
}

func newStoreMock(t tester.T) *storeMock {
	t.Helper()
	return &storeMock{Mock: mock.NewMock(t)}
}

func (m *storeMock) StoreMessage(
	ctx context.Context,
	in *messagestore.StoreMessageRequest,
	_ ...grpc.CallOption,
) (*messagestore.StoreMessageResponse, error) {
	rets := m.Called(ctx, in)
	var resp *messagestore.StoreMessageResponse
	if v := rets.Get(0); v != nil {
		resp = v.(*messagestore.StoreMessageResponse)
	}
	return resp, rets.Error(1)
}

func (m *storeMock) GetMessageHistory(
	ctx context.Context,
	in *messagestore.GetMessageHistoryRequest,
	_ ...grpc.CallOption,
) (*messagestore.GetMessageHistoryResponse, error) {
	rets := m.Called(ctx, in)
	var resp *messagestore.GetMessageHistoryResponse
	if v := rets.Get(0); v != nil {
		resp = v.(*messagestore.GetMessageHistoryResponse)
	}
	return resp, rets.Error(1)
}

var _ messagestore.MessageStoreServiceClient = (*storeMock)(nil)

// storeCapture holds the arguments of the last StoreMessage call.
type storeCapture struct {
	ctx context.Context
	req *messagestore.StoreMessageRequest
}

// expectStore sets up one successful StoreMessage call and captures its
// arguments.
func expectStore(m *storeMock) *storeCapture {
	capt := &storeCapture{}
	m.On("StoreMessage", mock.AnyCtx, mock.Any).
		Return(&messagestore.StoreMessageResponse{Success: true}, nil).
		Once().
		Alter(func(args mock.Arguments) {
			capt.ctx = args.Get(0).(context.Context)
			capt.req = args.Get(1).(*messagestore.StoreMessageRequest)
		})
	return capt
}

// captureLog redirects the standard logger to the returned buffer.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

// jsonStr returns s encoded as a JSON string literal.
func jsonStr(s string) string { return string(must.Value(json.Marshal(s))) }

// wantMessageJSON returns the JSON the chat service publishes to NATS.
func wantMessageJSON(id, sender, recipient, content string, ts *timestamppb.Timestamp) string {
	tsJSON := fmt.Sprintf(`"seconds":%d`, ts.GetSeconds())
	if ts.GetNanos() != 0 {
		tsJSON += fmt.Sprintf(`,"nanos":%d`, ts.GetNanos())
	}
	return fmt.Sprintf(
		`{"message_id":%s,"sender_id":%s,"recipient_id":%s,"content":%s,"timestamp":{%s}}`,
		jsonStr(id), jsonStr(sender), jsonStr(recipient), jsonStr(content), tsJSON,
	)
}

// publishSampleCount returns the number of observations recorded by the
// publishLatency histogram so far.
func publishSampleCount(t *testing.T) uint64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(publishLatency)
	fams := must.Value(reg.Gather())
	assert.Len(t, 1, fams)
	assert.Equal(t, "chat_nats_publish_seconds", fams[0].GetName())
	return fams[0].GetMetric()[0].GetHistogram().GetSampleCount()
}

func Test_server_SendMessage(t *testing.T) {
	t.Run("publishes to recipient then sender and stores", func(t *testing.T) {
		// --- Given ---
		pub := &recordingPublisher{}
		store := newStoreMock(t)
		capt := expectStore(store)
		s := &server{natsConn: pub, messageStoreConn: store}
		req := &chat.SendMessageRequest{
			SenderId:    "alice",
			RecipientId: "bob",
			Message:     "hi",
		}

		// --- When ---
		resp, err := s.SendMessage(context.Background(), req)

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, resp.Success)
		assert.NotEmpty(t, resp.MessageId)
		assert.Equal(t, "", resp.Error)

		assert.Equal(t, []string{recipientSubject, senderSubject}, pub.subjects())
		assert.Len(t, 2, pub.published)
		for i, msg := range pub.published {
			var have chat.Message
			assert.NoError(t, json.Unmarshal(msg.data, &have))
			assert.Equal(t, resp.MessageId, have.MessageId, "publish %d", i)
			assert.Equal(t, "alice", have.SenderId, "publish %d", i)
			assert.Equal(t, "bob", have.RecipientId, "publish %d", i)
			assert.Equal(t, "hi", have.Content, "publish %d", i)
			assert.NotNil(t, have.Timestamp, "publish %d", i)
		}

		assert.Equal(t, resp.MessageId, capt.req.MessageId)
		assert.Equal(t, "hi", capt.req.Content)
	})

	t.Run("published payload JSON", func(t *testing.T) {
		// --- Given ---
		pub := &recordingPublisher{}
		store := newStoreMock(t)
		capt := expectStore(store)
		s := &server{natsConn: pub, messageStoreConn: store}
		req := &chat.SendMessageRequest{
			SenderId:    "alice",
			RecipientId: "bob",
			Message:     "hi",
		}

		// --- When ---
		resp, err := s.SendMessage(context.Background(), req)

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 2, pub.published)
		want := wantMessageJSON(resp.MessageId, "alice", "bob", "hi", capt.req.Timestamp)
		assert.JSON(t, want, pub.published[0].data)
		assert.JSON(t, want, pub.published[1].data)
		assert.Equal(t, pub.published[0].data, pub.published[1].data)
	})

	t.Run("stored request carries all fields", func(t *testing.T) {
		// --- Given ---
		pub := &recordingPublisher{}
		store := newStoreMock(t)
		capt := expectStore(store)
		s := &server{natsConn: pub, messageStoreConn: store}
		req := &chat.SendMessageRequest{
			SenderId:    "alice",
			RecipientId: "bob",
			Message:     "hi",
		}

		// --- When ---
		resp, err := s.SendMessage(context.Background(), req)

		// --- Then ---
		assert.NoError(t, err)
		want := &messagestore.StoreMessageRequest{
			MessageId:   resp.MessageId,
			SenderId:    "alice",
			RecipientId: "bob",
			Content:     "hi",
			Timestamp:   capt.req.Timestamp,
		}
		assert.Equal(t, want, capt.req, check.WithSkipUnexported())
		assert.NotNil(t, capt.req.Timestamp)
		assert.Recent(t, capt.req.Timestamp.AsTime())
	})

	t.Run("stored and published timestamps match", func(t *testing.T) {
		// --- Given ---
		pub := &recordingPublisher{}
		store := newStoreMock(t)
		capt := expectStore(store)
		s := &server{natsConn: pub, messageStoreConn: store}

		// --- When ---
		_, err := s.SendMessage(context.Background(), &chat.SendMessageRequest{
			SenderId: "alice", RecipientId: "bob", Message: "hi",
		})

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 2, pub.published)
		var have chat.Message
		assert.NoError(t, json.Unmarshal(pub.published[0].data, &have))
		assert.Time(t, capt.req.Timestamp.AsTime(), have.Timestamp.AsTime())
	})

	t.Run("store receives context with five second timeout", func(t *testing.T) {
		// --- Given ---
		store := newStoreMock(t)
		capt := expectStore(store)
		s := &server{natsConn: &recordingPublisher{}, messageStoreConn: store}

		// --- When ---
		_, err := s.SendMessage(context.Background(), &chat.SendMessageRequest{
			SenderId: "alice", RecipientId: "bob", Message: "hi",
		})

		// --- Then ---
		assert.NoError(t, err)
		deadline, ok := capt.ctx.Deadline()
		assert.True(t, ok)
		assert.Within(t, time.Now().Add(5*time.Second), "1s", deadline)
	})

	t.Run("shorter parent deadline is kept", func(t *testing.T) {
		// --- Given ---
		store := newStoreMock(t)
		capt := expectStore(store)
		s := &server{natsConn: &recordingPublisher{}, messageStoreConn: store}
		parent, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		parentDeadline, _ := parent.Deadline()

		// --- When ---
		_, err := s.SendMessage(parent, &chat.SendMessageRequest{
			SenderId: "alice", RecipientId: "bob", Message: "hi",
		})

		// --- Then ---
		assert.NoError(t, err)
		deadline, ok := capt.ctx.Deadline()
		assert.True(t, ok)
		assert.Time(t, parentDeadline, deadline)
	})

	t.Run("context values reach the store", func(t *testing.T) {
		// --- Given ---
		type ctxKey struct{}
		store := newStoreMock(t)
		capt := expectStore(store)
		s := &server{natsConn: &recordingPublisher{}, messageStoreConn: store}
		ctx := context.WithValue(context.Background(), ctxKey{}, "trace-1")

		// --- When ---
		_, err := s.SendMessage(ctx, &chat.SendMessageRequest{
			SenderId: "alice", RecipientId: "bob", Message: "hi",
		})

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "trace-1", capt.ctx.Value(ctxKey{}))
	})

	t.Run("each call gets a new message ID", func(t *testing.T) {
		// --- Given ---
		s := &server{natsConn: &recordingPublisher{}}
		req := &chat.SendMessageRequest{SenderId: "alice", RecipientId: "bob", Message: "hi"}

		// --- When ---
		resp0, err0 := s.SendMessage(context.Background(), req)
		resp1, err1 := s.SendMessage(context.Background(), req)

		// --- Then ---
		assert.NoError(t, err0)
		assert.NoError(t, err1)
		assert.NotEqual(t, resp0.MessageId, resp1.MessageId)
		assert.Regexp(t, `^[0-9a-f]{32}$`, resp0.MessageId)
		assert.Regexp(t, `^[0-9a-f]{32}$`, resp1.MessageId)
	})
}

func Test_server_SendMessage_failures_tabular(t *testing.T) {
	boom := errors.New("boom")

	const (
		storeOK = iota
		storeFails
		storeNil
	)

	tests := []struct {
		name          string
		recipientFail bool
		senderFail    bool
		store         int
		wantErr       bool
		wantAttempts  []string
		wantPublished []string
		wantStored    bool
		wantLog       []string
	}{
		{
			name:          "all succeed",
			wantAttempts:  []string{recipientSubject, senderSubject},
			wantPublished: []string{recipientSubject, senderSubject},
			wantStored:    true,
		},
		{
			name:          "store failure is not fatal",
			store:         storeFails,
			wantAttempts:  []string{recipientSubject, senderSubject},
			wantPublished: []string{recipientSubject, senderSubject},
			wantStored:    true,
			wantLog:       []string{"Failed to store message: boom"},
		},
		{
			name:          "no message store configured",
			store:         storeNil,
			wantAttempts:  []string{recipientSubject, senderSubject},
			wantPublished: []string{recipientSubject, senderSubject},
		},
		{
			name:          "sender echo fails is not fatal",
			senderFail:    true,
			wantAttempts:  []string{recipientSubject, senderSubject},
			wantPublished: []string{recipientSubject},
			wantStored:    true,
			wantLog:       []string{"Failed to publish message to sender: boom"},
		},
		{
			name:          "sender echo and store fail",
			senderFail:    true,
			store:         storeFails,
			wantAttempts:  []string{recipientSubject, senderSubject},
			wantPublished: []string{recipientSubject},
			wantStored:    true,
			wantLog: []string{
				"Failed to publish message to sender: boom",
				"Failed to store message: boom",
			},
		},
		{
			name:          "sender echo fails and no store",
			senderFail:    true,
			store:         storeNil,
			wantAttempts:  []string{recipientSubject, senderSubject},
			wantPublished: []string{recipientSubject},
			wantLog:       []string{"Failed to publish message to sender: boom"},
		},
		{
			name:          "recipient publish fails",
			recipientFail: true,
			wantErr:       true,
			wantAttempts:  []string{recipientSubject},
		},
		{
			name:          "recipient publish fails and store fails",
			recipientFail: true,
			store:         storeFails,
			wantErr:       true,
			wantAttempts:  []string{recipientSubject},
		},
		{
			name:          "recipient publish fails and no store",
			recipientFail: true,
			store:         storeNil,
			wantErr:       true,
			wantAttempts:  []string{recipientSubject},
		},
		{
			name:          "recipient and sender publish fail",
			recipientFail: true,
			senderFail:    true,
			wantErr:       true,
			wantAttempts:  []string{recipientSubject},
		},
		{
			name:          "recipient and sender publish fail and store fails",
			recipientFail: true,
			senderFail:    true,
			store:         storeFails,
			wantErr:       true,
			wantAttempts:  []string{recipientSubject},
		},
		{
			name:          "recipient and sender publish fail and no store",
			recipientFail: true,
			senderFail:    true,
			store:         storeNil,
			wantErr:       true,
			wantAttempts:  []string{recipientSubject},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// --- Given ---
			logs := captureLog(t)
			failOn := map[string]error{}
			if tc.recipientFail {
				failOn[recipientSubject] = boom
			}
			if tc.senderFail {
				failOn[senderSubject] = boom
			}
			pub := &recordingPublisher{failOn: failOn}
			s := &server{natsConn: pub}
			store := newStoreMock(t)
			if tc.store != storeNil {
				s.messageStoreConn = store
			}
			if tc.wantStored {
				var storeErr error
				if tc.store == storeFails {
					storeErr = boom
				}
				store.On("StoreMessage", mock.AnyCtx, mock.Any).
					Return(nil, storeErr).Once()
			}
			before := publishSampleCount(t)

			// --- When ---
			resp, err := s.SendMessage(context.Background(), &chat.SendMessageRequest{
				SenderId: "alice", RecipientId: "bob", Message: "hi",
			})

			// --- Then ---
			assert.Equal(t, tc.wantAttempts, pub.attempts)
			assert.Equal(t, tc.wantPublished, pub.subjects())
			assert.True(t, store.AssertCallCount("StoreMessage", btoi(tc.wantStored)))
			for _, want := range tc.wantLog {
				assert.Contain(t, want, logs.String())
			}
			if len(tc.wantLog) == 0 {
				assert.Equal(t, "", logs.String())
			}

			wantSamples := before + 1
			if tc.recipientFail {
				wantSamples = before
			}
			assert.Equal(t, wantSamples, publishSampleCount(t))

			if tc.wantErr {
				assert.ErrorIs(t, boom, err)
				if assert.NotNil(t, resp) {
					assert.False(t, resp.Success)
					assert.Equal(t, "", resp.MessageId)
					assert.Equal(t, "Failed to publish message to recipient", resp.Error)
				}
				return
			}
			assert.NoError(t, err)
			assert.True(t, resp.Success)
			assert.NotEmpty(t, resp.MessageId)
			assert.Equal(t, "", resp.Error)
		})
	}
}

func Test_server_SendMessage_content_tabular(t *testing.T) {
	tests := []struct {
		testN string

		sender    string
		recipient string
		content   string
	}{
		{"plain ASCII", "alice", "bob", "hi"},
		{"empty content", "alice", "bob", ""},
		{"single character", "alice", "bob", "x"},
		{"unicode and emoji", "alice", "bob", "zażółć gęślą jaźń \U0001F600"},
		{"JSON special characters", "alice", "bob", `"quoted" \ back <b>&</b>`},
		{"newlines and tabs", "alice", "bob", "line1\nline2\r\n\tindented"},
		{"leading and trailing spaces", "alice", "bob", "  padded  "},
		{"large content", "alice", "bob", strings.Repeat("x", 1<<20)},
		{"IDs with dashes and digits", "user-1", "user-2", "hi"},
		{"unicode IDs", "ala", "żółw", "hi"},
	}

	for _, tc := range tests {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			pub := &recordingPublisher{}
			store := newStoreMock(t)
			capt := expectStore(store)
			s := &server{natsConn: pub, messageStoreConn: store}
			req := &chat.SendMessageRequest{
				SenderId:    tc.sender,
				RecipientId: tc.recipient,
				Message:     tc.content,
			}

			// --- When ---
			resp, err := s.SendMessage(context.Background(), req)

			// --- Then ---
			assert.NoError(t, err)
			assert.True(t, resp.Success)
			wantSubjects := []string{
				"chat.messages." + tc.recipient,
				"chat.messages." + tc.sender,
			}
			assert.Equal(t, wantSubjects, pub.subjects())
			if assert.Len(t, 2, pub.published) {
				if tc.content == "" {
					// Empty strings are dropped by omitempty, so decode instead.
					for _, msg := range pub.published {
						var have chat.Message
						assert.NoError(t, json.Unmarshal(msg.data, &have))
						assert.Equal(t, resp.MessageId, have.MessageId)
						assert.Equal(t, "", have.Content)
					}
				} else {
					want := wantMessageJSON(
						resp.MessageId, tc.sender, tc.recipient, tc.content, capt.req.Timestamp,
					)
					assert.JSON(t, want, pub.published[0].data)
					assert.JSON(t, want, pub.published[1].data)
				}
			}
			assert.Equal(t, tc.content, capt.req.Content)
			assert.Equal(t, tc.sender, capt.req.SenderId)
			assert.Equal(t, tc.recipient, capt.req.RecipientId)
		})
	}
}

func Test_server_SendMessage_publishLatency(t *testing.T) {
	// --- Given ---
	s := &server{natsConn: &recordingPublisher{}}
	before := publishSampleCount(t)

	// --- When ---
	for range 3 {
		_, err := s.SendMessage(context.Background(), &chat.SendMessageRequest{
			SenderId: "alice", RecipientId: "bob", Message: "hi",
		})
		assert.NoError(t, err)
	}

	// --- Then ---
	assert.Equal(t, before+3, publishSampleCount(t))
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func Test_server_GetMessageHistory(t *testing.T) {
	t.Run("maps messages and forwards pagination", func(t *testing.T) {
		// --- Given ---
		ts := timestamppb.New(time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC))
		stored := []*messagestore.StoredMessage{
			{MessageId: "m2", SenderId: "bob", RecipientId: "alice", Content: "yo", Timestamp: ts},
			{MessageId: "m1", SenderId: "alice", RecipientId: "bob", Content: "hi", Timestamp: ts},
		}
		cursor := timestamppb.New(time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC))

		var gotReq *messagestore.GetMessageHistoryRequest
		store := newStoreMock(t)
		store.On("GetMessageHistory", mock.AnyCtx, mock.Any).
			Return(&messagestore.GetMessageHistoryResponse{Messages: stored}, nil).
			Once().
			Alter(func(args mock.Arguments) {
				gotReq = args.Get(1).(*messagestore.GetMessageHistoryRequest)
			})
		s := &server{messageStoreConn: store}

		// --- When ---
		resp, err := s.GetMessageHistory(context.Background(), &chat.GetMessageHistoryRequest{
			UserId1:       "alice",
			UserId2:       "bob",
			Limit:         20,
			Offset:        5,
			LastMessageId: "m3",
			LastTimestamp: cursor,
		})

		// --- Then ---
		assert.NoError(t, err)

		assert.Equal(t, "alice", gotReq.UserId1)
		assert.Equal(t, "bob", gotReq.UserId2)
		assert.Equal(t, int32(20), gotReq.Limit)
		assert.Equal(t, int32(5), gotReq.Offset)
		assert.Equal(t, "m3", gotReq.LastMessageId)
		assert.Time(t, cursor.AsTime(), gotReq.LastTimestamp.AsTime())

		if assert.Len(t, 2, resp.Messages) {
			m := resp.Messages[0]
			assert.Equal(t, "m2", m.MessageId)
			assert.Equal(t, "bob", m.SenderId)
			assert.Equal(t, "alice", m.RecipientId)
			assert.Equal(t, "yo", m.Content)
			assert.Same(t, ts, m.Timestamp)

			m = resp.Messages[1]
			assert.Equal(t, "m1", m.MessageId)
			assert.Equal(t, "alice", m.SenderId)
			assert.Equal(t, "bob", m.RecipientId)
			assert.Equal(t, "hi", m.Content)
			assert.Same(t, ts, m.Timestamp)
		}
	})

	t.Run("response messages equal stored messages", func(t *testing.T) {
		// --- Given ---
		ts0 := timestamppb.New(time.Date(2024, 1, 2, 3, 4, 5, 6, time.UTC))
		ts1 := timestamppb.New(time.Date(2023, 12, 31, 23, 59, 59, 0, time.UTC))
		store := newStoreMock(t)
		store.On("GetMessageHistory", mock.AnyCtx, mock.Any).
			Return(&messagestore.GetMessageHistoryResponse{
				Messages: []*messagestore.StoredMessage{
					{MessageId: "m2", SenderId: "bob", RecipientId: "alice", Content: "yo", Timestamp: ts0},
					{MessageId: "m1", SenderId: "alice", RecipientId: "bob", Content: "hi", Timestamp: ts1},
				},
			}, nil).Once()
		s := &server{messageStoreConn: store}

		// --- When ---
		resp, err := s.GetMessageHistory(context.Background(), &chat.GetMessageHistoryRequest{})

		// --- Then ---
		assert.NoError(t, err)
		want := &chat.GetMessageHistoryResponse{Messages: []*chat.Message{
			{MessageId: "m2", SenderId: "bob", RecipientId: "alice", Content: "yo", Timestamp: ts0},
			{MessageId: "m1", SenderId: "alice", RecipientId: "bob", Content: "hi", Timestamp: ts1},
		}}
		assert.Equal(t, want, resp, check.WithSkipUnexported())
	})

	t.Run("message without timestamp", func(t *testing.T) {
		// --- Given ---
		store := newStoreMock(t)
		store.On("GetMessageHistory", mock.AnyCtx, mock.Any).
			Return(&messagestore.GetMessageHistoryResponse{
				Messages: []*messagestore.StoredMessage{{MessageId: "m1", Content: "hi"}},
			}, nil).Once()
		s := &server{messageStoreConn: store}

		// --- When ---
		resp, err := s.GetMessageHistory(context.Background(), &chat.GetMessageHistoryRequest{})

		// --- Then ---
		assert.NoError(t, err)
		if assert.Len(t, 1, resp.Messages) {
			assert.Equal(t, "m1", resp.Messages[0].MessageId)
			assert.Nil(t, resp.Messages[0].Timestamp)
		}
	})

	t.Run("context values reach the store", func(t *testing.T) {
		// --- Given ---
		type ctxKey struct{}
		var gotCtx context.Context
		store := newStoreMock(t)
		store.On("GetMessageHistory", mock.AnyCtx, mock.Any).
			Return(&messagestore.GetMessageHistoryResponse{}, nil).
			Once().
			Alter(func(args mock.Arguments) { gotCtx = args.Get(0).(context.Context) })
		s := &server{messageStoreConn: store}
		ctx := context.WithValue(context.Background(), ctxKey{}, "trace-1")

		// --- When ---
		_, err := s.GetMessageHistory(ctx, &chat.GetMessageHistoryRequest{})

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "trace-1", gotCtx.Value(ctxKey{}))
	})
}

func Test_server_GetMessageHistory_request_tabular(t *testing.T) {
	cursor := timestamppb.New(time.Date(2024, 1, 3, 4, 5, 6, 7, time.UTC))

	tests := []struct {
		testN string

		req  *chat.GetMessageHistoryRequest
		want *messagestore.GetMessageHistoryRequest
	}{
		{
			"empty request",
			&chat.GetMessageHistoryRequest{},
			&messagestore.GetMessageHistoryRequest{},
		},
		{
			"users only",
			&chat.GetMessageHistoryRequest{UserId1: "a", UserId2: "b"},
			&messagestore.GetMessageHistoryRequest{UserId1: "a", UserId2: "b"},
		},
		{
			"limit and offset",
			&chat.GetMessageHistoryRequest{UserId1: "a", UserId2: "b", Limit: 50, Offset: 100},
			&messagestore.GetMessageHistoryRequest{UserId1: "a", UserId2: "b", Limit: 50, Offset: 100},
		},
		{
			"cursor pagination",
			&chat.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 10, LastMessageId: "m9", LastTimestamp: cursor,
			},
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 10, LastMessageId: "m9", LastTimestamp: cursor,
			},
		},
		{
			"last message ID without timestamp",
			&chat.GetMessageHistoryRequest{UserId1: "a", UserId2: "b", LastMessageId: "m9"},
			&messagestore.GetMessageHistoryRequest{UserId1: "a", UserId2: "b", LastMessageId: "m9"},
		},
		{
			"timestamp without last message ID",
			&chat.GetMessageHistoryRequest{UserId1: "a", UserId2: "b", LastTimestamp: cursor},
			&messagestore.GetMessageHistoryRequest{UserId1: "a", UserId2: "b", LastTimestamp: cursor},
		},
		{
			"maximum int32 values",
			&chat.GetMessageHistoryRequest{Limit: 2147483647, Offset: 2147483647},
			&messagestore.GetMessageHistoryRequest{Limit: 2147483647, Offset: 2147483647},
		},
		{
			"negative values are forwarded unchanged",
			&chat.GetMessageHistoryRequest{Limit: -1, Offset: -5},
			&messagestore.GetMessageHistoryRequest{Limit: -1, Offset: -5},
		},
		{
			"same user on both sides",
			&chat.GetMessageHistoryRequest{UserId1: "a", UserId2: "a"},
			&messagestore.GetMessageHistoryRequest{UserId1: "a", UserId2: "a"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			var gotReq *messagestore.GetMessageHistoryRequest
			store := newStoreMock(t)
			store.On("GetMessageHistory", mock.AnyCtx, mock.Any).
				Return(&messagestore.GetMessageHistoryResponse{}, nil).
				Once().
				Alter(func(args mock.Arguments) {
					gotReq = args.Get(1).(*messagestore.GetMessageHistoryRequest)
				})
			s := &server{messageStoreConn: store}

			// --- When ---
			_, err := s.GetMessageHistory(context.Background(), tc.req)

			// --- Then ---
			assert.NoError(t, err)
			assert.Equal(t, tc.want, gotReq, check.WithSkipUnexported())
		})
	}
}

func Test_server_GetMessageHistory_empty_results_tabular(t *testing.T) {
	tests := []struct {
		testN string

		resp *messagestore.GetMessageHistoryResponse
	}{
		{"store returns no messages", &messagestore.GetMessageHistoryResponse{}},
		{
			"store returns empty slice",
			&messagestore.GetMessageHistoryResponse{Messages: []*messagestore.StoredMessage{}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			store := newStoreMock(t)
			store.On("GetMessageHistory", mock.AnyCtx, mock.Any).Return(tc.resp, nil).Once()
			s := &server{messageStoreConn: store}

			// --- When ---
			resp, err := s.GetMessageHistory(context.Background(), &chat.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b",
			})

			// --- Then ---
			assert.NoError(t, err)
			assert.NotNil(t, resp)
			assert.Empty(t, resp.Messages)
		})
	}
}

func Test_server_GetMessageHistory_errors(t *testing.T) {
	t.Run("no store returns empty history", func(t *testing.T) {
		// --- Given ---
		s := &server{}

		// --- When ---
		resp, err := s.GetMessageHistory(context.Background(), &chat.GetMessageHistoryRequest{
			UserId1: "a", UserId2: "b",
		})

		// --- Then ---
		assert.NoError(t, err)
		assert.NotNil(t, resp)
		assert.NotNil(t, resp.Messages)
		assert.Len(t, 0, resp.Messages)
	})

	t.Run("store error is propagated", func(t *testing.T) {
		// --- Given ---
		dbDown := errors.New("db down")
		store := newStoreMock(t)
		store.On("GetMessageHistory", mock.AnyCtx, mock.Any).Return(nil, dbDown).Once()
		s := &server{messageStoreConn: store}

		// --- When ---
		resp, err := s.GetMessageHistory(context.Background(), &chat.GetMessageHistoryRequest{})

		// --- Then ---
		assert.ErrorIs(t, dbDown, err)
		assert.Nil(t, resp)
	})
}

func Test_generateMessageID(t *testing.T) {
	t.Run("format", func(t *testing.T) {
		// --- When ---
		have := generateMessageID()

		// --- Then ---
		assert.Len(t, 32, have)
		assert.Regexp(t, `^[0-9a-f]{32}$`, have)
		assert.Len(t, 16, must.Value(hex.DecodeString(have)))
	})

	t.Run("thousand IDs are unique and well formed", func(t *testing.T) {
		// --- Given ---
		seen := make(map[string]struct{}, 1000)

		// --- When ---
		for range 1000 {
			id := generateMessageID()

			// --- Then ---
			assert.Len(t, 32, id)
			must.Value(hex.DecodeString(id))
			if !assert.HasNoKey(t, id, seen, "duplicate id") {
				return
			}
			seen[id] = struct{}{}
		}
		assert.Len(t, 1000, seen)
	})
}

func Test_loadConfig_tabular(t *testing.T) {
	tests := []struct {
		testN string

		env  map[string]string
		want config
	}{
		{
			"defaults",
			map[string]string{},
			config{
				metricsAddr:     ":9092",
				natsURL:         "nats://127.0.0.1:4222",
				messageStoreURL: "localhost:50054",
			},
		},
		{
			"all set",
			map[string]string{
				"METRICS_ADDR_CHAT": ":1234",
				"NATS_URL":          "nats://nats:4222",
				"MESSAGE_STORE_URL": "store:50054",
			},
			config{
				metricsAddr:     ":1234",
				natsURL:         "nats://nats:4222",
				messageStoreURL: "store:50054",
			},
		},
		{
			"only metrics address",
			map[string]string{"METRICS_ADDR_CHAT": ":1234"},
			config{
				metricsAddr:     ":1234",
				natsURL:         "nats://127.0.0.1:4222",
				messageStoreURL: "localhost:50054",
			},
		},
		{
			"only NATS URL",
			map[string]string{"NATS_URL": "nats://nats:4222"},
			config{
				metricsAddr:     ":9092",
				natsURL:         "nats://nats:4222",
				messageStoreURL: "localhost:50054",
			},
		},
		{
			"only message store URL",
			map[string]string{"MESSAGE_STORE_URL": "store:50054"},
			config{
				metricsAddr:     ":9092",
				natsURL:         "nats://127.0.0.1:4222",
				messageStoreURL: "store:50054",
			},
		},
		{
			"empty values are treated as unset",
			map[string]string{"METRICS_ADDR_CHAT": "", "NATS_URL": "", "MESSAGE_STORE_URL": ""},
			config{
				metricsAddr:     ":9092",
				natsURL:         "nats://127.0.0.1:4222",
				messageStoreURL: "localhost:50054",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.testN, func(t *testing.T) {
			// --- When ---
			have := loadConfig(func(key string) string { return tc.env[key] })

			// --- Then ---
			assert.Equal(t, tc.want, have)
		})
	}
}

func Test_loadConfig_reads_process_environment(t *testing.T) {
	// --- Given ---
	t.Setenv("METRICS_ADDR_CHAT", ":7777")
	t.Setenv("NATS_URL", "nats://env:4222")
	t.Setenv("MESSAGE_STORE_URL", "env-store:1")

	// --- When ---
	have := loadConfig(os.Getenv)

	// --- Then ---
	assert.Equal(t, ":7777", have.metricsAddr)
	assert.Equal(t, "nats://env:4222", have.natsURL)
	assert.Equal(t, "env-store:1", have.messageStoreURL)
}

func Test_registerMetricsHandler(t *testing.T) {
	t.Run("serves metrics", func(t *testing.T) {
		// --- Given ---
		mux := http.NewServeMux()
		registerMetricsHandler(mux)
		rec := httptest.NewRecorder()

		// --- When ---
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

		// --- Then ---
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contain(t, "# TYPE go_goroutines gauge", rec.Body.String())
	})

	t.Run("other paths are not served", func(t *testing.T) {
		// --- Given ---
		mux := http.NewServeMux()
		registerMetricsHandler(mux)
		rec := httptest.NewRecorder()

		// --- When ---
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other", nil))

		// --- Then ---
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}

// fakeStoreServer is an in-process message store gRPC server.
type fakeStoreServer struct {
	messagestore.UnimplementedMessageStoreServiceServer
	stored chan *messagestore.StoreMessageRequest
}

func (f *fakeStoreServer) StoreMessage(
	_ context.Context,
	in *messagestore.StoreMessageRequest,
) (*messagestore.StoreMessageResponse, error) {
	f.stored <- in
	return &messagestore.StoreMessageResponse{Success: true}, nil
}

func Test_dialMessageStore(t *testing.T) {
	t.Run("invalid target", func(t *testing.T) {
		// --- When ---
		client, closer, err := dialMessageStore("%zz")

		// --- Then ---
		assert.Error(t, err)
		assert.Nil(t, client)
		assert.Nil(t, closer)
	})

	t.Run("valid target talks plaintext gRPC", func(t *testing.T) {
		// --- Given ---
		lis := must.Value(net.Listen("tcp", "127.0.0.1:0"))
		fake := &fakeStoreServer{stored: make(chan *messagestore.StoreMessageRequest, 1)}
		gs := grpc.NewServer()
		messagestore.RegisterMessageStoreServiceServer(gs, fake)
		go func() { _ = gs.Serve(lis) }()
		t.Cleanup(gs.Stop)

		// --- When ---
		client, closer, err := dialMessageStore(lis.Addr().String())

		// --- Then ---
		assert.NoError(t, err)
		assert.NotNil(t, client)
		assert.NotNil(t, closer)
		defer func() { assert.NoError(t, closer.Close()) }()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err := client.StoreMessage(ctx, &messagestore.StoreMessageRequest{
			MessageId: "m1", Content: "hi",
		})
		assert.NoError(t, err)
		assert.True(t, resp.Success)
		select {
		case got := <-fake.stored:
			assert.Equal(t, "m1", got.MessageId)
			assert.Equal(t, "hi", got.Content)
		case <-time.After(5 * time.Second):
			t.Fatal("store did not receive the message")
		}
	})

	t.Run("unreachable server fails the call not the dial", func(t *testing.T) {
		// --- Given ---
		lis := must.Value(net.Listen("tcp", "127.0.0.1:0"))
		addr := lis.Addr().String()
		must.Nil(lis.Close())

		// --- When ---
		client, closer, err := dialMessageStore(addr)

		// --- Then ---
		assert.NoError(t, err)
		defer func() { assert.NoError(t, closer.Close()) }()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err = client.StoreMessage(ctx, &messagestore.StoreMessageRequest{})
		assert.Error(t, err)
	})
}

// startChatServer serves a chat gRPC server on an in-memory listener and
// returns a client connected to it.
func startChatServer(t *testing.T, pub publisher, store messagestore.MessageStoreServiceClient) (chat.ChatServiceClient, *grpc.Server) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := newGRPCServer(pub, store)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	conn := must.Value(grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	))
	t.Cleanup(func() { _ = conn.Close() })
	return chat.NewChatServiceClient(conn), gs
}

func Test_newGRPCServer(t *testing.T) {
	t.Run("registers chat service", func(t *testing.T) {
		// --- When ---
		gs := newGRPCServer(&recordingPublisher{}, nil)

		// --- Then ---
		info := gs.GetServiceInfo()
		assert.Len(t, 1, info)
		svc, _ := assert.HasKey(t, "chat.ChatService", info)
		var methods []string
		for _, m := range svc.Methods {
			methods = append(methods, m.Name)
		}
		assert.Len(t, 2, methods)
		assert.Has(t, "SendMessage", methods)
		assert.Has(t, "GetMessageHistory", methods)
	})

	t.Run("SendMessage over gRPC", func(t *testing.T) {
		// --- Given ---
		pub := &recordingPublisher{}
		store := newStoreMock(t)
		capt := expectStore(store)
		client, _ := startChatServer(t, pub, store)

		// --- When ---
		resp, err := client.SendMessage(context.Background(), &chat.SendMessageRequest{
			SenderId: "alice", RecipientId: "bob", Message: "hi",
		})

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, resp.GetSuccess())
		assert.Regexp(t, `^[0-9a-f]{32}$`, resp.GetMessageId())
		assert.Equal(t, resp.GetMessageId(), capt.req.GetMessageId())
		assert.Equal(t, []string{recipientSubject, senderSubject}, pub.subjects())
	})

	t.Run("SendMessage over gRPC surfaces publish failure", func(t *testing.T) {
		// --- Given ---
		pub := &recordingPublisher{failOn: map[string]error{recipientSubject: errors.New("boom")}}
		client, _ := startChatServer(t, pub, nil)

		// --- When ---
		resp, err := client.SendMessage(context.Background(), &chat.SendMessageRequest{
			SenderId: "alice", RecipientId: "bob", Message: "hi",
		})

		// --- Then ---
		assert.ErrorContain(t, "boom", err)
		assert.Nil(t, resp)
	})

	t.Run("GetMessageHistory over gRPC", func(t *testing.T) {
		// --- Given ---
		ts := timestamppb.New(time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC))
		store := newStoreMock(t)
		store.On("GetMessageHistory", mock.AnyCtx, mock.Any).
			Return(&messagestore.GetMessageHistoryResponse{
				Messages: []*messagestore.StoredMessage{
					{MessageId: "m1", SenderId: "alice", RecipientId: "bob", Content: "hi", Timestamp: ts},
				},
			}, nil).Once()
		client, _ := startChatServer(t, &recordingPublisher{}, store)

		// --- When ---
		resp, err := client.GetMessageHistory(context.Background(), &chat.GetMessageHistoryRequest{
			UserId1: "alice", UserId2: "bob", Limit: 10,
		})

		// --- Then ---
		assert.NoError(t, err)
		if assert.Len(t, 1, resp.GetMessages()) {
			m := resp.GetMessages()[0]
			assert.Equal(t, "m1", m.GetMessageId())
			assert.Equal(t, "hi", m.GetContent())
			assert.Time(t, ts.AsTime(), m.GetTimestamp().AsTime())
		}
	})

	t.Run("GetMessageHistory over gRPC without store", func(t *testing.T) {
		// --- Given ---
		client, _ := startChatServer(t, &recordingPublisher{}, nil)

		// --- When ---
		resp, err := client.GetMessageHistory(context.Background(), &chat.GetMessageHistoryRequest{})

		// --- Then ---
		assert.NoError(t, err)
		assert.Empty(t, resp.GetMessages())
	})
}
