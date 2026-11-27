package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/check"
	"github.com/ctx42/testing/pkg/mock"
	"github.com/ctx42/testing/pkg/must"
	"github.com/ctx42/testing/pkg/tester"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	presence "kubechat/proto/presence"
)

const statusSubject = "users.status"

// publishedMsg is a message captured by [recordingPublisher].
type publishedMsg struct {
	subject string
	data    []byte
}

// recordingPublisher is a [publisher] which records every published message.
// It is safe for concurrent use.
type recordingPublisher struct {
	mx        sync.Mutex
	published []publishedMsg
}

func (p *recordingPublisher) Publish(subject string, data []byte) error {
	p.mx.Lock()
	defer p.mx.Unlock()
	p.published = append(p.published, publishedMsg{subject, data})
	return nil
}

// messages returns a copy of the messages published so far.
func (p *recordingPublisher) messages() []publishedMsg {
	p.mx.Lock()
	defer p.mx.Unlock()
	return slices.Clone(p.published)
}

// events decodes all published messages as status events.
func (p *recordingPublisher) events(t *testing.T) []*presence.UserStatusEvent {
	t.Helper()
	var ret []*presence.UserStatusEvent
	for _, msg := range p.messages() {
		assert.Equal(t, statusSubject, msg.subject)
		ev := &presence.UserStatusEvent{}
		assert.NoError(t, json.Unmarshal(msg.data, ev))
		ret = append(ret, ev)
	}
	return ret
}

var _ publisher = (*recordingPublisher)(nil)

// publisherMock is a mock of [publisher].
type publisherMock struct{ *mock.Mock }

func newPublisherMock(t tester.T) *publisherMock {
	t.Helper()
	return &publisherMock{mock.NewMock(t)}
}

func (m *publisherMock) Publish(subject string, data []byte) error {
	return m.Called(subject, data).Error(0)
}

var _ publisher = (*publisherMock)(nil)

func newRedisClientFor(t *testing.T, mr *miniredis.Miniredis) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{
		Addr:        mr.Addr(),
		MaxRetries:  -1,
		DialTimeout: 200 * time.Millisecond,
	})
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func newTestServer(t *testing.T) (*server, *miniredis.Miniredis, *recordingPublisher) {
	t.Helper()
	mr := miniredis.RunT(t)
	pub := &recordingPublisher{}
	return &server{redisClient: newRedisClientFor(t, mr), natsConn: pub}, mr, pub
}

func setOnline(t *testing.T, s *server, userID string) {
	t.Helper()
	_, err := s.SetUserOnline(context.Background(), &presence.SetUserOnlineRequest{UserId: userID})
	assert.NoError(t, err, "SetUserOnline(%q)", userID)
}

func setOffline(t *testing.T, s *server, userID string) {
	t.Helper()
	_, err := s.SetUserOffline(context.Background(), &presence.SetUserOfflineRequest{UserId: userID})
	assert.NoError(t, err, "SetUserOffline(%q)", userID)
}

func onlineUsers(t *testing.T, s *server) []string {
	t.Helper()
	resp, err := s.GetOnlineUsers(context.Background(), &presence.GetOnlineUsersRequest{})
	assert.NoError(t, err)
	ret := slices.Clone(resp.UserIds)
	slices.Sort(ret)
	return ret
}

func statusKey(userID string) string { return "presence:status:" + userID }

// lastSeen parses the last_seen field stored in Redis for userID.
func lastSeen(t *testing.T, mr *miniredis.Miniredis, userID string) time.Time {
	t.Helper()
	return must.Value(time.Parse(time.RFC3339, mr.HGet(statusKey(userID), "last_seen")))
}

// wantEventJSON returns the JSON of an online status event.
func wantEventJSON(userID string, ts *timestamppb.Timestamp) string {
	tsJSON := fmt.Sprintf(`"seconds":%d`, ts.GetSeconds())
	if ts.GetNanos() != 0 {
		tsJSON += fmt.Sprintf(`,"nanos":%d`, ts.GetNanos())
	}
	id := string(must.Value(json.Marshal(userID)))
	return fmt.Sprintf(`{"user_id":%s,"online":true,"timestamp":{%s}}`, id, tsJSON)
}

// redisFailure describes a way to make Redis fail.
type redisFailure struct {
	name   string
	inject func(t *testing.T, mr *miniredis.Miniredis) context.Context
	check  func(t *testing.T, err error)
}

func redisFailures() []redisFailure {
	return []redisFailure{
		{
			name: "server returns error",
			inject: func(t *testing.T, mr *miniredis.Miniredis) context.Context {
				mr.SetError("boom")
				return context.Background()
			},
			check: func(t *testing.T, err error) { assert.ErrorContain(t, "boom", err) },
		},
		{
			name: "server closed",
			inject: func(t *testing.T, mr *miniredis.Miniredis) context.Context {
				mr.Close()
				return context.Background()
			},
			check: func(t *testing.T, err error) { assert.Error(t, err) },
		},
		{
			name: "context canceled",
			inject: func(t *testing.T, mr *miniredis.Miniredis) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			check: func(t *testing.T, err error) { assert.ErrorIs(t, context.Canceled, err) },
		},
	}
}

func Test_server_SetUserOnline(t *testing.T) {
	t.Run("stores state and publishes event", func(t *testing.T) {
		// --- Given ---
		s, mr, pub := newTestServer(t)

		// --- When ---
		resp, err := s.SetUserOnline(context.Background(), &presence.SetUserOnlineRequest{UserId: "alice"})

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, resp.Success)
		assert.Equal(t, "User set to online", resp.Message)

		ok, _ := mr.SIsMember(onlineUsersKey, "alice")
		assert.True(t, ok, "alice not in online set")
		assert.Equal(t, "1", mr.HGet("presence:status:alice", "online"))

		msgs := pub.messages()
		if assert.Len(t, 1, msgs) {
			assert.Equal(t, statusSubject, msgs[0].subject)
			var event presence.UserStatusEvent
			assert.NoError(t, json.Unmarshal(msgs[0].data, &event))
			assert.Equal(t, "alice", event.UserId)
			assert.True(t, event.Online)
			assert.NotNil(t, event.Timestamp)
		}
	})

	t.Run("status hash holds exactly online and last_seen", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)

		// --- When ---
		setOnline(t, s, "alice")

		// --- Then ---
		keys := must.Value(mr.HKeys(statusKey("alice")))
		slices.Sort(keys)
		assert.Equal(t, []string{"last_seen", "online"}, keys)
		assert.Equal(t, []string{onlineUsersKey, statusKey("alice")}, sortedKeys(mr))
	})

	t.Run("last_seen is a recent RFC3339 time", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)

		// --- When ---
		setOnline(t, s, "alice")

		// --- Then ---
		assert.Recent(t, lastSeen(t, mr, "alice"), check.WithRecent(time.Minute))
	})

	t.Run("event payload JSON", func(t *testing.T) {
		// --- Given ---
		s, _, pub := newTestServer(t)

		// --- When ---
		setOnline(t, s, "alice")

		// --- Then ---
		msgs := pub.messages()
		if assert.Len(t, 1, msgs) {
			events := pub.events(t)
			assert.JSON(t, wantEventJSON("alice", events[0].Timestamp), msgs[0].data)
		}
	})

	t.Run("event timestamp is recent and matches last_seen", func(t *testing.T) {
		// --- Given ---
		s, mr, pub := newTestServer(t)

		// --- When ---
		setOnline(t, s, "alice")

		// --- Then ---
		events := pub.events(t)
		if assert.Len(t, 1, events) {
			ts := events[0].Timestamp.AsTime()
			assert.Recent(t, ts, check.WithRecent(time.Minute))
			assert.Time(t, ts.Truncate(time.Second), lastSeen(t, mr, "alice"))
		}
	})

	t.Run("calling twice is idempotent for the online set", func(t *testing.T) {
		// --- Given ---
		s, mr, pub := newTestServer(t)

		// --- When ---
		setOnline(t, s, "alice")
		setOnline(t, s, "alice")

		// --- Then ---
		members := must.Value(mr.SMembers(onlineUsersKey))
		assert.Equal(t, []string{"alice"}, members)
		assert.Equal(t, "1", mr.HGet(statusKey("alice"), "online"))
		events := pub.events(t)
		if assert.Len(t, 2, events) {
			assert.True(t, events[0].Online)
			assert.True(t, events[1].Online)
		}
	})

	t.Run("users are independent", func(t *testing.T) {
		// --- Given ---
		s, mr, pub := newTestServer(t)

		// --- When ---
		setOnline(t, s, "alice")
		setOnline(t, s, "bob")

		// --- Then ---
		assert.Equal(t, []string{"alice", "bob"}, onlineUsers(t, s))
		assert.Equal(t, "1", mr.HGet(statusKey("alice"), "online"))
		assert.Equal(t, "1", mr.HGet(statusKey("bob"), "online"))
		events := pub.events(t)
		if assert.Len(t, 2, events) {
			assert.Equal(t, "alice", events[0].UserId)
			assert.Equal(t, "bob", events[1].UserId)
		}
	})

	t.Run("back online after offline", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)
		setOnline(t, s, "alice")
		setOffline(t, s, "alice")

		// --- When ---
		setOnline(t, s, "alice")

		// --- Then ---
		assert.Equal(t, []string{"alice"}, onlineUsers(t, s))
		assert.Equal(t, "1", mr.HGet(statusKey("alice"), "online"))
	})

	t.Run("publish failure does not fail the call", func(t *testing.T) {
		// --- Given ---
		mr := miniredis.RunT(t)
		pub := newPublisherMock(t)
		pub.On("Publish", statusSubject, mock.Any).Return(errors.New("nats down")).Once()
		s := &server{redisClient: newRedisClientFor(t, mr), natsConn: pub}

		// --- When ---
		resp, err := s.SetUserOnline(context.Background(), &presence.SetUserOnlineRequest{UserId: "alice"})

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, resp.Success)
		ok, _ := mr.SIsMember(onlineUsersKey, "alice")
		assert.True(t, ok)
		assert.Equal(t, "1", mr.HGet(statusKey("alice"), "online"))
	})
}

func sortedKeys(mr *miniredis.Miniredis) []string {
	keys := mr.Keys()
	slices.Sort(keys)
	return keys
}

func Test_server_SetUserOnline_userIDs_tabular(t *testing.T) {
	tests := []struct {
		testN string

		userID string
	}{
		{"plain", "alice"},
		{"with colons", "org:team:alice"},
		{"with spaces", "alice smith"},
		{"unicode", "żółw-\U0001F422"},
		{"numeric", "12345"},
		{"very long", fmt.Sprintf("%0512d", 7)},
	}

	for _, tc := range tests {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			s, mr, pub := newTestServer(t)

			// --- When ---
			setOnline(t, s, tc.userID)

			// --- Then ---
			assert.Equal(t, []string{tc.userID}, onlineUsers(t, s))
			assert.Equal(t, "1", mr.HGet(statusKey(tc.userID), "online"))
			events := pub.events(t)
			if assert.Len(t, 1, events) {
				assert.Equal(t, tc.userID, events[0].UserId)
			}
		})
	}
}

func Test_server_SetUserOnline_redis_failures_tabular(t *testing.T) {
	for _, tc := range redisFailures() {
		t.Run(tc.name, func(t *testing.T) {
			// --- Given ---
			mr := miniredis.RunT(t)
			pub := newPublisherMock(t) // Any Publish call fails the test.
			s := &server{redisClient: newRedisClientFor(t, mr), natsConn: pub}
			ctx := tc.inject(t, mr)

			// --- When ---
			resp, err := s.SetUserOnline(ctx, &presence.SetUserOnlineRequest{UserId: "alice"})

			// --- Then ---
			tc.check(t, err)
			assert.Nil(t, resp)
			assert.True(t, pub.AssertCallCount("Publish", 0))
		})
	}
}

func Test_server_SetUserOffline(t *testing.T) {
	t.Run("removes from online set and publishes event", func(t *testing.T) {
		// --- Given ---
		s, mr, pub := newTestServer(t)
		setOnline(t, s, "alice")

		// --- When ---
		setOffline(t, s, "alice")

		// --- Then ---
		ok, _ := mr.SIsMember(onlineUsersKey, "alice")
		assert.False(t, ok, "alice still in online set")

		msgs := pub.messages()
		if assert.Len(t, 2, msgs) {
			var event presence.UserStatusEvent
			assert.NoError(t, json.Unmarshal(msgs[len(msgs)-1].data, &event))
			assert.Equal(t, "alice", event.UserId)
			assert.False(t, event.Online)
		}
	})

	t.Run("response", func(t *testing.T) {
		// --- Given ---
		s, _, _ := newTestServer(t)

		// --- When ---
		resp, err := s.SetUserOffline(context.Background(), &presence.SetUserOfflineRequest{UserId: "alice"})

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, resp.Success)
		assert.Equal(t, "User set to offline", resp.Message)
	})

	t.Run("status hash is updated", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)
		setOnline(t, s, "alice")

		// --- When ---
		setOffline(t, s, "alice")

		// --- Then ---
		assert.Equal(t, "0", mr.HGet(statusKey("alice"), "online"))
		keys := must.Value(mr.HKeys(statusKey("alice")))
		slices.Sort(keys)
		assert.Equal(t, []string{"last_seen", "online"}, keys)
		assert.Recent(t, lastSeen(t, mr, "alice"), check.WithRecent(time.Minute))
	})

	t.Run("event payload", func(t *testing.T) {
		// --- Given ---
		s, _, pub := newTestServer(t)

		// --- When ---
		setOffline(t, s, "alice")

		// --- Then ---
		events := pub.events(t)
		if assert.Len(t, 1, events) {
			assert.Equal(t, "alice", events[0].UserId)
			assert.False(t, events[0].Online)
			assert.NotNil(t, events[0].Timestamp)
			assert.Recent(t, events[0].Timestamp.AsTime(), check.WithRecent(time.Minute))
		}
	})

	t.Run("event timestamp matches last_seen", func(t *testing.T) {
		// --- Given ---
		s, mr, pub := newTestServer(t)

		// --- When ---
		setOffline(t, s, "alice")

		// --- Then ---
		events := pub.events(t)
		if assert.Len(t, 1, events) {
			ts := events[0].Timestamp.AsTime()
			assert.Time(t, ts.Truncate(time.Second), lastSeen(t, mr, "alice"))
		}
	})

	t.Run("user that was never online", func(t *testing.T) {
		// --- Given ---
		s, mr, pub := newTestServer(t)

		// --- When ---
		setOffline(t, s, "ghost")

		// --- Then ---
		assert.Empty(t, onlineUsers(t, s))
		assert.Equal(t, "0", mr.HGet(statusKey("ghost"), "online"))
		events := pub.events(t)
		if assert.Len(t, 1, events) {
			assert.Equal(t, "ghost", events[0].UserId)
			assert.False(t, events[0].Online)
		}
	})

	t.Run("calling twice is idempotent", func(t *testing.T) {
		// --- Given ---
		s, mr, pub := newTestServer(t)
		setOnline(t, s, "alice")

		// --- When ---
		setOffline(t, s, "alice")
		setOffline(t, s, "alice")

		// --- Then ---
		assert.Empty(t, onlineUsers(t, s))
		assert.Equal(t, "0", mr.HGet(statusKey("alice"), "online"))
		events := pub.events(t)
		if assert.Len(t, 3, events) {
			assert.True(t, events[0].Online)
			assert.False(t, events[1].Online)
			assert.False(t, events[2].Online)
		}
	})

	t.Run("does not affect other users", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)
		setOnline(t, s, "alice")
		setOnline(t, s, "bob")

		// --- When ---
		setOffline(t, s, "alice")

		// --- Then ---
		assert.Equal(t, []string{"bob"}, onlineUsers(t, s))
		assert.Equal(t, "1", mr.HGet(statusKey("bob"), "online"))
	})

	t.Run("publish failure does not fail the call", func(t *testing.T) {
		// --- Given ---
		mr := miniredis.RunT(t)
		pub := newPublisherMock(t)
		pub.On("Publish", statusSubject, mock.Any).Return(errors.New("nats down")).Once()
		s := &server{redisClient: newRedisClientFor(t, mr), natsConn: pub}
		must.Value(mr.SAdd(onlineUsersKey, "alice"))

		// --- When ---
		resp, err := s.SetUserOffline(context.Background(), &presence.SetUserOfflineRequest{UserId: "alice"})

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, resp.Success)
		ok, _ := mr.SIsMember(onlineUsersKey, "alice")
		assert.False(t, ok)
		assert.Equal(t, "0", mr.HGet(statusKey("alice"), "online"))
	})
}

func Test_server_SetUserOffline_redis_failures_tabular(t *testing.T) {
	for _, tc := range redisFailures() {
		t.Run(tc.name, func(t *testing.T) {
			// --- Given ---
			mr := miniredis.RunT(t)
			must.Value(mr.SAdd(onlineUsersKey, "alice"))
			pub := newPublisherMock(t) // Any Publish call fails the test.
			s := &server{redisClient: newRedisClientFor(t, mr), natsConn: pub}
			ctx := tc.inject(t, mr)

			// --- When ---
			resp, err := s.SetUserOffline(ctx, &presence.SetUserOfflineRequest{UserId: "alice"})

			// --- Then ---
			tc.check(t, err)
			assert.Nil(t, resp)
			assert.True(t, pub.AssertCallCount("Publish", 0))
		})
	}

	t.Run("state is untouched after failure", func(t *testing.T) {
		// --- Given ---
		mr := miniredis.RunT(t)
		must.Value(mr.SAdd(onlineUsersKey, "alice"))
		s := &server{redisClient: newRedisClientFor(t, mr), natsConn: newPublisherMock(t)}
		mr.SetError("boom")

		// --- When ---
		_, err := s.SetUserOffline(context.Background(), &presence.SetUserOfflineRequest{UserId: "alice"})

		// --- Then ---
		assert.Error(t, err)
		mr.SetError("")
		ok, _ := mr.SIsMember(onlineUsersKey, "alice")
		assert.True(t, ok)
	})
}

func Test_server_GetUserStatus(t *testing.T) {
	t.Run("online offline and unknown users", func(t *testing.T) {
		// --- Given ---
		s, _, _ := newTestServer(t)
		setOnline(t, s, "alice")
		setOnline(t, s, "bob")
		setOffline(t, s, "bob")

		tests := []struct {
			userID     string
			wantOnline bool
		}{
			{"alice", true},
			{"bob", false},
			{"carol", false}, // never seen
		}

		for _, tc := range tests {
			t.Run(tc.userID, func(t *testing.T) {
				// --- When ---
				resp, err := s.GetUserStatus(context.Background(), &presence.GetUserStatusRequest{UserId: tc.userID})

				// --- Then ---
				assert.NoError(t, err)
				assert.Equal(t, tc.userID, resp.UserId)
				assert.Equal(t, tc.wantOnline, resp.Online)
				assert.NotNil(t, resp.LastSeen, "missing last_seen")
				have := resp.LastSeen.AsTime()
				assert.BeforeOrEqual(t, time.Now(), have, "last_seen is in the future")
				assert.Recent(t, have, check.WithRecent(time.Minute))
			})
		}
	})

	t.Run("last_seen comes from Redis", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)
		mr.HSet(statusKey("alice"), "online", "1", "last_seen", "2024-01-02T03:04:05Z")

		// --- When ---
		resp, err := s.GetUserStatus(context.Background(), &presence.GetUserStatusRequest{UserId: "alice"})

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, resp.Online)
		assert.Time(t, time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), resp.LastSeen.AsTime())
	})

	t.Run("last_seen with zone offset", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)
		mr.HSet(statusKey("alice"), "online", "0", "last_seen", "2024-01-02T05:04:05+02:00")

		// --- When ---
		resp, err := s.GetUserStatus(context.Background(), &presence.GetUserStatusRequest{UserId: "alice"})

		// --- Then ---
		assert.NoError(t, err)
		assert.False(t, resp.Online)
		assert.Time(t, time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), resp.LastSeen.AsTime())
	})

	t.Run("last_seen matches the one stored by SetUserOnline", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)
		setOnline(t, s, "alice")

		// --- When ---
		resp, err := s.GetUserStatus(context.Background(), &presence.GetUserStatusRequest{UserId: "alice"})

		// --- Then ---
		assert.NoError(t, err)
		assert.Time(t, lastSeen(t, mr, "alice"), resp.LastSeen.AsTime())
	})

	t.Run("hash without online field means offline", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)
		mr.HSet(statusKey("alice"), "last_seen", "2024-01-02T03:04:05Z")

		// --- When ---
		resp, err := s.GetUserStatus(context.Background(), &presence.GetUserStatusRequest{UserId: "alice"})

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "alice", resp.UserId)
		assert.False(t, resp.Online)
		assert.Time(t, time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), resp.LastSeen.AsTime())
	})

	t.Run("online flag set but last_seen unparsable", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)
		mr.HSet(statusKey("alice"), "online", "1", "last_seen", "yesterday")

		// --- When ---
		resp, err := s.GetUserStatus(context.Background(), &presence.GetUserStatusRequest{UserId: "alice"})

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "alice", resp.UserId)
		assert.True(t, resp.Online)
		assert.NotNil(t, resp.LastSeen)
	})

	t.Run("status of user reflects latest transition", func(t *testing.T) {
		// --- Given ---
		s, _, _ := newTestServer(t)
		req := &presence.GetUserStatusRequest{UserId: "alice"}

		// --- When ---
		setOnline(t, s, "alice")
		online, err1 := s.GetUserStatus(context.Background(), req)
		setOffline(t, s, "alice")
		offline, err2 := s.GetUserStatus(context.Background(), req)
		setOnline(t, s, "alice")
		again, err3 := s.GetUserStatus(context.Background(), req)

		// --- Then ---
		assert.NoError(t, err1)
		assert.NoError(t, err2)
		assert.NoError(t, err3)
		assert.True(t, online.Online)
		assert.False(t, offline.Online)
		assert.True(t, again.Online)
	})
}

func Test_server_GetOnlineUsers(t *testing.T) {
	t.Run("nobody online", func(t *testing.T) {
		// --- Given ---
		s, _, _ := newTestServer(t)

		// --- When ---
		resp, err := s.GetOnlineUsers(context.Background(), &presence.GetOnlineUsersRequest{})

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 0, resp.UserIds)
	})

	t.Run("one user", func(t *testing.T) {
		// --- Given ---
		s, _, _ := newTestServer(t)
		setOnline(t, s, "alice")

		// --- When ---
		have := onlineUsers(t, s)

		// --- Then ---
		assert.Equal(t, []string{"alice"}, have)
	})

	t.Run("many users", func(t *testing.T) {
		// --- Given ---
		s, _, _ := newTestServer(t)
		var want []string
		for i := range 25 {
			id := fmt.Sprintf("user-%02d", i)
			want = append(want, id)
			setOnline(t, s, id)
		}

		// --- When ---
		have := onlineUsers(t, s)

		// --- Then ---
		assert.Equal(t, want, have)
	})

	t.Run("online offline and duplicates", func(t *testing.T) {
		// --- Given ---
		s, _, _ := newTestServer(t)
		setOnline(t, s, "alice")
		setOnline(t, s, "bob")
		setOnline(t, s, "carol")
		setOnline(t, s, "alice") // idempotent
		setOffline(t, s, "carol")

		// --- When ---
		have := onlineUsers(t, s)

		// --- Then ---
		assert.Equal(t, []string{"alice", "bob"}, have)
	})

	t.Run("everybody went offline", func(t *testing.T) {
		// --- Given ---
		s, _, _ := newTestServer(t)
		setOnline(t, s, "alice")
		setOnline(t, s, "bob")
		setOffline(t, s, "alice")
		setOffline(t, s, "bob")

		// --- When ---
		resp, err := s.GetOnlineUsers(context.Background(), &presence.GetOnlineUsersRequest{})

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 0, resp.UserIds)
	})

	t.Run("reads set written directly to Redis", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)
		must.Value(mr.SAdd(onlineUsersKey, "x", "y"))

		// --- When ---
		have := onlineUsers(t, s)

		// --- Then ---
		assert.Equal(t, []string{"x", "y"}, have)
	})
}

func Test_server_GetOnlineUsers_redis_failures_tabular(t *testing.T) {
	for _, tc := range redisFailures() {
		t.Run(tc.name, func(t *testing.T) {
			// --- Given ---
			mr := miniredis.RunT(t)
			s := &server{redisClient: newRedisClientFor(t, mr), natsConn: newPublisherMock(t)}
			ctx := tc.inject(t, mr)

			// --- When ---
			resp, err := s.GetOnlineUsers(ctx, &presence.GetOnlineUsersRequest{})

			// --- Then ---
			tc.check(t, err)
			assert.Nil(t, resp)
		})
	}
}

func Test_server_redis_unavailable(t *testing.T) {
	// --- Given ---
	s, mr, pub := newTestServer(t)
	mr.Close()

	// --- When ---
	_, errOnline := s.SetUserOnline(context.Background(), &presence.SetUserOnlineRequest{UserId: "alice"})
	_, errUsers := s.GetOnlineUsers(context.Background(), &presence.GetOnlineUsersRequest{})

	// --- Then ---
	assert.Error(t, errOnline, "SetUserOnline: expected error when redis is down")
	assert.Len(t, 0, pub.messages(), "status event published even though redis write failed")
	assert.Error(t, errUsers, "GetOnlineUsers: expected error when redis is down")
}

func Test_server_concurrent_use(t *testing.T) {
	// --- Given ---
	s, _, pub := newTestServer(t)
	const users = 40
	errs := make([]error, users)
	var wg sync.WaitGroup

	// --- When ---
	for i := range users {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("user-%02d", i)
			_, errs[i] = s.SetUserOnline(context.Background(), &presence.SetUserOnlineRequest{UserId: id})
		}()
	}
	wg.Wait()

	// --- Then ---
	for i, err := range errs {
		assert.NoError(t, err, "user %d", i)
	}
	assert.Len(t, users, onlineUsers(t, s))
	assert.Len(t, users, pub.messages())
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
			config{natsURL: "nats://127.0.0.1:4222", redisAddr: "localhost:6379"},
		},
		{
			"all set",
			map[string]string{"NATS_URL": "nats://nats:4222", "REDIS_ADDR": "redis:6379"},
			config{natsURL: "nats://nats:4222", redisAddr: "redis:6379"},
		},
		{
			"only NATS URL",
			map[string]string{"NATS_URL": "nats://nats:4222"},
			config{natsURL: "nats://nats:4222", redisAddr: "localhost:6379"},
		},
		{
			"only Redis address",
			map[string]string{"REDIS_ADDR": "redis:6379"},
			config{natsURL: "nats://127.0.0.1:4222", redisAddr: "redis:6379"},
		},
		{
			"empty values are treated as unset",
			map[string]string{"NATS_URL": "", "REDIS_ADDR": ""},
			config{natsURL: "nats://127.0.0.1:4222", redisAddr: "localhost:6379"},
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
	t.Setenv("NATS_URL", "nats://env:4222")
	t.Setenv("REDIS_ADDR", "env-redis:1")

	// --- When ---
	have := loadConfig(os.Getenv)

	// --- Then ---
	assert.Equal(t, "nats://env:4222", have.natsURL)
	assert.Equal(t, "env-redis:1", have.redisAddr)
}

func Test_newRedisClient(t *testing.T) {
	t.Run("connects", func(t *testing.T) {
		// --- Given ---
		mr := miniredis.RunT(t)

		// --- When ---
		rdb, err := newRedisClient(context.Background(), mr.Addr())

		// --- Then ---
		assert.NoError(t, err)
		assert.NotNil(t, rdb)
		defer rdb.Close()
		assert.NoError(t, rdb.Set(context.Background(), "k", "v", 0).Err())
		got, _ := mr.Get("k")
		assert.Equal(t, "v", got)
	})

	t.Run("server is down", func(t *testing.T) {
		// --- Given ---
		mr := miniredis.RunT(t)
		addr := mr.Addr()
		mr.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// --- When ---
		rdb, err := newRedisClient(ctx, addr)

		// --- Then ---
		assert.Error(t, err)
		assert.Nil(t, rdb)
	})

	t.Run("context canceled", func(t *testing.T) {
		// --- Given ---
		mr := miniredis.RunT(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		// --- When ---
		rdb, err := newRedisClient(ctx, mr.Addr())

		// --- Then ---
		assert.ErrorIs(t, context.Canceled, err)
		assert.Nil(t, rdb)
	})
}

// startPresenceServer serves a presence gRPC server on an in-memory listener
// and returns a client connected to it.
func startPresenceServer(t *testing.T, s *server) presence.PresenceServiceClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := newGRPCServer(s.redisClient, s.natsConn)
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
	return presence.NewPresenceServiceClient(conn)
}

func Test_newGRPCServer(t *testing.T) {
	t.Run("registers presence service", func(t *testing.T) {
		// --- When ---
		gs := newGRPCServer(nil, &recordingPublisher{})

		// --- Then ---
		info := gs.GetServiceInfo()
		assert.Len(t, 1, info)
		svc, _ := assert.HasKey(t, "presence.PresenceService", info)
		var methods []string
		for _, m := range svc.Methods {
			methods = append(methods, m.Name)
		}
		slices.Sort(methods)
		assert.Equal(t, []string{"GetOnlineUsers", "GetUserStatus", "SetUserOffline", "SetUserOnline"}, methods)
	})

	t.Run("full lifecycle over gRPC", func(t *testing.T) {
		// --- Given ---
		s, mr, pub := newTestServer(t)
		client := startPresenceServer(t, s)
		ctx := context.Background()

		// --- When ---
		onResp, onErr := client.SetUserOnline(ctx, &presence.SetUserOnlineRequest{UserId: "alice"})
		users, usersErr := client.GetOnlineUsers(ctx, &presence.GetOnlineUsersRequest{})
		status, statusErr := client.GetUserStatus(ctx, &presence.GetUserStatusRequest{UserId: "alice"})
		offResp, offErr := client.SetUserOffline(ctx, &presence.SetUserOfflineRequest{UserId: "alice"})
		usersAfter, usersAfterErr := client.GetOnlineUsers(ctx, &presence.GetOnlineUsersRequest{})

		// --- Then ---
		assert.NoError(t, onErr)
		assert.NoError(t, usersErr)
		assert.NoError(t, statusErr)
		assert.NoError(t, offErr)
		assert.NoError(t, usersAfterErr)
		assert.True(t, onResp.GetSuccess())
		assert.Equal(t, []string{"alice"}, users.GetUserIds())
		assert.True(t, status.GetOnline())
		assert.True(t, offResp.GetSuccess())
		assert.Empty(t, usersAfter.GetUserIds())
		assert.Equal(t, "0", mr.HGet(statusKey("alice"), "online"))
		assert.Len(t, 2, pub.messages())
	})

	t.Run("redis failure is reported to the client", func(t *testing.T) {
		// --- Given ---
		s, mr, _ := newTestServer(t)
		client := startPresenceServer(t, s)
		mr.SetError("boom")

		// --- When ---
		resp, err := client.SetUserOnline(context.Background(), &presence.SetUserOnlineRequest{UserId: "alice"})

		// --- Then ---
		assert.ErrorContain(t, "boom", err)
		assert.Nil(t, resp)
	})
}
