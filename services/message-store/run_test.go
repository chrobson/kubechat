package main

import (
	"context"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/mock"
	"github.com/ctx42/testing/pkg/must"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	messagestore "kubechat/proto/messagestore"
)

// runner is a running service instance.
type runner struct {
	client messagestore.MessageStoreServiceClient
	cancel context.CancelFunc
	done   chan struct{} // Closed when run returns.
	err    error         // Error returned by run, valid after done is closed.
}

// startRun runs the service on an in-memory listener and returns a runner
// with a gRPC client connected to it. The service is stopped at the end of
// the test.
func startRun(t *testing.T, s *server, nc subscriber) *runner {
	t.Helper()

	lis := bufconn.Listen(1 << 16)
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		r.err = run(ctx, lis, s.db, nc)
	}()

	conn := must.Value(grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	))
	t.Cleanup(func() {
		_ = conn.Close()
		cancel()
		assert.ChannelWillClose(t, "5s", r.done)
	})
	r.client = messagestore.NewMessageStoreServiceClient(conn)
	return r
}

func Test_run(t *testing.T) {
	t.Run("serves gRPC requests without database and NATS", func(t *testing.T) {
		// --- Given ---
		r := startRun(t, &server{}, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// --- When ---
		resp, err := r.client.StoreMessage(ctx, &messagestore.StoreMessageRequest{
			MessageId: "m1", Timestamp: timestamppb.Now(),
		})

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, resp.GetSuccess())
	})

	t.Run("serves requests backed by the database", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		ts := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
		mck.ExpectExec(regexp.QuoteMeta("INSERT INTO messages")).
			WithArgs("m1", "alice", "bob", "hi", ts, recentArg{}).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mck.ExpectQuery(regexp.QuoteMeta("FROM messages")).
			WithArgs("alice", "bob", int32(defaultHistoryLimit), int32(0)).
			WillReturnRows(sqlmock.NewRows(historyColumns).
				AddRow("m1", "alice", "bob", "hi", ts, ts))
		r := startRun(t, s, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// --- When ---
		stored, err0 := r.client.StoreMessage(ctx, &messagestore.StoreMessageRequest{
			MessageId: "m1", SenderId: "alice", RecipientId: "bob",
			Content: "hi", Timestamp: timestamppb.New(ts),
		})
		hist, err1 := r.client.GetMessageHistory(ctx,
			&messagestore.GetMessageHistoryRequest{UserId1: "alice", UserId2: "bob"})

		// --- Then ---
		assert.NoError(t, err0)
		assert.True(t, stored.GetSuccess())
		assert.NoError(t, err1)
		assert.Len(t, 1, hist.GetMessages())
		assert.Equal(t, "m1", hist.GetMessages()[0].GetMessageId())
		assert.Equal(t, "hi", hist.GetMessages()[0].GetContent())
		assert.Time(t, ts, hist.GetMessages()[0].GetTimestamp().AsTime())
	})

	t.Run("subscribes to NATS when a connection is given", func(t *testing.T) {
		// --- Given ---
		subscribed := make(chan struct{})
		mck := newSubscriberMock(t)
		mck.On("Subscribe", "chat.messages.*", mock.Any).
			Return(nil, nil).
			Once().
			Alter(func(mock.Arguments) { close(subscribed) })
		logs := captureLog(t)

		// --- When ---
		startRun(t, &server{}, mck)

		// --- Then ---
		assert.ChannelWillClose(t, "5s", subscribed)
		assert.Wait(t, "5s", func() bool {
			return strings.Contains(
				logs.String(), "Subscribed to chat messages from NATS",
			)
		})
	})

	t.Run("returns nil after the context is canceled", func(t *testing.T) {
		// --- Given ---
		r := startRun(t, &server{}, nil)
		ctx, cancelRPC := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelRPC()
		_, err := r.client.DeleteMessage(ctx, &messagestore.DeleteMessageRequest{})
		assert.NoError(t, err)

		// --- When ---
		r.cancel()

		// --- Then ---
		assert.ChannelWillClose(t, "5s", r.done)
		assert.NoError(t, r.err)
	})

	t.Run("returns nil when the context is canceled before serving", func(t *testing.T) {
		// --- Given ---
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		// The stop races with the start of Serve, repeat to see both orders.
		for range 500 {
			// --- When ---
			err := run(ctx, bufconn.Listen(1<<10), nil, nil)

			// --- Then ---
			if !assert.NoError(t, err) {
				break
			}
		}
	})

	t.Run("returns the listener error", func(t *testing.T) {
		// --- Given ---
		lis := bufconn.Listen(1 << 10)
		must.Nil(lis.Close())

		// --- When ---
		err := run(context.Background(), lis, nil, nil)

		// --- Then ---
		assert.Error(t, err)
	})
}
