package main

import (
	"database/sql"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/must"
	"github.com/prometheus/client_golang/prometheus"
)

const defaultConnStr = "postgres://user:password@postgres:5432/kubechat?sslmode=disable"

// clearDBEnv resets all database environment variables for the test.
func clearDBEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"DB_HOST", "DB_PORT", "DB_USER", "DB_PASSWORD", "DB_NAME",
	} {
		t.Setenv(key, "")
	}
}

// opener returns a database opener which records its arguments and hands out
// db and err.
type opener struct {
	driver string
	dsn    string
	calls  int
	db     *sql.DB
	err    error
}

func (o *opener) open(driverName, dsn string) (*sql.DB, error) {
	o.calls++
	o.driver, o.dsn = driverName, dsn
	return o.db, o.err
}

func Test_envOr(t *testing.T) {
	t.Run("returns the value when set", func(t *testing.T) {
		// --- Given ---
		t.Setenv("MSGSTORE_TEST_VAR", "value")

		// --- When ---
		have := envOr("MSGSTORE_TEST_VAR", "default")

		// --- Then ---
		assert.Equal(t, "value", have)
	})

	t.Run("returns the default when empty", func(t *testing.T) {
		// --- Given ---
		t.Setenv("MSGSTORE_TEST_VAR", "")

		// --- When ---
		have := envOr("MSGSTORE_TEST_VAR", "default")

		// --- Then ---
		assert.Equal(t, "default", have)
	})
}

func Test_dbConnStr_tabular(t *testing.T) {
	tt := []struct {
		testN string

		env  map[string]string
		want string
	}{
		{"defaults", nil, defaultConnStr},
		{
			"all variables set",
			map[string]string{
				"DB_HOST": "db.internal", "DB_PORT": "6543", "DB_USER": "chat",
				"DB_PASSWORD": "s3cret", "DB_NAME": "messages",
			},
			"postgres://chat:s3cret@db.internal:6543/messages?sslmode=disable",
		},
		{
			"only host set",
			map[string]string{"DB_HOST": "localhost"},
			"postgres://user:password@localhost:5432/kubechat?sslmode=disable",
		},
		{
			"only port set",
			map[string]string{"DB_PORT": "6543"},
			"postgres://user:password@postgres:6543/kubechat?sslmode=disable",
		},
		{
			"only user set",
			map[string]string{"DB_USER": "chat"},
			"postgres://chat:password@postgres:5432/kubechat?sslmode=disable",
		},
		{
			"only password set",
			map[string]string{"DB_PASSWORD": "s3cret"},
			"postgres://user:s3cret@postgres:5432/kubechat?sslmode=disable",
		},
		{
			"only name set",
			map[string]string{"DB_NAME": "messages"},
			"postgres://user:password@postgres:5432/messages?sslmode=disable",
		},
	}
	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			clearDBEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			// --- When ---
			have := dbConnStr()

			// --- Then ---
			assert.Equal(t, tc.want, have)
		})
	}
}

func Test_createSchema(t *testing.T) {
	t.Run("creates the messages table", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		mck.ExpectExec(regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS messages")).
			WillReturnResult(sqlmock.NewResult(0, 0))

		// --- When ---
		err := createSchema(s.db)

		// --- Then ---
		assert.NoError(t, err)
	})

	// StoreMessage relies on ON CONFLICT (message_id), which requires a unique
	// constraint on the column.
	t.Run("message_id is unique", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		mck.ExpectExec(regexp.QuoteMeta(
			"message_id VARCHAR(255) UNIQUE NOT NULL",
		)).WillReturnResult(sqlmock.NewResult(0, 0))

		// --- When ---
		err := createSchema(s.db)

		// --- Then ---
		assert.NoError(t, err)
	})

	t.Run("defines all columns used by the queries", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		mck.ExpectExec(`id SERIAL PRIMARY KEY, ` +
			`message_id VARCHAR\(255\) UNIQUE NOT NULL, ` +
			`sender_id VARCHAR\(255\) NOT NULL, ` +
			`recipient_id VARCHAR\(255\) NOT NULL, ` +
			`content TEXT NOT NULL, ` +
			`timestamp TIMESTAMP NOT NULL, ` +
			`created_at TIMESTAMP NOT NULL`).
			WillReturnResult(sqlmock.NewResult(0, 0))

		// --- When ---
		err := createSchema(s.db)

		// --- Then ---
		assert.NoError(t, err)
	})

	t.Run("returns the database error", func(t *testing.T) {
		// --- Given ---
		s, mck := newMockDB(t)
		errDB := errors.New("permission denied")
		mck.ExpectExec(regexp.QuoteMeta("CREATE TABLE")).WillReturnError(errDB)

		// --- When ---
		err := createSchema(s.db)

		// --- Then ---
		assert.ErrorIs(t, errDB, err)
	})
}

func Test_connectDB(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		// --- Given ---
		clearDBEnv(t)
		s, mck := newMockDBWithPings(t, true)
		mck.ExpectPing()
		mck.ExpectExec(regexp.QuoteMeta("CREATE TABLE IF NOT EXISTS messages")).
			WillReturnResult(sqlmock.NewResult(0, 0))
		opn := &opener{db: s.db}
		logs := captureLog(t)

		// --- When ---
		db, err := connectDB(opn.open)

		// --- Then ---
		assert.NoError(t, err)
		assert.Same(t, s.db, db)
		assert.Equal(t, 1, opn.calls)
		assert.Equal(t, "postgres", opn.driver)
		assert.Equal(t, defaultConnStr, opn.dsn)
		assert.Contain(t,
			"Successfully connected to database and created tables", logs.String())
	})

	t.Run("uses the environment configuration", func(t *testing.T) {
		// --- Given ---
		clearDBEnv(t)
		t.Setenv("DB_HOST", "db.internal")
		t.Setenv("DB_PORT", "6543")
		t.Setenv("DB_USER", "chat")
		t.Setenv("DB_PASSWORD", "s3cret")
		t.Setenv("DB_NAME", "messages")
		s, mck := newMockDBWithPings(t, true)
		mck.ExpectPing()
		mck.ExpectExec("CREATE TABLE").WillReturnResult(sqlmock.NewResult(0, 0))
		opn := &opener{db: s.db}

		// --- When ---
		_, err := connectDB(opn.open)

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t,
			"postgres://chat:s3cret@db.internal:6543/messages?sslmode=disable",
			opn.dsn)
	})

	t.Run("open error", func(t *testing.T) {
		// --- Given ---
		clearDBEnv(t)
		errOpen := errors.New("unknown driver")
		opn := &opener{err: errOpen}
		logs := captureLog(t)

		// --- When ---
		db, err := connectDB(opn.open)

		// --- Then ---
		assert.ErrorIs(t, errOpen, err)
		assert.Nil(t, db)
		assert.Contain(t,
			"Failed to open database connection: unknown driver", logs.String())
	})

	t.Run("ping error closes the database", func(t *testing.T) {
		// --- Given ---
		clearDBEnv(t)
		s, mck := newMockDBWithPings(t, true)
		errPing := errors.New("connection refused")
		mck.ExpectPing().WillReturnError(errPing)
		mck.ExpectClose()
		opn := &opener{db: s.db}
		logs := captureLog(t)

		// --- When ---
		db, err := connectDB(opn.open)

		// --- Then ---
		assert.ErrorIs(t, errPing, err)
		assert.Nil(t, db)
		assert.Contain(t,
			"Failed to ping database: connection refused", logs.String())
	})

	t.Run("schema error closes the database", func(t *testing.T) {
		// --- Given ---
		clearDBEnv(t)
		s, mck := newMockDBWithPings(t, true)
		errSchema := errors.New("permission denied")
		mck.ExpectPing()
		mck.ExpectExec(regexp.QuoteMeta("CREATE TABLE")).
			WillReturnError(errSchema)
		mck.ExpectClose()
		opn := &opener{db: s.db}
		logs := captureLog(t)

		// --- When ---
		db, err := connectDB(opn.open)

		// --- Then ---
		assert.ErrorIs(t, errSchema, err)
		assert.Nil(t, db)
		assert.Contain(t, "Failed to create table: permission denied", logs.String())
	})
}

func Test_initDB(t *testing.T) {
	t.Run("unreachable database", func(t *testing.T) {
		// --- Given ---
		clearDBEnv(t)
		t.Setenv("DB_HOST", "127.0.0.1")
		t.Setenv("DB_PORT", "1")
		logs := captureLog(t)

		// --- When ---
		db, err := initDB()

		// --- Then ---
		assert.Error(t, err)
		assert.Nil(t, db)
		assert.Contain(t, "Attempting to connect to database", logs.String())
		assert.Contain(t, "@127.0.0.1:1/kubechat", logs.String())
		assert.Contain(t, "Failed to ping database", logs.String())
	})

	t.Run("invalid connection string", func(t *testing.T) {
		// --- Given ---
		clearDBEnv(t)
		t.Setenv("DB_HOST", "127.0.0.1")
		t.Setenv("DB_PORT", "not-a-port")
		logs := captureLog(t)

		// --- When ---
		db, err := initDB()

		// --- Then ---
		assert.ErrorContain(t, "invalid port", err)
		assert.Nil(t, db)
		assert.Contain(t, "Failed to ping database", logs.String())
	})
}

func Test_dbQueryLatency(t *testing.T) {
	// --- Given ---
	reg := prometheus.NewRegistry()
	must.Nil(reg.Register(dbQueryLatency))

	// --- When ---
	fams := must.Value(reg.Gather())

	// --- Then ---
	assert.Len(t, 1, fams)
	assert.Equal(t, "messagestore_db_query_seconds", fams[0].GetName())
}
