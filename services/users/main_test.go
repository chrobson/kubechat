package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	users "kubechat/proto/users"
)

const testSecret = "test-secret"

// newTestServer returns a server with a cheap bcrypt cost.
func newTestServer() *server {
	s := newServer(testSecret)
	s.hashCost = bcrypt.MinCost
	return s
}

// create calls CreateUser with the email derived from the username.
func create(s *server, username, password string) *users.CreateUserResponse {
	return must.Value(s.CreateUser(context.Background(), &users.CreateUserRequest{
		Username: username,
		Password: password,
		Email:    username + "@example.com",
	}))
}

func mustCreate(t *testing.T, s *server, username, password string) string {
	t.Helper()
	resp := create(s, username, password)
	if !assert.True(t, resp.GetSuccess(), "CreateUser(%q): %s", username, resp.GetMessage()) {
		t.FailNow()
	}
	return resp.GetUserId()
}

func login(s *server, username, password string) *users.LoginUserResponse {
	return must.Value(s.LoginUser(context.Background(), &users.LoginUserRequest{
		Username: username,
		Password: password,
	}))
}

// counterValue returns the current value of the counter.
func counterValue(c prometheus.Counter) float64 {
	var m dto.Metric
	must.Nil(c.Write(&m))
	return m.GetCounter().GetValue()
}

// captureLog redirects the standard logger to the returned buffer.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
	})
	return buf
}

// parseToken verifies the token signature with secret and returns its claims.
func parseToken(t *testing.T, tokenString, secret string) (*jwt.Token, jwt.MapClaims) {
	t.Helper()
	claims := jwt.MapClaims{}
	token, err := jwt.ParseWithClaims(tokenString, claims, func(*jwt.Token) (any, error) {
		return []byte(secret), nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
	assert.NoError(t, err)
	assert.NotNil(t, token)
	assert.True(t, token.Valid)
	return token, claims
}

func assertValidToken(t *testing.T, tokenString, wantUserID string) {
	t.Helper()
	_, claims := parseToken(t, tokenString, testSecret)
	assert.Equal(t, wantUserID, claims["user_id"])
	exp, err := claims.GetExpirationTime()
	assert.NoError(t, err)
	assert.NotNil(t, exp)
	assert.Within(t, time.Now().Add(24*time.Hour), "5s", exp.Time)
}

// issuerMock mocks the token issuer hook of the server.
type issuerMock struct{ *mock.Mock }

func newIssuerMock(t tester.T) *issuerMock {
	t.Helper()
	return &issuerMock{mock.NewMock(t)}
}

func (m *issuerMock) Issue(userID string) (string, error) {
	rets := m.Called(userID)
	return rets.String(0), rets.Error(1)
}

func Test_newServer(t *testing.T) {
	// --- When ---
	have := newServer("secret")

	// --- Then ---
	assert.NotNil(t, have.users)
	assert.Len(t, 0, have.users)
	assert.Equal(t, []byte("secret"), have.jwtSecret)
	assert.Equal(t, 0, have.hashCost)
	assert.Nil(t, have.issueToken)
}

func Test_server_bcryptCost(t *testing.T) {
	t.Run("zero means default cost", func(t *testing.T) {
		// --- Given ---
		s := &server{}

		// --- When ---
		have := s.bcryptCost()

		// --- Then ---
		assert.Equal(t, bcrypt.DefaultCost, have)
	})

	t.Run("custom cost", func(t *testing.T) {
		// --- Given ---
		s := &server{hashCost: bcrypt.MinCost}

		// --- When ---
		have := s.bcryptCost()

		// --- Then ---
		assert.Equal(t, bcrypt.MinCost, have)
	})

	t.Run("cost is used for stored hashes", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()

		// --- When ---
		id := mustCreate(t, s, "alice", "secret123")

		// --- Then ---
		cost, err := bcrypt.Cost([]byte(s.users[id].Password))
		assert.NoError(t, err)
		assert.Equal(t, bcrypt.MinCost, cost)
	})
}

func Test_generateID(t *testing.T) {
	t.Run("random hex of 16 bytes", func(t *testing.T) {
		// --- When ---
		have := generateID()

		// --- Then ---
		assert.Len(t, 32, have)
		raw, err := hex.DecodeString(have)
		assert.NoError(t, err)
		assert.Len(t, 16, raw)
	})

	t.Run("ids are unique", func(t *testing.T) {
		// --- Given ---
		const n = 100
		seen := make(map[string]struct{}, n)

		// --- When ---
		for range n {
			seen[generateID()] = struct{}{}
		}

		// --- Then ---
		assert.Len(t, n, seen)
	})
}

func Test_generateUserID(t *testing.T) {
	t.Run("different usernames differ", func(t *testing.T) {
		// --- When ---
		a, b := generateUserID("alice"), generateUserID("bob")

		// --- Then ---
		assert.NotEqual(t, a, b)
	})

	t.Run("deterministic", func(t *testing.T) {
		// --- When ---
		have := generateUserID("alice")

		// --- Then ---
		assert.Equal(t, generateUserID("alice"), have)
	})

	t.Run("32 hex chars", func(t *testing.T) {
		// --- When ---
		have := generateUserID("alice")

		// --- Then ---
		assert.Len(t, 32, have)
	})

	t.Run("first half of sha256", func(t *testing.T) {
		// --- When ---
		a := generateUserID("alice")
		b := generateUserID("bob")
		c := generateUserID("")

		// --- Then ---
		assert.Equal(t, "2bd806c97f0e00af1a1fc3328fa763a9", a)
		assert.Equal(t, "81b637d8fcd2c6da6359e6963113a117", b)
		assert.Equal(t, "e3b0c44298fc1c149afbf4c8996fb924", c)
	})

	t.Run("case sensitive", func(t *testing.T) {
		// --- When ---
		have := generateUserID("Alice")

		// --- Then ---
		assert.NotEqual(t, generateUserID("alice"), have)
	})
}

func Test_server_CreateUser(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()

		// --- When ---
		resp := create(s, "alice", "secret123")

		// --- Then ---
		assert.True(t, resp.GetSuccess())
		assert.Equal(t, "User created successfully", resp.GetMessage())
		assert.Equal(t, generateUserID("alice"), resp.GetUserId())

		assert.Len(t, 1, s.users)
		stored := s.users[resp.GetUserId()]
		assert.NotNil(t, stored)
		want := &User{
			ID:       generateUserID("alice"),
			Username: "alice",
			Email:    "alice@example.com",
			Online:   false,
		}
		assert.Equal(t, want, stored, check.WithSkipTrail("User.Password"))
		assert.NoError(t, bcrypt.CompareHashAndPassword(
			[]byte(stored.Password), []byte("secret123"),
		), "password not stored as a bcrypt hash")
		assert.NotContain(t, "secret123", stored.Password)
	})

	t.Run("same password gets different hashes", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()

		// --- When ---
		a := mustCreate(t, s, "alice", "secret123")
		b := mustCreate(t, s, "bob", "secret123")

		// --- Then ---
		assert.NotEqual(t, s.users[a].Password, s.users[b].Password)
	})

	t.Run("duplicate username", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		id := mustCreate(t, s, "alice", "secret123")
		hash := s.users[id].Password

		// --- When ---
		resp, err := s.CreateUser(context.Background(), &users.CreateUserRequest{
			Username: "alice",
			Password: "other",
			Email:    "other@example.com",
		})

		// --- Then ---
		assert.NoError(t, err)
		assert.False(t, resp.GetSuccess(), "expected duplicate username to be rejected")
		assert.Equal(t, "Username already exists", resp.GetMessage())
		assert.Equal(t, "", resp.GetUserId())
		assert.Len(t, 1, s.users)
		assert.Equal(t, hash, s.users[id].Password)
		assert.Equal(t, "alice@example.com", s.users[id].Email)
		assert.True(t, login(s, "alice", "secret123").GetSuccess())
		assert.False(t, login(s, "alice", "other").GetSuccess())
	})

	t.Run("usernames differing in case are distinct", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		mustCreate(t, s, "alice", "secret123")

		// --- When ---
		resp := create(s, "Alice", "secret123")

		// --- Then ---
		assert.True(t, resp.GetSuccess())
		assert.Len(t, 2, s.users)
	})
}

func Test_server_CreateUser_validation_tabular(t *testing.T) {
	tests := []struct {
		testN string

		username string
		password string
	}{
		{"empty username", "", "secret"},
		{"blank username", "   ", "secret"},
		{"tab and newline username", "\t\n", "secret"},
		{"empty password", "alice", ""},
		{"empty username and password", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			s := newTestServer()

			// --- When ---
			resp, err := s.CreateUser(context.Background(), &users.CreateUserRequest{
				Username: tc.username,
				Password: tc.password,
			})

			// --- Then ---
			assert.NoError(t, err)
			assert.False(t, resp.GetSuccess(), "expected request to be rejected")
			assert.Equal(t, "Username and password are required", resp.GetMessage())
			assert.Equal(t, "", resp.GetUserId())
			assert.Len(t, 0, s.users, "invalid user was stored")
		})
	}
}

func Test_server_CreateUser_boundaries_tabular(t *testing.T) {
	tests := []struct {
		testN string

		username string
		password string
		email    string
	}{
		{"empty email", "alice", "secret", ""},
		{"whitespace only password", "alice", "   ", "alice@example.com"},
		{"single char username and password", "a", "p", "a@example.com"},
		{"unicode username", "zażółć-gęślą", "pässwörd", "ż@example.com"},
		{"very long username", strings.Repeat("u", 10_000), "secret", "u@example.com"},
		{"very long email", "alice", "secret", strings.Repeat("e", 10_000) + "@example.com"},
		{"password of 72 bytes", "alice", strings.Repeat("p", 72), "alice@example.com"},
		{"username with inner whitespace", "alice smith", "secret", "alice@example.com"},
	}
	for _, tc := range tests {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			s := newTestServer()

			// --- When ---
			resp, err := s.CreateUser(context.Background(), &users.CreateUserRequest{
				Username: tc.username,
				Password: tc.password,
				Email:    tc.email,
			})

			// --- Then ---
			assert.NoError(t, err)
			assert.True(t, resp.GetSuccess(), "message: %s", resp.GetMessage())
			assert.Equal(t, generateUserID(tc.username), resp.GetUserId())
			assert.Len(t, 32, resp.GetUserId())

			got := must.Value(s.GetUser(context.Background(), &users.GetUserRequest{
				UserId: resp.GetUserId(),
			}))
			assert.Equal(t, tc.username, got.GetUsername())
			assert.Equal(t, tc.email, got.GetEmail())

			lresp := login(s, tc.username, tc.password)
			assert.True(t, lresp.GetSuccess(), "message: %s", lresp.GetMessage())
			assertValidToken(t, lresp.GetToken(), resp.GetUserId())
		})
	}
}

func Test_server_CreateUser_passwordTooLong(t *testing.T) {
	// --- Given ---
	s := newTestServer()

	// --- When ---
	resp, err := s.CreateUser(context.Background(), &users.CreateUserRequest{
		Username: "alice",
		Password: strings.Repeat("p", 73),
	})

	// --- Then ---
	assert.ErrorIs(t, bcrypt.ErrPasswordTooLong, err)
	assert.False(t, resp.GetSuccess())
	assert.Equal(t, "Failed to hash password", resp.GetMessage())
	assert.Equal(t, "", resp.GetUserId())
	assert.Len(t, 0, s.users, "user stored despite hashing failure")
}

func Test_server_CreateUser_concurrent(t *testing.T) {
	t.Run("distinct usernames", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		const n = 8
		resps := make([]*users.CreateUserResponse, n)

		// --- When ---
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resps[i], _ = s.CreateUser(context.Background(), &users.CreateUserRequest{
					Username: fmt.Sprintf("user%d", i),
					Password: "pw",
				})
			}()
		}
		wg.Wait()

		// --- Then ---
		assert.Len(t, n, s.users)
		for i, resp := range resps {
			if assert.NotNil(t, resp) {
				assert.True(t, resp.GetSuccess(), "user%d: %s", i, resp.GetMessage())
			}
		}
	})

	t.Run("same username creates exactly one user", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		const n = 8
		resps := make([]*users.CreateUserResponse, n)

		// --- When ---
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resps[i], _ = s.CreateUser(context.Background(), &users.CreateUserRequest{
					Username: "alice",
					Password: fmt.Sprintf("pw%d", i),
				})
			}()
		}
		wg.Wait()

		// --- Then ---
		assert.Len(t, 1, s.users)
		succeeded := 0
		for _, resp := range resps {
			if assert.NotNil(t, resp) && resp.GetSuccess() {
				succeeded++
			}
		}
		assert.Equal(t, 1, succeeded)
	})
}

func Test_server_LoginUser_tabular(t *testing.T) {
	tests := []struct {
		testN string

		username    string
		password    string
		wantSuccess bool
		wantMessage string
	}{
		{"valid credentials", "alice", "secret123", true, "Login successful"},
		{"wrong password", "alice", "nope", false, "Invalid password"},
		{"unknown user", "bob", "secret123", false, "User not found"},
		{"empty password", "alice", "", false, "Invalid password"},
		{"empty username", "", "secret123", false, "User not found"},
		{"username in other case", "Alice", "secret123", false, "User not found"},
		{"password in other case", "alice", "SECRET123", false, "Invalid password"},
		{"password with extra suffix", "alice", "secret123 ", false, "Invalid password"},
		{"password is prefix of the real one", "alice", "secret12", false, "Invalid password"},
	}

	s := newTestServer()
	id := mustCreate(t, s, "alice", "secret123")

	for _, tc := range tests {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			s.users[id].Online = false
			succBefore, failBefore := counterValue(loginSuccess), counterValue(loginFailure)

			// --- When ---
			resp, err := s.LoginUser(context.Background(), &users.LoginUserRequest{
				Username: tc.username,
				Password: tc.password,
			})

			// --- Then ---
			assert.NoError(t, err)
			assert.Equal(t, tc.wantSuccess, resp.GetSuccess(), "message: %s", resp.GetMessage())
			assert.Equal(t, tc.wantMessage, resp.GetMessage())

			if !tc.wantSuccess {
				assert.Equal(t, "", resp.GetToken(), "token returned for failed login")
				assert.Equal(t, "", resp.GetUserId())
				assert.False(t, s.users[id].Online, "user marked online after failed login")
				assert.Equal(t, succBefore, counterValue(loginSuccess))
				assert.Equal(t, failBefore+1, counterValue(loginFailure))
				return
			}
			assert.Equal(t, id, resp.GetUserId())
			assert.True(t, s.users[id].Online, "user not marked online after login")
			assertValidToken(t, resp.GetToken(), id)
			assert.Equal(t, succBefore+1, counterValue(loginSuccess))
			assert.Equal(t, failBefore, counterValue(loginFailure))
		})
	}
}

func Test_server_LoginUser(t *testing.T) {
	t.Run("login marks only that user online", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		aliceID := mustCreate(t, s, "alice", "secret123")
		bobID := mustCreate(t, s, "bob", "secret456")

		// --- When ---
		resp := login(s, "alice", "secret123")

		// --- Then ---
		assert.True(t, resp.GetSuccess())
		assert.True(t, s.users[aliceID].Online)
		assert.False(t, s.users[bobID].Online)
	})

	t.Run("credentials are not interchangeable between users", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		mustCreate(t, s, "alice", "secret123")
		bobID := mustCreate(t, s, "bob", "secret456")

		// --- When ---
		wrong := login(s, "bob", "secret123")
		right := login(s, "bob", "secret456")

		// --- Then ---
		assert.False(t, wrong.GetSuccess())
		assert.True(t, right.GetSuccess())
		assert.Equal(t, bobID, right.GetUserId())
	})

	t.Run("repeated login keeps user online and issues valid tokens", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		id := mustCreate(t, s, "alice", "secret123")

		// --- When ---
		first := login(s, "alice", "secret123")
		second := login(s, "alice", "secret123")

		// --- Then ---
		assert.True(t, first.GetSuccess())
		assert.True(t, second.GetSuccess())
		assertValidToken(t, first.GetToken(), id)
		assertValidToken(t, second.GetToken(), id)
		assert.True(t, s.users[id].Online)
	})

	t.Run("no users registered", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()

		// --- When ---
		resp := login(s, "alice", "secret123")

		// --- Then ---
		assert.False(t, resp.GetSuccess())
		assert.Equal(t, "User not found", resp.GetMessage())
	})

	t.Run("token comes from the issuer hook", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		id := mustCreate(t, s, "alice", "secret123")
		mck := newIssuerMock(t)
		mck.On("Issue", id).Return("hook-token", nil).Once()
		s.issueToken = mck.Issue

		// --- When ---
		resp := login(s, "alice", "secret123")

		// --- Then ---
		assert.True(t, resp.GetSuccess())
		assert.Equal(t, "hook-token", resp.GetToken())
		assert.True(t, mck.AssertCallCount("Issue", 1))
	})

	t.Run("hook is not called for failed login", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		mustCreate(t, s, "alice", "secret123")
		mck := newIssuerMock(t)
		s.issueToken = mck.Issue

		// --- When ---
		resp := login(s, "alice", "nope")

		// --- Then ---
		assert.False(t, resp.GetSuccess())
		assert.True(t, mck.AssertCallCount("Issue", 0))
	})
}

func Test_server_LoginUser_tokenError(t *testing.T) {
	// --- Given ---
	errIssue := errors.New("signing failed")

	s := newTestServer()
	id := mustCreate(t, s, "alice", "secret123")
	mck := newIssuerMock(t)
	mck.On("Issue", id).Return("", errIssue).Once()
	s.issueToken = mck.Issue

	// --- When ---
	resp, err := s.LoginUser(context.Background(), &users.LoginUserRequest{
		Username: "alice",
		Password: "secret123",
	})

	// --- Then ---
	assert.ErrorIs(t, errIssue, err)
	assert.False(t, resp.GetSuccess())
	assert.Equal(t, "Failed to generate token", resp.GetMessage())
	assert.Equal(t, "", resp.GetToken())
	assert.Equal(t, "", resp.GetUserId())
	assert.False(t, s.users[id].Online, "user marked online without a token")
}

func Test_server_concurrent_mixed(t *testing.T) {
	// --- Given ---
	s := newTestServer()
	const bases = 4
	const newcomers = 8
	baseIDs := make([]string, bases)
	for i := range bases {
		baseIDs[i] = mustCreate(t, s, fmt.Sprintf("base%d", i), "pw")
	}

	creates := make([]*users.CreateUserResponse, newcomers)
	logins := make([]*users.LoginUserResponse, bases*3)
	gets := make([]*users.GetUserResponse, bases*3)
	getErrs := make([]error, bases*3)

	// --- When ---
	var wg sync.WaitGroup
	for i := range newcomers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			creates[i], _ = s.CreateUser(context.Background(), &users.CreateUserRequest{
				Username: fmt.Sprintf("new%d", i),
				Password: "pw",
			})
		}()
	}
	for i := range bases * 3 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			logins[i], _ = s.LoginUser(context.Background(), &users.LoginUserRequest{
				Username: fmt.Sprintf("base%d", i%bases),
				Password: "pw",
			})
		}()
		go func() {
			defer wg.Done()
			gets[i], getErrs[i] = s.GetUser(context.Background(), &users.GetUserRequest{
				UserId: baseIDs[i%bases],
			})
		}()
	}
	wg.Wait()

	// --- Then ---
	assert.Len(t, bases+newcomers, s.users)
	for i, resp := range creates {
		if assert.NotNil(t, resp) {
			assert.True(t, resp.GetSuccess(), "new%d: %s", i, resp.GetMessage())
		}
	}
	for i, resp := range logins {
		if assert.NotNil(t, resp) {
			assert.True(t, resp.GetSuccess(), "login %d: %s", i, resp.GetMessage())
			assert.Equal(t, baseIDs[i%bases], resp.GetUserId())
		}
	}
	for i, resp := range gets {
		assert.NoError(t, getErrs[i])
		if assert.NotNil(t, resp) {
			assert.Equal(t, baseIDs[i%bases], resp.GetUserId())
			assert.Equal(t, fmt.Sprintf("base%d", i%bases), resp.GetUsername())
		}
	}
	for _, id := range baseIDs {
		assert.True(t, s.users[id].Online)
	}
}

func Test_server_GetUser_concurrent(t *testing.T) {
	// --- Given ---
	s := newTestServer()
	id := mustCreate(t, s, "alice", "secret123")
	const readers = 4
	const writers = 4
	stop := make(chan struct{})
	readErrs := make(chan error, readers)
	creates := make([]*users.CreateUserResponse, writers)
	logins := make([]*users.LoginUserResponse, writers)

	// --- When ---
	var readWG sync.WaitGroup
	for range readers {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				req := &users.GetUserRequest{UserId: id}
				if _, err := s.GetUser(context.Background(), req); err != nil {
					readErrs <- err
					return
				}
			}
		}()
	}
	var writeWG sync.WaitGroup
	for i := range writers {
		writeWG.Add(1)
		go func() {
			defer writeWG.Done()
			creates[i], _ = s.CreateUser(context.Background(), &users.CreateUserRequest{
				Username: fmt.Sprintf("user%d", i),
				Password: "pw",
			})
			logins[i], _ = s.LoginUser(context.Background(), &users.LoginUserRequest{
				Username: "alice",
				Password: "secret123",
			})
		}()
	}
	writeWG.Wait()
	close(stop)
	readWG.Wait()
	close(readErrs)

	// --- Then ---
	for err := range readErrs {
		assert.NoError(t, err)
	}
	assert.Len(t, writers+1, s.users)
	for i := range writers {
		if assert.NotNil(t, creates[i]) {
			assert.True(t, creates[i].GetSuccess(), "user%d: %s", i, creates[i].GetMessage())
		}
		if assert.NotNil(t, logins[i]) {
			assert.True(t, logins[i].GetSuccess(), "login %d: %s", i, logins[i].GetMessage())
		}
	}
	got := must.Value(s.GetUser(context.Background(), &users.GetUserRequest{UserId: id}))
	assert.True(t, got.GetOnline())
}

func Test_server_GetUser(t *testing.T) {
	t.Run("existing user", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		id := mustCreate(t, s, "alice", "secret123")

		// --- When ---
		resp, err := s.GetUser(context.Background(), &users.GetUserRequest{UserId: id})

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "alice", resp.GetUsername())
		assert.Equal(t, id, resp.GetUserId())
		assert.Equal(t, "alice@example.com", resp.GetEmail())
		assert.False(t, resp.GetOnline())
	})

	t.Run("reflects online state after login", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		id := mustCreate(t, s, "alice", "secret123")
		assert.True(t, login(s, "alice", "secret123").GetSuccess())

		// --- When ---
		resp, err := s.GetUser(context.Background(), &users.GetUserRequest{UserId: id})

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, resp.GetOnline())
	})

	t.Run("missing user", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		mustCreate(t, s, "alice", "secret123")

		// --- When ---
		resp, err := s.GetUser(context.Background(), &users.GetUserRequest{UserId: "missing"})

		// --- Then ---
		assert.ErrorEqual(t, "user not found", err)
		assert.Nil(t, resp)
	})

	t.Run("empty user id", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()

		// --- When ---
		resp, err := s.GetUser(context.Background(), &users.GetUserRequest{})

		// --- Then ---
		assert.ErrorEqual(t, "user not found", err)
		assert.Nil(t, resp)
	})

	t.Run("username is not a valid id", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		mustCreate(t, s, "alice", "secret123")

		// --- When ---
		resp, err := s.GetUser(context.Background(), &users.GetUserRequest{UserId: "alice"})

		// --- Then ---
		assert.ErrorEqual(t, "user not found", err)
		assert.Nil(t, resp)
	})
}

func Test_server_generateJWT(t *testing.T) {
	t.Run("claims", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()

		// --- When ---
		have, err := s.generateJWT("u1")

		// --- Then ---
		assert.NoError(t, err)
		_, claims := parseToken(t, have, testSecret)
		assert.Len(t, 2, claims)
		assert.Equal(t, "u1", claims["user_id"])
		exp, err := claims.GetExpirationTime()
		assert.NoError(t, err)
		assert.NotNil(t, exp)
		assert.Within(t, time.Now().Add(24*time.Hour), "2s", exp.Time)
		assert.Recent(t, exp.Add(-24*time.Hour))
	})

	t.Run("signing method and header", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()

		// --- When ---
		have, err := s.generateJWT("u1")

		// --- Then ---
		assert.NoError(t, err)
		token, _ := parseToken(t, have, testSecret)
		assert.Equal(t, "HS256", token.Method.Alg())
		assert.Equal(t, "HS256", token.Header["alg"])
		assert.Equal(t, "JWT", token.Header["typ"])
		assert.Len(t, 3, strings.Split(have, "."))
	})

	t.Run("rejects other secret", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		tokenString, err := s.generateJWT("u1")
		assert.NoError(t, err)

		// --- When ---
		_, err = jwt.Parse(tokenString, func(*jwt.Token) (any, error) {
			return []byte("wrong-secret"), nil
		})

		// --- Then ---
		assert.ErrorIs(t, jwt.ErrSignatureInvalid, err)
	})

	t.Run("rejects other signing method", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()
		tokenString, err := s.generateJWT("u1")
		assert.NoError(t, err)

		// --- When ---
		_, err = jwt.Parse(tokenString, func(*jwt.Token) (any, error) {
			return []byte(testSecret), nil
		}, jwt.WithValidMethods([]string{jwt.SigningMethodHS512.Alg()}))

		// --- Then ---
		assert.ErrorIs(t, jwt.ErrTokenSignatureInvalid, err)
	})

	t.Run("signed with the configured secret", func(t *testing.T) {
		// --- Given ---
		s := newServer("other-secret")

		// --- When ---
		have, err := s.generateJWT("u1")

		// --- Then ---
		assert.NoError(t, err)
		_, claims := parseToken(t, have, "other-secret")
		assert.Equal(t, "u1", claims["user_id"])

		_, err = jwt.Parse(have, func(*jwt.Token) (any, error) {
			return []byte(testSecret), nil
		})
		assert.ErrorIs(t, jwt.ErrSignatureInvalid, err)
	})

	t.Run("different users get different tokens", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()

		// --- When ---
		a, errA := s.generateJWT("u1")
		b, errB := s.generateJWT("u2")

		// --- Then ---
		assert.NoError(t, errA)
		assert.NoError(t, errB)
		assert.NotEqual(t, a, b)
	})

	t.Run("newToken without hook uses generateJWT", func(t *testing.T) {
		// --- Given ---
		s := newTestServer()

		// --- When ---
		have, err := s.newToken("u1")

		// --- Then ---
		assert.NoError(t, err)
		_, claims := parseToken(t, have, testSecret)
		assert.Equal(t, "u1", claims["user_id"])
	})
}

func Test_jwtSecretFromEnv(t *testing.T) {
	t.Run("from environment", func(t *testing.T) {
		// --- Given ---
		buf := captureLog(t)
		getenv := func(key string) string {
			assert.Equal(t, "JWT_SECRET", key)
			return "from-env"
		}

		// --- When ---
		have := jwtSecretFromEnv(getenv)

		// --- Then ---
		assert.Equal(t, "from-env", have)
		assert.Equal(t, "", buf.String())
	})

	t.Run("default when unset", func(t *testing.T) {
		// --- Given ---
		buf := captureLog(t)

		// --- When ---
		have := jwtSecretFromEnv(func(string) string { return "" })

		// --- Then ---
		assert.Equal(t, "default_secret_change_me", have)
		assert.Equal(t, "WARNING: JWT_SECRET not set; using default for demo\n", buf.String())
	})

	t.Run("process environment", func(t *testing.T) {
		// --- Given ---
		captureLog(t)
		t.Setenv("JWT_SECRET", "process-secret")

		// --- When ---
		have := jwtSecretFromEnv(os.Getenv)

		// --- Then ---
		assert.Equal(t, "process-secret", have)
	})

	t.Run("tokens verify with the secret from environment", func(t *testing.T) {
		// --- Given ---
		s := newServer(jwtSecretFromEnv(func(string) string { return "from-env" }))
		s.hashCost = bcrypt.MinCost
		id := mustCreate(t, s, "alice", "secret123")

		// --- When ---
		resp := login(s, "alice", "secret123")

		// --- Then ---
		assert.True(t, resp.GetSuccess())
		_, claims := parseToken(t, resp.GetToken(), "from-env")
		assert.Equal(t, id, claims["user_id"])
	})

	t.Run("tokens verify with the default secret", func(t *testing.T) {
		// --- Given ---
		captureLog(t)
		s := newServer(jwtSecretFromEnv(func(string) string { return "" }))
		s.hashCost = bcrypt.MinCost
		id := mustCreate(t, s, "alice", "secret123")

		// --- When ---
		resp := login(s, "alice", "secret123")

		// --- Then ---
		assert.True(t, resp.GetSuccess())
		_, claims := parseToken(t, resp.GetToken(), "default_secret_change_me")
		assert.Equal(t, id, claims["user_id"])
	})
}

func Test_metricsAddrFromEnv(t *testing.T) {
	t.Run("from environment", func(t *testing.T) {
		// --- Given ---
		getenv := func(key string) string {
			assert.Equal(t, "METRICS_ADDR_USERS", key)
			return "127.0.0.1:1234"
		}

		// --- When ---
		have := metricsAddrFromEnv(getenv)

		// --- Then ---
		assert.Equal(t, "127.0.0.1:1234", have)
	})

	t.Run("default when unset", func(t *testing.T) {
		// --- When ---
		have := metricsAddrFromEnv(func(string) string { return "" })

		// --- Then ---
		assert.Equal(t, ":9091", have)
	})
}

func Test_registerMetrics(t *testing.T) {
	t.Run("registers both counters", func(t *testing.T) {
		// --- Given ---
		reg := prometheus.NewRegistry()

		// --- When ---
		registerMetrics(reg)

		// --- Then ---
		families, err := reg.Gather()
		assert.NoError(t, err)
		var names []string
		for _, mf := range families {
			names = append(names, mf.GetName())
		}
		assert.Has(t, "users_login_success_total", names)
		assert.Has(t, "users_login_failure_total", names)
	})

	t.Run("registering twice panics", func(t *testing.T) {
		// --- Given ---
		reg := prometheus.NewRegistry()
		registerMetrics(reg)

		// --- Then ---
		assert.Panic(t, func() { registerMetrics(reg) })
	})
}

func Test_metricsMux(t *testing.T) {
	// --- Given ---
	reg := prometheus.NewRegistry()
	registerMetrics(reg)
	base := http.NewServeMux()
	base.HandleFunc("/debug/vars", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("vars"))
	})
	mux := metricsMux(base, promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))

	t.Run("returns the given mux", func(t *testing.T) {
		assert.Same(t, base, mux)
	})

	t.Run("serves metrics", func(t *testing.T) {
		// --- Given ---
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)

		// --- When ---
		mux.ServeHTTP(rec, req)

		// --- Then ---
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contain(t, "users_login_success_total", rec.Body.String())
		assert.Contain(t, "users_login_failure_total", rec.Body.String())
	})

	t.Run("keeps routes already registered on the mux", func(t *testing.T) {
		// --- Given ---
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/debug/vars", nil)

		// --- When ---
		mux.ServeHTTP(rec, req)

		// --- Then ---
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "vars", rec.Body.String())
	})

	t.Run("other paths are not served", func(t *testing.T) {
		// --- Given ---
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)

		// --- When ---
		mux.ServeHTTP(rec, req)

		// --- Then ---
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}

func Test_serveMetrics(t *testing.T) {
	// --- Given ---
	buf := captureLog(t)

	// --- When ---
	err := serveMetrics("127.0.0.1:99999", http.NotFoundHandler())

	// --- Then ---
	assert.Error(t, err)
	assert.Contain(t, "Users metrics on 127.0.0.1:99999", buf.String())
}

// startServe runs serve on an in-memory listener and returns a client for it.
// The returned stop function cancels the server and returns its result.
func startServe(t *testing.T, srv *server) (users.UsersServiceClient, func() error) {
	t.Helper()

	lis := bufconn.Listen(1 << 20)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var serveErr error
	go func() {
		defer close(done)
		serveErr = serve(ctx, lis, srv)
	}()

	conn := must.Value(grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	))

	stop := func() error {
		t.Helper()
		_ = conn.Close()
		cancel()
		if !assert.ChannelWillClose(t, "10s", done) {
			t.FailNow()
		}
		return serveErr
	}
	t.Cleanup(func() {
		_ = conn.Close()
		cancel()
		assert.ChannelWillClose(t, "10s", done)
	})
	return users.NewUsersServiceClient(conn), stop
}

func Test_serve(t *testing.T) {
	t.Run("serves the users service over gRPC", func(t *testing.T) {
		// --- Given ---
		client, stop := startServe(t, newTestServer())
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		// --- When ---
		created, errC := client.CreateUser(ctx, &users.CreateUserRequest{
			Username: "alice",
			Password: "secret123",
			Email:    "alice@example.com",
		})
		logged, errL := client.LoginUser(ctx, &users.LoginUserRequest{
			Username: "alice",
			Password: "secret123",
		})
		got, errG := client.GetUser(ctx, &users.GetUserRequest{UserId: created.GetUserId()})
		_, errM := client.GetUser(ctx, &users.GetUserRequest{UserId: "missing"})

		// --- Then ---
		assert.NoError(t, errC)
		assert.True(t, created.GetSuccess())
		assert.NoError(t, errL)
		assert.True(t, logged.GetSuccess())
		assertValidToken(t, logged.GetToken(), created.GetUserId())
		assert.NoError(t, errG)
		assert.Equal(t, "alice", got.GetUsername())
		assert.Equal(t, "alice@example.com", got.GetEmail())
		assert.True(t, got.GetOnline())
		assert.ErrorContain(t, "user not found", errM)

		assert.NoError(t, stop())
	})

	t.Run("canceled context stops the server gracefully", func(t *testing.T) {
		// --- Given ---
		client, stop := startServe(t, newTestServer())
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err := client.GetUser(ctx, &users.GetUserRequest{UserId: "x"})
		assert.ErrorContain(t, "user not found", err)

		// --- When ---
		have := stop()

		// --- Then ---
		assert.NoError(t, have)
	})

	t.Run("context canceled before serving returns nil", func(t *testing.T) {
		// --- Given ---
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		// The stop races with the start of Serve, repeat to see both orders.
		for range 500 {
			// --- When ---
			have := serve(ctx, bufconn.Listen(1<<10), newTestServer())

			// --- Then ---
			if !assert.NoError(t, have) {
				break
			}
		}
	})

	t.Run("closed listener returns error", func(t *testing.T) {
		// --- Given ---
		lis := bufconn.Listen(1 << 10)
		must.Nil(lis.Close())

		// --- When ---
		have := serve(t.Context(), lis, newTestServer())

		// --- Then ---
		assert.Error(t, have)
	})
}
