package main

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"log"
	"math"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/check"
	"github.com/ctx42/testing/pkg/must"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/types/known/timestamppb"

	messagestore "kubechat/proto/messagestore"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

var historyColumns = []string{
	"message_id", "sender_id", "recipient_id", "content", "timestamp",
	"created_at",
}

// syncBuffer is a goroutine safe buffer used to capture log output.
type syncBuffer struct {
	mx  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mx.Lock()
	defer b.mx.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mx.Lock()
	defer b.mx.Unlock()
	return b.buf.String()
}

// captureLog redirects the standard logger to the returned buffer until the
// end of the test.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(io.Discard) })
	return buf
}

// recentArg is a sqlmock argument matching a time.Time close to now.
type recentArg struct{}

func (recentArg) Match(v driver.Value) bool {
	tim, ok := v.(time.Time)
	return ok && check.Recent(tim) == nil
}

func newMockDB(t *testing.T) (*server, sqlmock.Sqlmock) {
	t.Helper()
	return newMockDBWithPings(t, false)
}

// newMockDBWithPings is like newMockDB, optionally with ping monitoring.
func newMockDBWithPings(t *testing.T, pings bool) (*server, sqlmock.Sqlmock) {
	t.Helper()
	db, mck := must.Values(sqlmock.New(sqlmock.MonitorPingsOption(pings)))
	t.Cleanup(func() {
		assert.NoError(t, mck.ExpectationsWereMet(), "unmet sql expectations")
		_ = db.Close()
	})
	return &server{db: db}, mck
}

// histogramCount returns the number of observations in the query latency
// histogram.
func histogramCount(t *testing.T) uint64 {
	t.Helper()
	var m dto.Metric
	must.Nil(dbQueryLatency.Write(&m))
	return m.GetHistogram().GetSampleCount()
}

func Test_historyQuery_tabular(t *testing.T) {
	cursor := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	cursorTS := timestamppb.New(cursor)

	tt := []struct {
		testN string

		req         *messagestore.GetMessageHistoryRequest
		wantArgs    []any
		wantKeyset  bool
		wantOffsetQ bool
	}{
		{
			"first page uses default limit",
			&messagestore.GetMessageHistoryRequest{UserId1: "a", UserId2: "b"},
			[]any{"a", "b", int32(50), int32(0)},
			false, true,
		},
		{
			"explicit limit and offset",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 10, Offset: 30,
			},
			[]any{"a", "b", int32(10), int32(30)},
			false, true,
		},
		{
			"negative limit and offset are normalised",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: -5, Offset: -1,
			},
			[]any{"a", "b", int32(50), int32(0)},
			false, true,
		},
		{
			"limit is capped",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 100000,
			},
			[]any{"a", "b", int32(200), int32(0)},
			false, true,
		},
		{
			"cursor switches to keyset pagination and ignores offset",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 10, Offset: 30,
				LastMessageId: "m9", LastTimestamp: cursorTS,
			},
			[]any{"a", "b", cursor, "m9", int32(10)},
			true, false,
		},
		{
			"zero limit uses default limit",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 0, Offset: 5,
			},
			[]any{"a", "b", int32(50), int32(5)},
			false, true,
		},
		{
			"limit of one is kept",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 1,
			},
			[]any{"a", "b", int32(1), int32(0)},
			false, true,
		},
		{
			"limit equal to the maximum is kept",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 200,
			},
			[]any{"a", "b", int32(200), int32(0)},
			false, true,
		},
		{
			"limit one above the maximum is capped",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 201,
			},
			[]any{"a", "b", int32(200), int32(0)},
			false, true,
		},
		{
			"maximum int32 limit is capped",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: math.MaxInt32,
			},
			[]any{"a", "b", int32(200), int32(0)},
			false, true,
		},
		{
			"minimum int32 limit and offset are normalised",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b",
				Limit: math.MinInt32, Offset: math.MinInt32,
			},
			[]any{"a", "b", int32(50), int32(0)},
			false, true,
		},
		{
			"large offset is passed through",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 10, Offset: math.MaxInt32,
			},
			[]any{"a", "b", int32(10), int32(math.MaxInt32)},
			false, true,
		},
		{
			"cursor without message id",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 10, LastTimestamp: cursorTS,
			},
			[]any{"a", "b", cursor, "", int32(10)},
			true, false,
		},
		{
			"message id without timestamp falls back to offset",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 10, Offset: 3,
				LastMessageId: "m9",
			},
			[]any{"a", "b", int32(10), int32(3)},
			false, true,
		},
		{
			"cursor with zero limit uses default limit",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b",
				LastMessageId: "m9", LastTimestamp: cursorTS,
			},
			[]any{"a", "b", cursor, "m9", int32(50)},
			true, false,
		},
		{
			"cursor with negative limit uses default limit",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: -1,
				LastMessageId: "m9", LastTimestamp: cursorTS,
			},
			[]any{"a", "b", cursor, "m9", int32(50)},
			true, false,
		},
		{
			"cursor with limit above maximum is capped",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 5000,
				LastMessageId: "m9", LastTimestamp: cursorTS,
			},
			[]any{"a", "b", cursor, "m9", int32(200)},
			true, false,
		},
		{
			"cursor at the unix epoch is still a cursor",
			&messagestore.GetMessageHistoryRequest{
				UserId1: "a", UserId2: "b", Limit: 10,
				LastMessageId: "m1", LastTimestamp: timestamppb.New(time.Unix(0, 0)),
			},
			[]any{"a", "b", time.Unix(0, 0), "m1", int32(10)},
			true, false,
		},
	}
	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- When ---
			query, args := historyQuery(tc.req)

			// --- Then ---
			assert.Equal(t, tc.wantKeyset,
				strings.Contains(query, "message_id < $4"), "keyset condition")
			assert.Equal(t, tc.wantOffsetQ,
				strings.Contains(query, "OFFSET"), "OFFSET clause")
			assert.Contain(t,
				"ORDER BY timestamp DESC, message_id DESC", query,
				"query must order by (timestamp, message_id) for stable pages")
			assert.Equal(t, tc.wantArgs, args)
		})
	}
}

func Test_historyQuery(t *testing.T) {
	t.Run("matches participants in both directions", func(t *testing.T) {
		// --- Given ---
		req := &messagestore.GetMessageHistoryRequest{UserId1: "a", UserId2: "b"}

		// --- When ---
		query, _ := historyQuery(req)

		// --- Then ---
		assert.Contain(t, "(sender_id = $1 AND recipient_id = $2)", query)
		assert.Contain(t, "(sender_id = $2 AND recipient_id = $1)", query)
	})

	t.Run("cursor matches participants in both directions", func(t *testing.T) {
		// --- Given ---
		req := &messagestore.GetMessageHistoryRequest{
			UserId1: "a", UserId2: "b", LastTimestamp: timestamppb.Now(),
		}

		// --- When ---
		query, _ := historyQuery(req)

		// --- Then ---
		assert.Contain(t, "(sender_id = $1 AND recipient_id = $2)", query)
		assert.Contain(t, "(sender_id = $2 AND recipient_id = $1)", query)
	})
}

func Test_server_GetMessageHistory(t *testing.T) {
	t.Run("returns messages in query order", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		ts := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
		mck.ExpectQuery(regexp.QuoteMeta("FROM messages")).
			WithArgs("alice", "bob", int32(defaultHistoryLimit), int32(0)).
			WillReturnRows(sqlmock.NewRows(historyColumns).
				AddRow("m2", "bob", "alice", "yo", ts.Add(time.Second), ts.Add(2*time.Second)).
				AddRow("m1", "alice", "bob", "hi", ts, ts))
		req := &messagestore.GetMessageHistoryRequest{
			UserId1: "alice", UserId2: "bob",
		}

		// --- When ---
		resp, err := s.GetMessageHistory(context.Background(), req)

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 2, resp.Messages)

		first := resp.Messages[0]
		assert.Equal(t, "m2", first.GetMessageId())
		assert.Equal(t, "bob", first.GetSenderId())
		assert.Equal(t, "alice", first.GetRecipientId())
		assert.Equal(t, "yo", first.GetContent())
		assert.Time(t, ts.Add(time.Second), first.GetTimestamp().AsTime())
		assert.Time(t, ts.Add(2*time.Second), first.GetCreatedAt().AsTime())

		second := resp.Messages[1]
		assert.Equal(t, "m1", second.GetMessageId())
		assert.Equal(t, "alice", second.GetSenderId())
		assert.Equal(t, "bob", second.GetRecipientId())
		assert.Equal(t, "hi", second.GetContent())
		assert.Time(t, ts, second.GetTimestamp().AsTime())
		assert.Time(t, ts, second.GetCreatedAt().AsTime())
	})

	t.Run("each returned message is a distinct value", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		ts := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
		mck.ExpectQuery(regexp.QuoteMeta("FROM messages")).
			WillReturnRows(sqlmock.NewRows(historyColumns).
				AddRow("m1", "a", "b", "one", ts, ts).
				AddRow("m2", "a", "b", "two", ts, ts).
				AddRow("m3", "a", "b", "three", ts, ts))

		// --- When ---
		resp, err := s.GetMessageHistory(
			context.Background(), &messagestore.GetMessageHistoryRequest{},
		)

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 3, resp.Messages)
		assert.Equal(t, "one", resp.Messages[0].GetContent())
		assert.Equal(t, "two", resp.Messages[1].GetContent())
		assert.Equal(t, "three", resp.Messages[2].GetContent())
	})

	t.Run("cursor", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		cursor := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
		mck.ExpectQuery(regexp.QuoteMeta(
			"timestamp < $3 OR (timestamp = $3 AND message_id < $4)",
		)).
			WithArgs("alice", "bob", cursor, "m5", int32(2)).
			WillReturnRows(sqlmock.NewRows(historyColumns))
		req := &messagestore.GetMessageHistoryRequest{
			UserId1: "alice", UserId2: "bob", Limit: 2,
			LastMessageId: "m5", LastTimestamp: timestamppb.New(cursor),
		}

		// --- When ---
		resp, err := s.GetMessageHistory(context.Background(), req)

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 0, resp.Messages)
	})

	t.Run("cursor returns the next page", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		cursor := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
		mck.ExpectQuery(regexp.QuoteMeta("message_id < $4")).
			WithArgs("alice", "bob", cursor, "m5", int32(2)).
			WillReturnRows(sqlmock.NewRows(historyColumns).
				AddRow("m4", "alice", "bob", "d", cursor, cursor).
				AddRow("m3", "bob", "alice", "c", cursor, cursor))
		req := &messagestore.GetMessageHistoryRequest{
			UserId1: "alice", UserId2: "bob", Limit: 2,
			LastMessageId: "m5", LastTimestamp: timestamppb.New(cursor),
		}

		// --- When ---
		resp, err := s.GetMessageHistory(context.Background(), req)

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 2, resp.Messages)
		assert.Equal(t, "m4", resp.Messages[0].GetMessageId())
		assert.Equal(t, "m3", resp.Messages[1].GetMessageId())
	})

	t.Run("empty result is not an error", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		mck.ExpectQuery(regexp.QuoteMeta("FROM messages")).
			WillReturnRows(sqlmock.NewRows(historyColumns))

		// --- When ---
		resp, err := s.GetMessageHistory(
			context.Background(), &messagestore.GetMessageHistoryRequest{},
		)

		// --- Then ---
		assert.NoError(t, err)
		assert.NotNil(t, resp)
		assert.Len(t, 0, resp.Messages)
	})

	t.Run("limit and offset are normalised before querying", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		mck.ExpectQuery(regexp.QuoteMeta("LIMIT $3 OFFSET $4")).
			WithArgs("a", "b", int32(maxHistoryLimit), int32(0)).
			WillReturnRows(sqlmock.NewRows(historyColumns))
		req := &messagestore.GetMessageHistoryRequest{
			UserId1: "a", UserId2: "b", Limit: 99999, Offset: -7,
		}

		// --- When ---
		_, err := s.GetMessageHistory(context.Background(), req)

		// --- Then ---
		assert.NoError(t, err)
	})

	t.Run("query error", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		errDB := errors.New("db down")
		mck.ExpectQuery(regexp.QuoteMeta("FROM messages")).
			WillReturnError(errDB)
		logs := captureLog(t)

		// --- When ---
		resp, err := s.GetMessageHistory(
			context.Background(), &messagestore.GetMessageHistoryRequest{},
		)

		// --- Then ---
		assert.ErrorIs(t, errDB, err,
			"expected query error to be returned, not an empty page")
		assert.Nil(t, resp)
		assert.Contain(t, "Failed to query message history: db down", logs.String())
	})

	t.Run("row iteration error", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		ts := time.Now()
		errConn := errors.New("connection lost")
		mck.ExpectQuery(regexp.QuoteMeta("FROM messages")).
			WillReturnRows(sqlmock.NewRows(historyColumns).
				AddRow("m1", "a", "b", "hi", ts, ts).
				AddRow("m2", "a", "b", "yo", ts, ts).
				RowError(1, errConn))
		logs := captureLog(t)

		// --- When ---
		resp, err := s.GetMessageHistory(
			context.Background(), &messagestore.GetMessageHistoryRequest{},
		)

		// --- Then ---
		assert.ErrorIs(t, errConn, err, "expected error for truncated result set")
		assert.Nil(t, resp)
		assert.Contain(t, "Failed to read message history: connection lost", logs.String())
	})

	t.Run("row scan error skips the row", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		ts := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
		mck.ExpectQuery(regexp.QuoteMeta("FROM messages")).
			WillReturnRows(sqlmock.NewRows(historyColumns).
				AddRow("m1", "a", "b", "good", ts, ts).
				AddRow("m2", "a", "b", "bad", "not-a-time", ts).
				AddRow("m3", "a", "b", "good too", ts, ts))
		logs := captureLog(t)

		// --- When ---
		resp, err := s.GetMessageHistory(
			context.Background(), &messagestore.GetMessageHistoryRequest{},
		)

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 2, resp.Messages)
		assert.Equal(t, "m1", resp.Messages[0].GetMessageId())
		assert.Equal(t, "good", resp.Messages[0].GetContent())
		assert.Equal(t, "m3", resp.Messages[1].GetMessageId())
		assert.Equal(t, "good too", resp.Messages[1].GetContent())
		assert.Contain(t, "Error scanning message", logs.String())
	})

	t.Run("all rows failing to scan yield an empty page", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		ts := time.Now()
		mck.ExpectQuery(regexp.QuoteMeta("FROM messages")).
			WillReturnRows(sqlmock.NewRows(historyColumns).
				AddRow("m1", "a", "b", "bad", ts, "not-a-time").
				AddRow("m2", "a", "b", "bad", "not-a-time", ts))

		// --- When ---
		resp, err := s.GetMessageHistory(
			context.Background(), &messagestore.GetMessageHistoryRequest{},
		)

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 0, resp.Messages)
	})

	t.Run("null column is a scan error", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		ts := time.Now()
		mck.ExpectQuery(regexp.QuoteMeta("FROM messages")).
			WillReturnRows(sqlmock.NewRows(historyColumns).
				AddRow(nil, "a", "b", "bad", ts, ts).
				AddRow("m2", "a", "b", "good", ts, ts))

		// --- When ---
		resp, err := s.GetMessageHistory(
			context.Background(), &messagestore.GetMessageHistoryRequest{},
		)

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 1, resp.Messages)
		assert.Equal(t, "m2", resp.Messages[0].GetMessageId())
	})

	t.Run("canceled context aborts the query", func(t *testing.T) {
		// --- Given ---
		s, _ := newMockDB(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		// --- When ---
		resp, err := s.GetMessageHistory(
			ctx, &messagestore.GetMessageHistoryRequest{},
		)

		// --- Then ---
		assert.ErrorIs(t, context.Canceled, err)
		assert.Nil(t, resp)
	})

	t.Run("latency is observed for successful queries only", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		mck.ExpectQuery(regexp.QuoteMeta("FROM messages")).
			WillReturnRows(sqlmock.NewRows(historyColumns))
		mck.ExpectQuery(regexp.QuoteMeta("FROM messages")).
			WillReturnError(errors.New("db down"))
		before := histogramCount(t)
		req := &messagestore.GetMessageHistoryRequest{}

		// --- When ---
		_, err0 := s.GetMessageHistory(context.Background(), req)
		afterOK := histogramCount(t)
		_, err1 := s.GetMessageHistory(context.Background(), req)
		afterErr := histogramCount(t)

		// --- Then ---
		assert.NoError(t, err0)
		assert.Error(t, err1)
		assert.Equal(t, before+1, afterOK)
		assert.Equal(t, afterOK, afterErr)
	})

	t.Run("without database", func(t *testing.T) {
		// --- Given ---
		s := &server{}
		logs := captureLog(t)

		// --- When ---
		resp, err := s.GetMessageHistory(
			context.Background(),
			&messagestore.GetMessageHistoryRequest{UserId1: "a", UserId2: "b"},
		)

		// --- Then ---
		assert.NoError(t, err)
		assert.NotNil(t, resp)
		assert.NotNil(t, resp.Messages)
		assert.Len(t, 0, resp.Messages)
		assert.Contain(t, "Database not available", logs.String())
	})
}

func Test_server_StoreMessage(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		ts := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
		mck.ExpectExec(regexp.QuoteMeta("INSERT INTO messages")).
			WithArgs("m1", "alice", "bob", "hi", ts, recentArg{}).
			WillReturnResult(sqlmock.NewResult(1, 1))
		req := &messagestore.StoreMessageRequest{
			MessageId: "m1", SenderId: "alice", RecipientId: "bob",
			Content: "hi", Timestamp: timestamppb.New(ts),
		}

		// --- When ---
		resp, err := s.StoreMessage(context.Background(), req)

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, resp.Success)
		assert.Equal(t, "", resp.Error)
	})

	// The chat service stores each message over gRPC and also publishes it to
	// chat.messages.<recipient> and chat.messages.<sender>, both of which
	// this service consumes. Inserts must therefore be idempotent on
	// message_id.
	t.Run("is idempotent", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		insert := regexp.QuoteMeta("ON CONFLICT (message_id) DO NOTHING")
		mck.ExpectExec(insert).WillReturnResult(sqlmock.NewResult(1, 1))
		mck.ExpectExec(insert).WillReturnResult(sqlmock.NewResult(0, 0))
		req := &messagestore.StoreMessageRequest{
			MessageId: "m1", Timestamp: timestamppb.Now(),
		}

		for i := 0; i < 2; i++ {
			// --- When ---
			resp, err := s.StoreMessage(context.Background(), req)

			// --- Then ---
			assert.NoError(t, err, "attempt %d", i+1)
			assert.True(t, resp.Success, "attempt %d", i+1)
		}
	})

	t.Run("database error", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		errDB := errors.New("connection reset")
		mck.ExpectExec(regexp.QuoteMeta("INSERT INTO messages")).
			WillReturnError(errDB)
		logs := captureLog(t)
		req := &messagestore.StoreMessageRequest{
			MessageId: "m1", Timestamp: timestamppb.Now(),
		}

		// --- When ---
		resp, err := s.StoreMessage(context.Background(), req)

		// --- Then ---
		assert.ErrorIs(t, errDB, err)
		assert.False(t, resp.Success)
		assert.Equal(t, "connection reset", resp.Error)
		assert.Contain(t,
			"Failed to store message in database: connection reset", logs.String())
	})

	t.Run("without database", func(t *testing.T) {
		// --- Given ---
		s := &server{}
		logs := captureLog(t)
		req := &messagestore.StoreMessageRequest{
			MessageId: "m1", SenderId: "alice", RecipientId: "bob", Content: "hi",
		}

		// --- When ---
		resp, err := s.StoreMessage(context.Background(), req)

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, resp.Success)
		assert.Equal(t, "", resp.Error)
		assert.Contain(t,
			"Database not available, message not persisted: hi from alice to bob",
			logs.String())
	})
}

func Test_server_DeleteMessage_tabular(t *testing.T) {
	tt := []struct {
		testN string

		userID      string
		result      driver.Result
		execErr     error
		wantSuccess bool
		wantError   string
		wantErr     bool
	}{
		{
			"own message deleted",
			"alice", sqlmock.NewResult(0, 1), nil,
			true, "", false,
		},
		{
			"not found or not owner",
			"alice", sqlmock.NewResult(0, 0), nil,
			false, "Message not found or not authorized to delete", false,
		},
		{
			"someone else's message is not deleted",
			"mallory", sqlmock.NewResult(0, 0), nil,
			false, "Message not found or not authorized to delete", false,
		},
		{
			"more than one row affected is still a success",
			"alice", sqlmock.NewResult(0, 2), nil,
			true, "", false,
		},
		{
			"database error",
			"alice", nil, errors.New("db down"),
			false, "db down", true,
		},
		{
			"rows affected error",
			"alice", sqlmock.NewErrorResult(errors.New("no rows info")), nil,
			false, "no rows info", true,
		},
	}
	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			s, mck := newMockDB(t)
			exp := mck.ExpectExec(regexp.QuoteMeta(
				"DELETE FROM messages WHERE message_id = $1 AND sender_id = $2",
			)).WithArgs("m1", tc.userID)
			if tc.execErr != nil {
				exp.WillReturnError(tc.execErr)
			} else {
				exp.WillReturnResult(tc.result)
			}
			req := &messagestore.DeleteMessageRequest{
				MessageId: "m1", UserId: tc.userID,
			}

			// --- When ---
			resp, err := s.DeleteMessage(context.Background(), req)

			// --- Then ---
			assert.Equal(t, tc.wantErr, err != nil)
			assert.Equal(t, tc.wantSuccess, resp.Success)
			assert.Equal(t, tc.wantError, resp.Error)
		})
	}
}

func Test_server_DeleteMessage(t *testing.T) {
	t.Run("returns the database error", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		errDB := errors.New("db down")
		mck.ExpectExec(regexp.QuoteMeta("DELETE FROM messages")).
			WillReturnError(errDB)

		// --- When ---
		_, err := s.DeleteMessage(
			context.Background(),
			&messagestore.DeleteMessageRequest{MessageId: "m1", UserId: "a"},
		)

		// --- Then ---
		assert.ErrorIs(t, errDB, err)
	})

	t.Run("returns the rows affected error", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		errRows := errors.New("no rows info")
		mck.ExpectExec(regexp.QuoteMeta("DELETE FROM messages")).
			WillReturnResult(sqlmock.NewErrorResult(errRows))

		// --- When ---
		_, err := s.DeleteMessage(
			context.Background(),
			&messagestore.DeleteMessageRequest{MessageId: "m1", UserId: "a"},
		)

		// --- Then ---
		assert.ErrorIs(t, errRows, err)
	})

	t.Run("without database", func(t *testing.T) {
		// --- Given ---
		s := &server{}

		// --- When ---
		resp, err := s.DeleteMessage(
			context.Background(),
			&messagestore.DeleteMessageRequest{MessageId: "m1", UserId: "a"},
		)

		// --- Then ---
		assert.NoError(t, err)
		assert.False(t, resp.Success)
		assert.Equal(t, "Database not available", resp.Error)
	})
}
