package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/mock"
	"github.com/ctx42/testing/pkg/must"
	"github.com/ctx42/testing/pkg/tester"
	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/types/known/timestamppb"

	chat "kubechat/proto/chat"
)

var _ subscriber = (*nats.Conn)(nil)

// subscriberMock is a mock of the subscriber interface.
type subscriberMock struct{ *mock.Mock }

var _ subscriber = (*subscriberMock)(nil)

func newSubscriberMock(t tester.T) *subscriberMock {
	t.Helper()
	return &subscriberMock{mock.NewMock(t)}
}

func (m *subscriberMock) Subscribe(
	subject string,
	cb nats.MsgHandler,
) (*nats.Subscription, error) {
	rets := m.Called(subject, cb)
	var sub *nats.Subscription
	if v := rets.Get(0); v != nil {
		sub = v.(*nats.Subscription)
	}
	return sub, rets.Error(1)
}

// chatPayload returns the JSON payload published by the chat service.
func chatPayload(msg *chat.Message) []byte {
	return must.Value(json.Marshal(msg))
}

func Test_server_subscribeToMessages(t *testing.T) {
	t.Run("subscribes to all chat subjects", func(t *testing.T) {
		// --- Given ---
		mck := newSubscriberMock(t)
		mck.On("Subscribe", "chat.messages.*", mock.Any).Return(nil, nil).Once()
		logs := captureLog(t)
		s := &server{natsConn: mck}

		// --- When ---
		s.subscribeToMessages()

		// --- Then ---
		assert.True(t, mck.AssertCallCount("Subscribe", 1))
		assert.Contain(t, "Subscribed to chat messages from NATS", logs.String())
	})

	t.Run("subscription error is logged", func(t *testing.T) {
		// --- Given ---
		mck := newSubscriberMock(t)
		mck.On("Subscribe", "chat.messages.*", mock.Any).
			Return(nil, errors.New("connection closed")).Once()
		logs := captureLog(t)
		s := &server{natsConn: mck}

		// --- When ---
		s.subscribeToMessages()

		// --- Then ---
		assert.Contain(t,
			"Failed to subscribe to messages: connection closed", logs.String())
		assert.NotContain(t, "Subscribed to chat messages", logs.String())
	})

	t.Run("registered handler stores the message", func(t *testing.T) {
		// --- Given ---
		var handler nats.MsgHandler
		mck := newSubscriberMock(t)
		mck.On("Subscribe", "chat.messages.*", mock.Any).
			Return(nil, nil).
			Once().
			Alter(func(args mock.Arguments) {
				handler = args.Get(1).(nats.MsgHandler)
			})
		s, dbMck := newMockDB(t)
		ts := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
		dbMck.ExpectExec(regexp.QuoteMeta("INSERT INTO messages")).
			WithArgs("m1", "alice", "bob", "hi", ts, recentArg{}).
			WillReturnResult(sqlmock.NewResult(1, 1))
		s.natsConn = mck
		s.subscribeToMessages()
		assert.NotNil(t, handler)

		// --- When ---
		handler(&nats.Msg{
			Subject: "chat.messages.bob",
			Data: chatPayload(&chat.Message{
				MessageId: "m1", SenderId: "alice", RecipientId: "bob",
				Content: "hi", Timestamp: timestamppb.New(ts),
			}),
		})

		// --- Then ---
		assert.NoError(t, dbMck.ExpectationsWereMet())
	})
}

func Test_server_handleChatMessage(t *testing.T) {
	ts := time.Date(2024, 5, 1, 12, 30, 15, 0, time.UTC)

	t.Run("stores a chat message", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		mck.ExpectExec(regexp.QuoteMeta("ON CONFLICT (message_id) DO NOTHING")).
			WithArgs("m1", "alice", "bob", "hello there", ts, recentArg{}).
			WillReturnResult(sqlmock.NewResult(1, 1))
		data := chatPayload(&chat.Message{
			MessageId: "m1", SenderId: "alice", RecipientId: "bob",
			Content: "hello there", Timestamp: timestamppb.New(ts),
		})

		// --- When ---
		s.handleChatMessage(data)

		// --- Then ---
		assert.NoError(t, mck.ExpectationsWereMet())
	})

	t.Run("keeps sub-second timestamp precision", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		precise := ts.Add(123456789 * time.Nanosecond)
		mck.ExpectExec(regexp.QuoteMeta("INSERT INTO messages")).
			WithArgs("m1", "alice", "bob", "hi", precise, recentArg{}).
			WillReturnResult(sqlmock.NewResult(1, 1))
		data := chatPayload(&chat.Message{
			MessageId: "m1", SenderId: "alice", RecipientId: "bob",
			Content: "hi", Timestamp: timestamppb.New(precise),
		})

		// --- When ---
		s.handleChatMessage(data)

		// --- Then ---
		assert.NoError(t, mck.ExpectationsWereMet())
	})

	t.Run("stores unicode and multiline content verbatim", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		content := "zażółć gęślą jaźń \"quoted\"\nsecond line \U0001F600"
		mck.ExpectExec(regexp.QuoteMeta("INSERT INTO messages")).
			WithArgs("m1", "alice", "bob", content, ts, recentArg{}).
			WillReturnResult(sqlmock.NewResult(1, 1))
		data := chatPayload(&chat.Message{
			MessageId: "m1", SenderId: "alice", RecipientId: "bob",
			Content: content, Timestamp: timestamppb.New(ts),
		})

		// --- When ---
		s.handleChatMessage(data)

		// --- Then ---
		assert.NoError(t, mck.ExpectationsWereMet())
	})

	t.Run("ignores unknown JSON fields", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		mck.ExpectExec(regexp.QuoteMeta("INSERT INTO messages")).
			WithArgs("m1", "alice", "bob", "hi", ts, recentArg{}).
			WillReturnResult(sqlmock.NewResult(1, 1))
		data := []byte(`{
			"message_id": "m1", "sender_id": "alice", "recipient_id": "bob",
			"content": "hi", "timestamp": {"seconds": 1714566615},
			"extra": {"nested": [1, 2, 3]}
		}`)

		// --- When ---
		s.handleChatMessage(data)

		// --- Then ---
		assert.NoError(t, mck.ExpectationsWereMet())
	})

	t.Run("duplicate delivery is stored idempotently", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		insert := regexp.QuoteMeta("ON CONFLICT (message_id) DO NOTHING")
		mck.ExpectExec(insert).WillReturnResult(sqlmock.NewResult(1, 1))
		mck.ExpectExec(insert).WillReturnResult(sqlmock.NewResult(0, 0))
		logs := captureLog(t)
		data := chatPayload(&chat.Message{
			MessageId: "m1", SenderId: "alice", RecipientId: "bob",
			Content: "hi", Timestamp: timestamppb.New(ts),
		})

		// --- When ---
		s.handleChatMessage(data)
		s.handleChatMessage(data)

		// --- Then ---
		assert.NoError(t, mck.ExpectationsWereMet())
		assert.NotContain(t, "Failed", logs.String())
	})

	t.Run("malformed payloads are dropped", func(t *testing.T) {
		tt := []struct {
			testN string
			data  []byte
		}{
			{"nil payload", nil},
			{"empty payload", []byte{}},
			{"not JSON", []byte("not json at all")},
			{"truncated JSON", []byte(`{"message_id": "m1", "sender_id":`)},
			{"JSON array", []byte(`["m1"]`)},
			{"JSON string", []byte(`"m1"`)},
			{"wrong field type", []byte(`{"message_id": 42}`)},
			{"wrong timestamp type", []byte(`{"message_id": "m1", "timestamp": "yesterday"}`)},
			{"binary garbage", []byte{0xff, 0xfe, 0x00, 0x01}},
		}
		for _, tc := range tt {
			t.Run(tc.testN, func(t *testing.T) {
				// --- Given ---
				s, _ := newMockDB(t)
				logs := captureLog(t)

				// --- When ---
				s.handleChatMessage(tc.data)

				// --- Then ---
				assert.Contain(t, "Failed to unmarshal message", logs.String())
				assert.NotContain(t, "Failed to store", logs.String())
			})
		}
	})

	t.Run("database error is logged and does not panic", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		mck.ExpectExec(regexp.QuoteMeta("INSERT INTO messages")).
			WillReturnError(errors.New("connection reset"))
		logs := captureLog(t)
		data := chatPayload(&chat.Message{
			MessageId: "m1", Timestamp: timestamppb.New(ts),
		})

		// --- When ---
		assert.NoPanic(t, func() { s.handleChatMessage(data) })

		// --- Then ---
		assert.NoError(t, mck.ExpectationsWereMet())
		assert.Contain(t,
			"Failed to store message from NATS: connection reset", logs.String())
	})

	t.Run("without database the message is accepted but not persisted", func(t *testing.T) {
		// --- Given ---
		s := &server{}
		logs := captureLog(t)
		data := chatPayload(&chat.Message{
			MessageId: "m1", SenderId: "alice", RecipientId: "bob",
			Content: "hi", Timestamp: timestamppb.New(ts),
		})

		// --- When ---
		assert.NoPanic(t, func() { s.handleChatMessage(data) })

		// --- Then ---
		assert.Contain(t,
			"Database not available, message not persisted: hi from alice to bob",
			logs.String())
		assert.NotContain(t, "Failed", logs.String())
	})
}
