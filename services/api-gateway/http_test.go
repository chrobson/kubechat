package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/check"
	"github.com/ctx42/testing/pkg/mock"
	"github.com/ctx42/testing/pkg/must"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	chat "kubechat/proto/chat"
	presence "kubechat/proto/presence"
	users "kubechat/proto/users"
)

// --- chat history --------------------------------------------------------

func Test_Gateway_handleGetChatHistory_tabular(t *testing.T) {
	history := &chat.GetMessageHistoryResponse{
		Messages: []*chat.Message{{MessageId: "m1", Content: "hi"}},
	}
	historyJSON := `{"messages":[{"message_id":"m1","content":"hi"}]}`

	tt := []struct {
		testN string

		method     string
		query      string
		wantReq    *chat.GetMessageHistoryRequest // nil: chat service must not be called
		chatErr    error
		wantStatus int
		wantBody   string
	}{
		{
			testN:      "participant as user1",
			method:     http.MethodGet,
			query:      "?user1=alice&user2=bob",
			wantReq:    &chat.GetMessageHistoryRequest{UserId1: "alice", UserId2: "bob", Limit: 50},
			wantStatus: http.StatusOK,
			wantBody:   historyJSON,
		},
		{
			testN:      "participant as user2",
			method:     http.MethodGet,
			query:      "?user1=bob&user2=alice",
			wantReq:    &chat.GetMessageHistoryRequest{UserId1: "bob", UserId2: "alice", Limit: 50},
			wantStatus: http.StatusOK,
			wantBody:   historyJSON,
		},
		{
			testN:      "chat with self",
			method:     http.MethodGet,
			query:      "?user1=alice&user2=alice",
			wantReq:    &chat.GetMessageHistoryRequest{UserId1: "alice", UserId2: "alice", Limit: 50},
			wantStatus: http.StatusOK,
			wantBody:   historyJSON,
		},
		{
			testN:      "not a participant",
			method:     http.MethodGet,
			query:      "?user1=bob&user2=carol",
			wantStatus: http.StatusForbidden,
			wantBody:   "Forbidden: You can only access your own chat history\n",
		},
		{
			testN:      "missing user2",
			method:     http.MethodGet,
			query:      "?user1=alice",
			wantStatus: http.StatusBadRequest,
			wantBody:   "Both user1 and user2 parameters required\n",
		},
		{
			testN:      "missing user1",
			method:     http.MethodGet,
			query:      "?user2=alice",
			wantStatus: http.StatusBadRequest,
			wantBody:   "Both user1 and user2 parameters required\n",
		},
		{
			testN:      "empty user1",
			method:     http.MethodGet,
			query:      "?user1=&user2=alice",
			wantStatus: http.StatusBadRequest,
			wantBody:   "Both user1 and user2 parameters required\n",
		},
		{
			testN:      "wrong method",
			method:     http.MethodPost,
			query:      "?user1=alice&user2=bob",
			wantStatus: http.StatusMethodNotAllowed,
			wantBody:   "Method not allowed\n",
		},
		{
			testN:      "invalid limit",
			method:     http.MethodGet,
			query:      "?user1=alice&user2=bob&limit=-1",
			wantStatus: http.StatusBadRequest,
			wantBody:   "invalid limit\n",
		},
		{
			testN:      "incomplete cursor",
			method:     http.MethodGet,
			query:      "?user1=alice&user2=bob&before_id=m9",
			wantStatus: http.StatusBadRequest,
			wantBody:   "before and before_id must be used together\n",
		},
		{
			testN:      "forbidden is checked before pagination",
			method:     http.MethodGet,
			query:      "?user1=bob&user2=carol&limit=abc",
			wantStatus: http.StatusForbidden,
			wantBody:   "Forbidden: You can only access your own chat history\n",
		},
		{
			testN:      "chat service error",
			method:     http.MethodGet,
			query:      "?user1=alice&user2=bob",
			wantReq:    &chat.GetMessageHistoryRequest{UserId1: "alice", UserId2: "bob", Limit: 50},
			chatErr:    errors.New("down"),
			wantStatus: http.StatusInternalServerError,
			wantBody:   "Failed to get chat history\n",
		},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			g := newTestGateway(t)
			if tc.wantReq != nil {
				resp := history
				if tc.chatErr != nil {
					resp = nil
				}
				g.chat.On("GetMessageHistory", mock.AnyCtx, protoEq(tc.wantReq)).
					Return(resp, tc.chatErr).Once()
			}

			req := httptest.NewRequest(tc.method, "/chat/history"+tc.query, nil)
			req.Header.Set("Authorization", "Bearer "+validToken(t, "alice"))
			rec := httptest.NewRecorder()

			// --- When ---
			g.authMiddleware(g.handleGetChatHistory)(rec, req)

			// --- Then ---
			assert.Equal(t, tc.wantStatus, rec.Code)
			if tc.wantStatus == http.StatusOK {
				assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
				assert.JSON(t, tc.wantBody, rec.Body.String())
			} else {
				assert.Equal(t, tc.wantBody, rec.Body.String())
			}
		})
	}
}

func Test_Gateway_handleGetChatHistory(t *testing.T) {
	t.Run("forwards cursor", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		want := &chat.GetMessageHistoryRequest{
			UserId1:       "alice",
			UserId2:       "bob",
			Limit:         20,
			LastMessageId: "m9",
			LastTimestamp: timestamppb.New(time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)),
		}
		g.chat.On("GetMessageHistory", mock.AnyCtx, protoEq(want)).
			Return(&chat.GetMessageHistoryResponse{}, nil).Once()

		target := "/chat/history?user1=alice&user2=bob&limit=20&before=2024-05-01T12:00:00Z&before_id=m9"
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer "+validToken(t, "alice"))
		rec := httptest.NewRecorder()

		// --- When ---
		g.authMiddleware(g.handleGetChatHistory)(rec, req)

		// --- Then ---
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.JSON(t, `{}`, rec.Body.String())
	})

	t.Run("passes the request context to the chat service", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)

		type ctxKey struct{}
		ctx := context.WithValue(context.Background(), ctxKey{}, "marker")
		fromRequest := mock.MatchBy(func(have context.Context) bool {
			return have.Value(ctxKey{}) == "marker"
		})
		want := &chat.GetMessageHistoryRequest{UserId1: "alice", UserId2: "bob", Limit: 50}
		g.chat.On("GetMessageHistory", fromRequest, protoEq(want)).
			Return(&chat.GetMessageHistoryResponse{}, nil).Once()

		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/chat/history?user1=alice&user2=bob", nil)
		req.Header.Set("Authorization", "Bearer "+validToken(t, "alice"))
		rec := httptest.NewRecorder()

		// --- When ---
		g.authMiddleware(g.handleGetChatHistory)(rec, req)

		// --- Then ---
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("unauthenticated request never reaches the handler", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		req := httptest.NewRequest(http.MethodGet, "/chat/history?user1=alice&user2=bob", nil)
		rec := httptest.NewRecorder()

		// --- When ---
		g.authMiddleware(g.handleGetChatHistory)(rec, req)

		// --- Then ---
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})
}

func Test_historyRequest_success_tabular(t *testing.T) {
	cursor := time.Date(2024, 5, 1, 12, 0, 0, 123000000, time.UTC)

	tt := []struct {
		testN string

		query string
		want  *chat.GetMessageHistoryRequest
	}{
		{"defaults", "", &chat.GetMessageHistoryRequest{Limit: 50}},
		{"custom limit", "limit=10", &chat.GetMessageHistoryRequest{Limit: 10}},
		{"smallest limit", "limit=1", &chat.GetMessageHistoryRequest{Limit: 1}},
		{"limit at cap", "limit=200", &chat.GetMessageHistoryRequest{Limit: 200}},
		{"limit just above cap", "limit=201", &chat.GetMessageHistoryRequest{Limit: 200}},
		{"limit capped", "limit=5000", &chat.GetMessageHistoryRequest{Limit: 200}},
		{"limit above int32 range", "limit=4294967297", &chat.GetMessageHistoryRequest{Limit: 200}},
		{"empty limit uses default", "limit=", &chat.GetMessageHistoryRequest{Limit: 50}},
		{
			"cursor",
			"before=2024-05-01T12:00:00.123Z&before_id=m9",
			&chat.GetMessageHistoryRequest{Limit: 50, LastMessageId: "m9", LastTimestamp: timestamppb.New(cursor)},
		},
		{
			"cursor with zone offset",
			"before=" + url.QueryEscape("2024-05-01T14:00:00.123+02:00") + "&before_id=m9",
			&chat.GetMessageHistoryRequest{Limit: 50, LastMessageId: "m9", LastTimestamp: timestamppb.New(cursor)},
		},
		{
			"cursor and limit",
			"limit=5&before=2024-05-01T12:00:00.123Z&before_id=m9",
			&chat.GetMessageHistoryRequest{Limit: 5, LastMessageId: "m9", LastTimestamp: timestamppb.New(cursor)},
		},
		{"empty cursor is no cursor", "before=&before_id=", &chat.GetMessageHistoryRequest{Limit: 50}},
		{"user parameters are not parsed here", "user1=a&user2=b", &chat.GetMessageHistoryRequest{Limit: 50}},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			q := must.Value(url.ParseQuery(tc.query))

			// --- When ---
			have, err := historyRequest(q)

			// --- Then ---
			assert.NoError(t, err)
			assert.Equal(t, tc.want, have, check.WithSkipUnexported())
		})
	}
}

func Test_historyRequest_error_tabular(t *testing.T) {
	tt := []struct {
		testN string

		query   string
		wantErr string
	}{
		{"zero limit", "limit=0", "invalid limit"},
		{"negative limit", "limit=-5", "invalid limit"},
		{"non-numeric limit", "limit=abc", "invalid limit"},
		{"fractional limit", "limit=1.5", "invalid limit"},
		{"limit out of int range", "limit=99999999999999999999", "invalid limit"},
		{"cursor without id", "before=2024-05-01T12:00:00Z", "before and before_id must be used together"},
		{"id without cursor", "before_id=m9", "before and before_id must be used together"},
		{"bad timestamp", "before=yesterday&before_id=m9", "invalid before timestamp, expected RFC 3339"},
		{"date without time", "before=2024-05-01&before_id=m9", "invalid before timestamp, expected RFC 3339"},
		{"invalid limit reported first", "limit=0&before_id=m9", "invalid limit"},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			q := must.Value(url.ParseQuery(tc.query))

			// --- When ---
			have, err := historyRequest(q)

			// --- Then ---
			assert.ErrorEqual(t, tc.wantErr, err)
			assert.Nil(t, have)
		})
	}
}

// --- users ---------------------------------------------------------------

func Test_Gateway_handleGetUser_tabular(t *testing.T) {
	tt := []struct {
		testN string

		method     string
		path       string
		lookup     string // "" means the users service must not be called
		err        error
		wantStatus int
		wantBody   string
	}{
		{
			testN:      "existing user",
			method:     http.MethodGet,
			path:       "/user/abc123",
			lookup:     "abc123",
			wantStatus: http.StatusOK,
			wantBody:   `{"user_id":"abc123","username":"alice"}`,
		},
		{
			testN:      "single character id",
			method:     http.MethodGet,
			path:       "/user/x",
			lookup:     "x",
			wantStatus: http.StatusOK,
			wantBody:   `{"user_id":"abc123","username":"alice"}`,
		},
		{
			testN:      "missing id",
			method:     http.MethodGet,
			path:       "/user/",
			wantStatus: http.StatusBadRequest,
			wantBody:   "User ID required\n",
		},
		{
			testN:      "path shorter than prefix",
			method:     http.MethodGet,
			path:       "/user",
			wantStatus: http.StatusBadRequest,
			wantBody:   "User ID required\n",
		},
		{
			testN:      "unknown user",
			method:     http.MethodGet,
			path:       "/user/nope",
			lookup:     "nope",
			err:        errors.New("not found"),
			wantStatus: http.StatusNotFound,
			wantBody:   "User not found\n",
		},
		{
			testN:      "wrong method",
			method:     http.MethodDelete,
			path:       "/user/abc123",
			wantStatus: http.StatusMethodNotAllowed,
			wantBody:   "Method not allowed\n",
		},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			g := newTestGateway(t)
			if tc.lookup != "" {
				var resp *users.GetUserResponse
				if tc.err == nil {
					resp = &users.GetUserResponse{UserId: "abc123", Username: "alice"}
				}
				g.users.On("GetUser", mock.AnyCtx, protoEq(&users.GetUserRequest{UserId: tc.lookup})).
					Return(resp, tc.err).Once()
			}
			rec := httptest.NewRecorder()

			// --- When ---
			g.handleGetUser(rec, httptest.NewRequest(tc.method, tc.path, nil))

			// --- Then ---
			assert.Equal(t, tc.wantStatus, rec.Code)
			if tc.wantStatus == http.StatusOK {
				assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
				assert.JSON(t, tc.wantBody, rec.Body.String())
			} else {
				assert.Equal(t, tc.wantBody, rec.Body.String())
			}
		})
	}
}

func Test_Gateway_handleLogin_tabular(t *testing.T) {
	tt := []struct {
		testN string

		method     string
		body       string
		wantReq    *users.LoginUserRequest // nil: users service must not be called
		err        error
		wantStatus int
		wantBody   string
	}{
		{
			testN:      "login ok",
			method:     http.MethodPost,
			body:       `{"username":"alice","password":"pw"}`,
			wantReq:    &users.LoginUserRequest{Username: "alice", Password: "pw"},
			wantStatus: http.StatusOK,
			wantBody:   `{"token":"tok","success":true}`,
		},
		{
			testN:      "unknown fields are ignored",
			method:     http.MethodPost,
			body:       `{"username":"alice","password":"pw","admin":true}`,
			wantReq:    &users.LoginUserRequest{Username: "alice", Password: "pw"},
			wantStatus: http.StatusOK,
			wantBody:   `{"token":"tok","success":true}`,
		},
		{
			testN:      "login bad json",
			method:     http.MethodPost,
			body:       `{`,
			wantStatus: http.StatusBadRequest,
			wantBody:   "Invalid JSON\n",
		},
		{
			testN:      "login empty body",
			method:     http.MethodPost,
			body:       ``,
			wantStatus: http.StatusBadRequest,
			wantBody:   "Invalid JSON\n",
		},
		{
			testN:      "login wrong field type",
			method:     http.MethodPost,
			body:       `{"username":42}`,
			wantStatus: http.StatusBadRequest,
			wantBody:   "Invalid JSON\n",
		},
		{
			testN:      "login wrong method",
			method:     http.MethodGet,
			wantStatus: http.StatusMethodNotAllowed,
			wantBody:   "Method not allowed\n",
		},
		{
			testN:      "login backend error",
			method:     http.MethodPost,
			body:       `{}`,
			wantReq:    &users.LoginUserRequest{},
			err:        errors.New("down"),
			wantStatus: http.StatusInternalServerError,
			wantBody:   "Login failed\n",
		},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			g := newTestGateway(t)
			if tc.wantReq != nil {
				var resp *users.LoginUserResponse
				if tc.err == nil {
					resp = &users.LoginUserResponse{Token: "tok", Success: true}
				}
				g.users.On("LoginUser", mock.AnyCtx, protoEq(tc.wantReq)).Return(resp, tc.err).Once()
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, "/login", strings.NewReader(tc.body))

			// --- When ---
			g.handleLogin(rec, req)

			// --- Then ---
			assert.Equal(t, tc.wantStatus, rec.Code)
			if tc.wantStatus == http.StatusOK {
				assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
				assert.JSON(t, tc.wantBody, rec.Body.String())
			} else {
				assert.Equal(t, tc.wantBody, rec.Body.String())
			}
		})
	}
}

func Test_Gateway_handleRegister_tabular(t *testing.T) {
	tt := []struct {
		testN string

		method     string
		body       string
		wantReq    *users.CreateUserRequest // nil: users service must not be called
		err        error
		wantStatus int
		wantBody   string
	}{
		{
			testN:      "register ok",
			method:     http.MethodPost,
			body:       `{"username":"alice","password":"pw","email":"a@example.com"}`,
			wantReq:    &users.CreateUserRequest{Username: "alice", Password: "pw", Email: "a@example.com"},
			wantStatus: http.StatusOK,
			wantBody:   `{"user_id":"u1","success":true}`,
		},
		{
			testN:      "register without email",
			method:     http.MethodPost,
			body:       `{"username":"alice","password":"pw"}`,
			wantReq:    &users.CreateUserRequest{Username: "alice", Password: "pw"},
			wantStatus: http.StatusOK,
			wantBody:   `{"user_id":"u1","success":true}`,
		},
		{
			testN:      "register bad json",
			method:     http.MethodPost,
			body:       `nope`,
			wantStatus: http.StatusBadRequest,
			wantBody:   "Invalid JSON\n",
		},
		{
			testN:      "register json array",
			method:     http.MethodPost,
			body:       `[]`,
			wantStatus: http.StatusBadRequest,
			wantBody:   "Invalid JSON\n",
		},
		{
			testN:      "register wrong method",
			method:     http.MethodPut,
			body:       `{"username":"alice","password":"pw"}`,
			wantStatus: http.StatusMethodNotAllowed,
			wantBody:   "Method not allowed\n",
		},
		{
			testN:      "register backend error",
			method:     http.MethodPost,
			body:       `{"username":"alice","password":"pw"}`,
			wantReq:    &users.CreateUserRequest{Username: "alice", Password: "pw"},
			err:        errors.New("duplicate"),
			wantStatus: http.StatusInternalServerError,
			wantBody:   "Registration failed\n",
		},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			g := newTestGateway(t)
			if tc.wantReq != nil {
				var resp *users.CreateUserResponse
				if tc.err == nil {
					resp = &users.CreateUserResponse{UserId: "u1", Success: true}
				}
				g.users.On("CreateUser", mock.AnyCtx, protoEq(tc.wantReq)).Return(resp, tc.err).Once()
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, "/register", strings.NewReader(tc.body))

			// --- When ---
			g.handleRegister(rec, req)

			// --- Then ---
			assert.Equal(t, tc.wantStatus, rec.Code)
			if tc.wantStatus == http.StatusOK {
				assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
				assert.JSON(t, tc.wantBody, rec.Body.String())
			} else {
				assert.Equal(t, tc.wantBody, rec.Body.String())
			}
		})
	}
}

// --- wiring --------------------------------------------------------------

// mediaBackend records the requests the media proxy forwards to it.
type mediaBackend struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []*http.Request
}

func newMediaBackend(t *testing.T) *mediaBackend {
	t.Helper()
	b := &mediaBackend{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.reqs = append(b.reqs, r.Clone(context.Background()))
		b.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "stored")
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *mediaBackend) requests() []*http.Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]*http.Request(nil), b.reqs...)
}

func do(t *testing.T, method, target, token, body string) (*http.Response, string) {
	t.Helper()
	req := must.Value(http.NewRequest(method, target, strings.NewReader(body)))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	assert.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	return resp, string(must.Value(io.ReadAll(resp.Body)))
}

func Test_registerRoutes(t *testing.T) {
	// startApp serves the gateway routes on a fresh mux, with a demo page
	// and a media backend behind /upload.
	startApp := func(t *testing.T) (*testGateway, *httptest.Server, *mediaBackend) {
		t.Helper()
		page := filepath.Join(t.TempDir(), "index.html")
		must.Nil(os.WriteFile(page, []byte("<h1>demo</h1>"), 0o600))

		media := newMediaBackend(t)
		g := newTestGateway(t)
		g.mediaProxy = must.Value(newMediaProxy(media.URL))

		mux := http.NewServeMux()
		registerRoutes(mux, g.Gateway, page)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		return g, srv, media
	}

	t.Run("ws requires a token", func(t *testing.T) {
		// --- Given ---
		_, srv, _ := startApp(t)

		// --- When ---
		resp, body := do(t, http.MethodGet, srv.URL+"/ws", "", "")

		// --- Then ---
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		assert.Equal(t, "Token required\n", body)
	})

	t.Run("login", func(t *testing.T) {
		// --- Given ---
		g, srv, _ := startApp(t)
		g.users.On("LoginUser", mock.AnyCtx, protoEq(&users.LoginUserRequest{Username: "alice", Password: "pw"})).
			Return(&users.LoginUserResponse{Token: "tok", Success: true}, nil).Once()

		// --- When ---
		resp, body := do(t, http.MethodPost, srv.URL+"/login", "", `{"username":"alice","password":"pw"}`)

		// --- Then ---
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.JSON(t, `{"token":"tok","success":true}`, body)
	})

	t.Run("register", func(t *testing.T) {
		// --- Given ---
		g, srv, _ := startApp(t)
		g.users.On("CreateUser", mock.AnyCtx, protoEq(&users.CreateUserRequest{Username: "alice", Password: "pw"})).
			Return(&users.CreateUserResponse{UserId: "u1", Success: true}, nil).Once()

		// --- When ---
		resp, body := do(t, http.MethodPost, srv.URL+"/register", "", `{"username":"alice","password":"pw"}`)

		// --- Then ---
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.JSON(t, `{"user_id":"u1","success":true}`, body)
	})

	t.Run("upload is proxied to the media service", func(t *testing.T) {
		// --- Given ---
		_, srv, media := startApp(t)
		tok := validToken(t, "alice")

		// --- When ---
		resp, body := do(t, http.MethodPost, srv.URL+"/upload?name=a.png", tok, "file-bytes")

		// --- Then ---
		assert.Equal(t, http.StatusCreated, resp.StatusCode)
		assert.Equal(t, "stored", body)
		reqs := media.requests()
		assert.Len(t, 1, reqs)
		assert.Equal(t, http.MethodPost, reqs[0].Method)
		assert.Equal(t, "/upload", reqs[0].URL.Path)
		assert.Equal(t, "name=a.png", reqs[0].URL.RawQuery)
		assert.Equal(t, "Bearer "+tok, reqs[0].Header.Get("Authorization"))
	})

	t.Run("upload requires a token", func(t *testing.T) {
		// --- Given ---
		_, srv, media := startApp(t)

		// --- When ---
		resp, body := do(t, http.MethodPost, srv.URL+"/upload", "", "file-bytes")

		// --- Then ---
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		assert.Equal(t, "Unauthorized: Token required\n", body)
		assert.Len(t, 0, media.requests())
	})

	t.Run("user lookup", func(t *testing.T) {
		// --- Given ---
		g, srv, _ := startApp(t)
		g.users.On("GetUser", mock.AnyCtx, protoEq(&users.GetUserRequest{UserId: "u1"})).
			Return(&users.GetUserResponse{UserId: "u1", Username: "bob"}, nil).Once()

		// --- When ---
		resp, body := do(t, http.MethodGet, srv.URL+"/user/u1", validToken(t, "alice"), "")

		// --- Then ---
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.JSON(t, `{"user_id":"u1","username":"bob"}`, body)
	})

	t.Run("user lookup requires a token", func(t *testing.T) {
		// --- Given ---
		_, srv, _ := startApp(t)

		// --- When ---
		resp, body := do(t, http.MethodGet, srv.URL+"/user/u1", "", "")

		// --- Then ---
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		assert.Equal(t, "Unauthorized: Token required\n", body)
	})

	t.Run("chat history", func(t *testing.T) {
		// --- Given ---
		g, srv, _ := startApp(t)
		want := &chat.GetMessageHistoryRequest{UserId1: "alice", UserId2: "bob", Limit: 50}
		g.chat.On("GetMessageHistory", mock.AnyCtx, protoEq(want)).
			Return(&chat.GetMessageHistoryResponse{Messages: []*chat.Message{{MessageId: "m1"}}}, nil).Once()

		// --- When ---
		resp, body := do(t, http.MethodGet, srv.URL+"/chat/history?user1=alice&user2=bob", validToken(t, "alice"), "")

		// --- Then ---
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.JSON(t, `{"messages":[{"message_id":"m1"}]}`, body)
	})

	t.Run("chat history requires a token", func(t *testing.T) {
		// --- Given ---
		_, srv, _ := startApp(t)

		// --- When ---
		resp, _ := do(t, http.MethodGet, srv.URL+"/chat/history?user1=alice&user2=bob", "", "")

		// --- Then ---
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("demo page on root", func(t *testing.T) {
		// --- Given ---
		_, srv, _ := startApp(t)

		// --- When ---
		resp, body := do(t, http.MethodGet, srv.URL+"/", "", "")

		// --- Then ---
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "<h1>demo</h1>", body)
		assert.Contain(t, "text/html", resp.Header.Get("Content-Type"))
	})

	t.Run("demo page on unknown path", func(t *testing.T) {
		// --- Given ---
		_, srv, _ := startApp(t)

		// --- When ---
		resp, body := do(t, http.MethodGet, srv.URL+"/some/client/route", "", "")

		// --- Then ---
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "<h1>demo</h1>", body)
	})

	t.Run("missing demo page", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		mux := http.NewServeMux()
		registerRoutes(mux, g.Gateway, filepath.Join(t.TempDir(), "missing.html"))
		rec := httptest.NewRecorder()

		// --- When ---
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

		// --- Then ---
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("shares a mux with the metrics route", func(t *testing.T) {
		// --- Given ---
		page := filepath.Join(t.TempDir(), "index.html")
		must.Nil(os.WriteFile(page, []byte("demo"), 0o600))
		g := newTestGateway(t)
		mux := http.NewServeMux()
		registerRoutes(mux, g.Gateway, page)
		registerMetricsRoute(mux)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		// --- When ---
		metrics, metricsBody := do(t, http.MethodGet, srv.URL+"/metrics", "", "")
		root, rootBody := do(t, http.MethodGet, srv.URL+"/", "", "")

		// --- Then ---
		assert.Equal(t, http.StatusOK, metrics.StatusCode)
		assert.Contain(t, "go_goroutines", metricsBody)
		assert.Equal(t, http.StatusOK, root.StatusCode)
		assert.Equal(t, "demo", rootBody)
	})
}

func Test_registerMetricsRoute(t *testing.T) {
	// --- Given ---
	mux := http.NewServeMux()
	registerMetricsRoute(mux)
	rec := httptest.NewRecorder()

	// --- When ---
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	// --- Then ---
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contain(t, "text/plain", rec.Header().Get("Content-Type"))
	assert.Contain(t, "# TYPE go_goroutines gauge", rec.Body.String())
}

func Test_registerCollectors(t *testing.T) {
	t.Run("registers gateway metrics", func(t *testing.T) {
		// --- Given ---
		reg := prometheus.NewRegistry()

		// --- When ---
		registerCollectors(reg)

		// --- Then ---
		var names []string
		for _, mf := range must.Value(reg.Gather()) {
			names = append(names, mf.GetName())
		}
		assert.Equal(t, []string{"gateway_ws_connections", "gateway_ws_messages_total"}, names)
	})

	t.Run("registering twice panics", func(t *testing.T) {
		// --- Given ---
		reg := prometheus.NewRegistry()
		registerCollectors(reg)

		// --- When ---
		fn := func() { registerCollectors(reg) }

		// --- Then ---
		assert.Panic(t, fn)
	})
}

func Test_envOr_tabular(t *testing.T) {
	const key = "KUBECHAT_GATEWAY_TEST_ENV"

	tt := []struct {
		testN string

		set   bool
		value string
		want  string
	}{
		{"set", true, "nats://nats:4222", "nats://nats:4222"},
		{"empty", true, "", "fallback"},
		{"unset", false, "", "fallback"},
		{"whitespace is a value", true, " ", " "},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			t.Setenv(key, tc.value)
			if !tc.set {
				must.Nil(os.Unsetenv(key))
			}

			// --- When ---
			have := envOr(key, "fallback")

			// --- Then ---
			assert.Equal(t, tc.want, have)
		})
	}
}

func Test_configFromEnv(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		// --- Given ---
		for _, key := range []string{
			"METRICS_ADDR_GATEWAY", "USERS_SERVICE_URL", "CHAT_SERVICE_URL",
			"PRESENCE_SERVICE_URL", "NATS_URL", "MEDIA_SERVICE_URL",
		} {
			t.Setenv(key, "")
		}

		// --- When ---
		have := configFromEnv()

		// --- Then ---
		want := config{
			metricsAddr: ":9090",
			usersURL:    "localhost:50051",
			chatURL:     "localhost:50053",
			presenceURL: "localhost:50052",
			natsURL:     "nats://127.0.0.1:4222",
			mediaURL:    "http://localhost:8081",
		}
		assert.Equal(t, want, have)
	})

	t.Run("from environment", func(t *testing.T) {
		// --- Given ---
		t.Setenv("METRICS_ADDR_GATEWAY", ":9191")
		t.Setenv("USERS_SERVICE_URL", "users:50051")
		t.Setenv("CHAT_SERVICE_URL", "chat:50053")
		t.Setenv("PRESENCE_SERVICE_URL", "presence:50052")
		t.Setenv("NATS_URL", "nats://nats:4222")
		t.Setenv("MEDIA_SERVICE_URL", "http://media:8081")

		// --- When ---
		have := configFromEnv()

		// --- Then ---
		want := config{
			metricsAddr: ":9191",
			usersURL:    "users:50051",
			chatURL:     "chat:50053",
			presenceURL: "presence:50052",
			natsURL:     "nats://nats:4222",
			mediaURL:    "http://media:8081",
		}
		assert.Equal(t, want, have)
	})
}

func Test_jwtSecretFromEnv(t *testing.T) {
	t.Run("from environment", func(t *testing.T) {
		// --- Given ---
		t.Setenv("JWT_SECRET", "s3cret")
		logs := captureLog(t)

		// --- When ---
		have := jwtSecretFromEnv()

		// --- Then ---
		assert.Equal(t, "s3cret", have)
		assert.NotContain(t, "JWT_SECRET", logs.String())
	})

	t.Run("demo default", func(t *testing.T) {
		// --- Given ---
		t.Setenv("JWT_SECRET", "")
		logs := captureLog(t)

		// --- When ---
		have := jwtSecretFromEnv()

		// --- Then ---
		assert.Equal(t, "default_secret_change_me", have)
		assert.Contain(t, "WARNING: JWT_SECRET not set; using default for demo\n", logs.String())
	})
}

func Test_dialService(t *testing.T) {
	t.Run("does not connect eagerly", func(t *testing.T) {
		// --- When ---
		conn, err := dialService("127.0.0.1:1")

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "127.0.0.1:1", conn.Target())
		assert.NoError(t, conn.Close())
	})

	t.Run("invalid target", func(t *testing.T) {
		// --- When ---
		conn, err := dialService("unknown-scheme://host/%zz")

		// --- Then ---
		assert.Error(t, err)
		assert.Nil(t, conn)
	})
}

func Test_newMediaProxy(t *testing.T) {
	t.Run("forwards to the media service", func(t *testing.T) {
		// --- Given ---
		media := newMediaBackend(t)
		proxy := must.Value(newMediaProxy(media.URL + "/media"))
		rec := httptest.NewRecorder()

		// --- When ---
		proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader("x")))

		// --- Then ---
		assert.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, "stored", rec.Body.String())
		reqs := media.requests()
		assert.Len(t, 1, reqs)
		assert.Equal(t, "/media/upload", reqs[0].URL.Path)
	})

	t.Run("invalid URL", func(t *testing.T) {
		// --- When ---
		proxy, err := newMediaProxy("://media")

		// --- Then ---
		assert.ErrorContain(t, "missing protocol scheme", err)
		assert.Nil(t, proxy)
	})
}

// recordingConn is a grpc.ClientConnInterface that records the methods
// invoked on it and fails every call.
type recordingConn struct {
	mu      sync.Mutex
	methods []string
}

var errRecorded = errors.New("recorded")

func (c *recordingConn) Invoke(_ context.Context, method string, _, _ any, _ ...grpc.CallOption) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.methods = append(c.methods, method)
	return errRecorded
}

func (c *recordingConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.New("streams are not supported")
}

func Test_newGateway(t *testing.T) {
	// --- Given ---
	usersConn, chatConn, presenceConn := &recordingConn{}, &recordingConn{}, &recordingConn{}
	bus := newFakeBus()
	proxy := must.Value(newMediaProxy("http://media"))
	ctx := context.Background()

	// --- When ---
	g := newGateway(usersConn, chatConn, presenceConn, bus, proxy, testSecret)

	// --- Then ---
	_, err := g.usersClient.GetUser(ctx, &users.GetUserRequest{})
	assert.ErrorIs(t, errRecorded, err)
	_, err = g.chatClient.SendMessage(ctx, &chat.SendMessageRequest{})
	assert.ErrorIs(t, errRecorded, err)
	_, err = g.presenceClient.SetUserOnline(ctx, &presence.SetUserOnlineRequest{})
	assert.ErrorIs(t, errRecorded, err)

	assert.Equal(t, []string{users.UsersService_GetUser_FullMethodName}, usersConn.methods)
	assert.Equal(t, []string{chat.ChatService_SendMessage_FullMethodName}, chatConn.methods)
	assert.Equal(t, []string{presence.PresenceService_SetUserOnline_FullMethodName}, presenceConn.methods)

	assert.Same(t, bus, g.natsConn)
	assert.Same(t, proxy, g.mediaProxy)
	assert.NotNil(t, g.clients)
	assert.Len(t, 0, g.clients)
	assert.Equal(t, testSecret, g.jwtSecret)

	have, err := g.verifyToken(validToken(t, "alice"))
	assert.NoError(t, err)
	assert.Equal(t, "alice", have)
}

// unreachableNATS is a NATS URL nothing listens on, so main never gets past
// connecting to the bus.
const unreachableNATS = "NATS_URL=nats://127.0.0.1:1"

// runMain runs main in a child process (see Test_main) with env added to the
// environment and returns its combined output and exit error. A child that
// keeps running is killed, so a main that fails to stop cannot hang the suite.
func runMain(t *testing.T, env ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^Test_main$")
	cmd.Env = append(os.Environ(), "GATEWAY_TEST_RUN_MAIN=1", "METRICS_ADDR_GATEWAY=127.0.0.1:0")
	cmd.Env = append(cmd.Env, env...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func Test_main(t *testing.T) {
	if os.Getenv("GATEWAY_TEST_RUN_MAIN") == "1" {
		main()
		return
	}

	t.Run("NATS unreachable", func(t *testing.T) {
		// --- When ---
		out, err := runMain(t, unreachableNATS)

		// --- Then ---
		assert.ExitCode(t, 1, err)
		assert.Contain(t, "Failed to connect to NATS", out)
		assert.NotContain(t, "API Gateway listening", out)
	})

	t.Run("invalid media URL", func(t *testing.T) {
		// --- Given ---
		ns := startNATSServer(t)

		// --- When ---
		out, err := runMain(t, "NATS_URL=nats://"+ns.ln.Addr().String(), "MEDIA_SERVICE_URL=://media")

		// --- Then ---
		assert.ExitCode(t, 1, err)
		assert.Contain(t, "Failed to parse media URL", out)
		assert.NotContain(t, "JWT_SECRET not set", out)
	})
}

func Test_main_tabular(t *testing.T) {
	const invalidTarget = "unknown-scheme://host/%zz"

	tt := []struct {
		testN string

		env  string
		want string
	}{
		{"invalid users service URL", "USERS_SERVICE_URL", "Failed to connect to users service"},
		{"invalid chat service URL", "CHAT_SERVICE_URL", "Failed to connect to chat service"},
		{"invalid presence service URL", "PRESENCE_SERVICE_URL", "Failed to connect to presence service"},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- When ---
			out, err := runMain(t, tc.env+"="+invalidTarget, unreachableNATS)

			// --- Then ---
			assert.ExitCode(t, 1, err)
			assert.Contain(t, tc.want, out)
			assert.NotContain(t, "Failed to connect to NATS", out)
		})
	}
}
