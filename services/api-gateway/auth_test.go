package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/must"
	"github.com/golang-jwt/jwt/v5"
)

func Test_userIDFromContext(t *testing.T) {
	t.Run("set", func(t *testing.T) {
		// --- Given ---
		ctx := context.WithValue(context.Background(), userIDKey, "alice")

		// --- When ---
		have := userIDFromContext(ctx)

		// --- Then ---
		assert.Equal(t, "alice", have)
	})

	t.Run("missing", func(t *testing.T) {
		// --- When ---
		have := userIDFromContext(context.Background())

		// --- Then ---
		assert.Equal(t, "", have)
	})

	t.Run("not a string", func(t *testing.T) {
		// --- Given ---
		ctx := context.WithValue(context.Background(), userIDKey, 42)

		// --- When ---
		have := userIDFromContext(ctx)

		// --- Then ---
		assert.Equal(t, "", have)
	})

	t.Run("plain string key is not the gateway key", func(t *testing.T) {
		// --- Given ---
		ctx := context.WithValue(context.Background(), "user_id", "alice")

		// --- When ---
		have := userIDFromContext(ctx)

		// --- Then ---
		assert.Equal(t, "", have)
	})
}

func Test_Gateway_verifyToken(t *testing.T) {
	t.Run("valid token", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)

		// --- When ---
		have, err := g.verifyToken(validToken(t, "alice"))

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "alice", have)
	})

	t.Run("token valid for a few more seconds", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		tok := makeToken(t, jwt.SigningMethodHS256, testSecret, jwt.MapClaims{
			"user_id": "alice", "exp": time.Now().Add(5 * time.Second).Unix(),
		})

		// --- When ---
		have, err := g.verifyToken(tok)

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "alice", have)
	})

	t.Run("other HMAC variant", func(t *testing.T) {
		// --- Given ---
		g := newTestGateway(t)
		tok := makeToken(t, jwt.SigningMethodHS512, testSecret, jwt.MapClaims{
			"user_id": "alice", "exp": time.Now().Add(time.Hour).Unix(),
		})

		// --- When ---
		have, err := g.verifyToken(tok)

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "alice", have)
	})
}

func Test_Gateway_verifyToken_error_tabular(t *testing.T) {
	future := time.Now().Add(time.Hour).Unix()
	ecKey := must.Value(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))

	tt := []struct {
		testN string

		token   func(t *testing.T) string
		wantIs  error
		wantMsg string
	}{
		{
			testN: "expired token",
			token: func(t *testing.T) string {
				return makeToken(t, jwt.SigningMethodHS256, testSecret, jwt.MapClaims{
					"user_id": "alice", "exp": time.Now().Add(-time.Minute).Unix(),
				})
			},
			wantIs: jwt.ErrTokenExpired,
		},
		{
			testN: "not valid yet",
			token: func(t *testing.T) string {
				return makeToken(t, jwt.SigningMethodHS256, testSecret, jwt.MapClaims{
					"user_id": "alice", "exp": future, "nbf": time.Now().Add(time.Hour).Unix(),
				})
			},
			wantIs: jwt.ErrTokenNotValidYet,
		},
		{
			testN: "wrong secret",
			token: func(t *testing.T) string {
				return makeToken(t, jwt.SigningMethodHS256, []byte("other"), jwt.MapClaims{
					"user_id": "alice", "exp": future,
				})
			},
			wantIs: jwt.ErrTokenSignatureInvalid,
		},
		{
			testN: "alg none is rejected",
			token: func(t *testing.T) string {
				return makeToken(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, jwt.MapClaims{
					"user_id": "alice", "exp": future,
				})
			},
			wantIs:  jwt.ErrTokenUnverifiable,
			wantMsg: "unexpected signing method: none",
		},
		{
			testN: "asymmetric algorithm is rejected",
			token: func(t *testing.T) string {
				return makeToken(t, jwt.SigningMethodES256, ecKey, jwt.MapClaims{
					"user_id": "alice", "exp": future,
				})
			},
			wantIs:  jwt.ErrTokenUnverifiable,
			wantMsg: "unexpected signing method: ES256",
		},
		{
			testN: "missing user_id claim",
			token: func(t *testing.T) string {
				return makeToken(t, jwt.SigningMethodHS256, testSecret, jwt.MapClaims{"exp": future})
			},
			wantMsg: "invalid token claims",
		},
		{
			testN: "non-string user_id claim",
			token: func(t *testing.T) string {
				return makeToken(t, jwt.SigningMethodHS256, testSecret, jwt.MapClaims{
					"user_id": 42, "exp": future,
				})
			},
			wantMsg: "invalid token claims",
		},
		{
			testN:  "garbage",
			token:  func(*testing.T) string { return "not.a.jwt" },
			wantIs: jwt.ErrTokenMalformed,
		},
		{
			testN:  "empty",
			token:  func(*testing.T) string { return "" },
			wantIs: jwt.ErrTokenMalformed,
		},
		{
			testN: "tampered payload",
			token: func(t *testing.T) string {
				// Header and signature of a token for alice, payload of one for mallory.
				alice := strings.Split(validToken(t, "alice"), ".")
				mallory := strings.Split(validToken(t, "mallory"), ".")
				return alice[0] + "." + mallory[1] + "." + alice[2]
			},
			wantIs: jwt.ErrTokenSignatureInvalid,
		},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			g := newTestGateway(t)

			// --- When ---
			have, err := g.verifyToken(tc.token(t))

			// --- Then ---
			assert.Error(t, err)
			if tc.wantIs != nil {
				assert.ErrorIs(t, tc.wantIs, err)
			}
			if tc.wantMsg != "" {
				assert.ErrorContain(t, tc.wantMsg, err)
			}
			assert.Equal(t, "", have)
		})
	}
}

func Test_Gateway_authMiddleware_tabular(t *testing.T) {
	alice := func(t *testing.T) string { return validToken(t, "alice") }
	bob := func(t *testing.T) string { return validToken(t, "bob") }

	tt := []struct {
		testN string

		header     func(t *testing.T) string
		query      func(t *testing.T) string
		wantStatus int
		wantUser   string
		wantBody   string
	}{
		{
			testN:      "bearer header",
			header:     func(t *testing.T) string { return "Bearer " + alice(t) },
			wantStatus: http.StatusOK,
			wantUser:   "alice",
		},
		{
			testN:      "query param",
			query:      alice,
			wantStatus: http.StatusOK,
			wantUser:   "alice",
		},
		{
			testN:      "no token",
			wantStatus: http.StatusUnauthorized,
			wantBody:   "Unauthorized: Token required\n",
		},
		{
			testN:      "invalid token",
			header:     func(*testing.T) string { return "Bearer nope" },
			wantStatus: http.StatusUnauthorized,
			wantBody:   "Unauthorized: Invalid token\n",
		},
		{
			testN:      "non-bearer header falls back to query",
			header:     func(*testing.T) string { return "Basic abc" },
			query:      alice,
			wantStatus: http.StatusOK,
			wantUser:   "alice",
		},
		{
			testN:      "bearer header takes precedence over query",
			header:     func(t *testing.T) string { return "Bearer " + alice(t) },
			query:      bob,
			wantStatus: http.StatusOK,
			wantUser:   "alice",
		},
		{
			testN:      "invalid bearer header does not fall back to query",
			header:     func(*testing.T) string { return "Bearer nope" },
			query:      alice,
			wantStatus: http.StatusUnauthorized,
			wantBody:   "Unauthorized: Invalid token\n",
		},
		{
			testN:      "bearer prefix without token",
			header:     func(*testing.T) string { return "Bearer " },
			wantStatus: http.StatusUnauthorized,
			wantBody:   "Unauthorized: Token required\n",
		},
		{
			testN:      "bearer prefix without token falls back to query",
			header:     func(*testing.T) string { return "Bearer " },
			query:      alice,
			wantStatus: http.StatusOK,
			wantUser:   "alice",
		},
		{
			testN:      "scheme is case sensitive",
			header:     func(t *testing.T) string { return "bearer " + alice(t) },
			wantStatus: http.StatusUnauthorized,
			wantBody:   "Unauthorized: Token required\n",
		},
		{
			testN:      "empty query token",
			query:      func(*testing.T) string { return "" },
			wantStatus: http.StatusUnauthorized,
			wantBody:   "Unauthorized: Token required\n",
		},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			g := newTestGateway(t)

			var called bool
			var haveUser string
			h := g.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
				called = true
				haveUser = userIDFromContext(r.Context())
			})

			target := "/x"
			if tc.query != nil {
				target += "?token=" + tc.query(t)
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			if tc.header != nil {
				req.Header.Set("Authorization", tc.header(t))
			}
			rec := httptest.NewRecorder()

			// --- When ---
			h(rec, req)

			// --- Then ---
			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantStatus == http.StatusOK, called)
			assert.Equal(t, tc.wantUser, haveUser)
			if tc.wantBody != "" {
				assert.Equal(t, tc.wantBody, rec.Body.String())
			}
		})
	}
}
