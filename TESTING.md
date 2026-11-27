# KubeChat Testing Guide

## Unit Tests

Unit tests live next to the code of each service (`services/<name>/*_test.go`)
and need no running infrastructure and no Docker. They are written with
[github.com/ctx42/testing](https://github.com/ctx42/testing):

- `assert`: non-fatal assertions that take `t` (`assert.Equal`, `assert.JSON`,
  `assert.ErrorIs`, ...).
- `must`: helpers for test setup that panic on error (`must.Value`).
- `check`: comparison options such as `check.WithSkipUnexported()`.
- `mock`: expectation-based mocks (`m.On(...).Return(...)`) that fail the test
  on a missing, unexpected or mismatched call.
- `tester`: the `tester.T` interface taken by the mock constructors
  (`newUsersMock(t tester.T)`).

```bash
make test                                  # go test -race ./...
make cover                                 # coverage profile (coverage.out) and total
go test ./services/chat/                   # one service
go test -race -count=3 ./services/...      # race detector, repeated runs
go test -v -run '^Test_server_SendMessage$/stored_request' ./services/chat/   # one test or subtest
go tool cover -html=coverage.out           # HTML report after make cover
```

Subtest names are the subtest title with spaces replaced by underscores.

### Conventions

- Test functions are named `Test_<Func>` and `Test_<Type>_<Method>`, with an
  optional aspect after that (`Test_server_SendMessage_failures_tabular`).
  Table-driven tests end in `_tabular`.
- Each case is a `t.Run` subtest with `// --- Given ---`, `// --- When ---` and
  `// --- Then ---` sections.
- Assertions take the expected value first: `assert.Equal(t, want, have)`.
- Responses and payloads are compared as exact JSON (`assert.JSON`) and
  protobuf messages through their getters, never as raw structs.
- Tests do not sleep: they wait on channels or poll with a deadline, and the
  retry backoff of the media service runs on a fake clock. Some tests swap the
  global logger or read process-wide Prometheus metrics, so none of them call
  `t.Parallel()`.

### Test doubles

| Double | Used for |
|--------|----------|
| ctx42 mocks | gRPC clients and publishers: users and chat clients in the gateway, the message-store client in chat, the NATS publisher in presence, the NATS subscriber in message-store, the token issuer in users, the bucket bootstrap in media |
| Recording fakes | Presence client and message bus in the gateway, NATS publishers in chat and presence, the object store in media. They record calls so goroutine-driven tests can poll them |
| [miniredis](https://github.com/alicebob/miniredis) | Redis in the presence tests |
| [sqlmock](https://github.com/DATA-DOG/go-sqlmock) | Postgres in the message-store tests |
| In-test NATS server | A minimal NATS protocol server in `services/api-gateway/nats_test.go`, so a real `*nats.Conn` is tested (subscriptions removed on disconnect, publishing) |
| In-test S3 server | A fake S3 endpoint on `httptest` in `services/media/main_test.go`, so the real minio-go client behind the `s3Store` adapter is exercised |
| gRPC `bufconn` | In-memory gRPC listeners for round trips through the real server and client in chat, media, message-store, presence and users |
| Child process | `Test_main` in the gateway re-runs the test binary to check the fatal startup paths of `main()` |

### What is covered

- **api-gateway** (`auth_test.go`, `http_test.go`, `websocket_test.go`,
  `nats_test.go`, `helpers_test.go`): JWT verification (expiry, wrong secret,
  `alg: none`, bad claims), auth middleware, every HTTP handler and its error
  paths, history pagination parameters, the route table and metrics wiring,
  environment configuration, WebSocket message routing, read and write pumps
  (rate limit, replaced clients, close frames), NATS fan-out to clients and
  end-to-end WebSocket sessions (delivery, reconnect, disconnect cleanup).
- **users**: registration (duplicates, validation, bcrypt limits, concurrent
  use), login and issued JWT claims, `GetUser`, configuration helpers, metrics
  and the gRPC server lifecycle.
- **chat**: publishing to recipient and sender subjects, persistence and its
  failure handling, history mapping, configuration, gRPC wiring.
- **message-store** (`main_test.go`, `db_test.go`, `nats_test.go`,
  `run_test.go`): keyset vs offset pagination queries, limit clamping,
  idempotent inserts, error propagation, delete authorization, connection
  string and schema creation, NATS message handling, server lifecycle.
- **presence**: online/offline state in Redis, status events, behaviour when
  Redis fails, concurrent use, configuration and gRPC wiring.
- **media**: configuration (`S3_*` over deprecated `MINIO_*`), bucket bootstrap
  (create, public-read policy, retry with backoff, exhausted retries,
  cancelled context, invalid bucket name), the `s3Store` adapter, upload
  handling (methods, malformed forms, file names, content type, 10 MB limit),
  `GetMetadata` and a full upload, download and metadata round trip.

### Coverage

Statement coverage from `go test -cover ./services/...`:

| Service | Coverage |
|---------|----------|
| api-gateway | 98.4% |
| media | 89.0% |
| users | 87.8% or 88.8% |
| message-store | 85.3% or 86.0% |
| presence | 75.4% |
| chat | 70.3% |

The figures for users and message-store alternate between two values from run
to run: whether the final `return nil` of `serve` (users) and `run`
(message-store) is reached in the cancelled-context subtests depends on
goroutine timing. The other four did not change between runs. `make cover`
reports a total of about 89% for `./services/...`; with the generated protobuf
packages included (`./...`) the total drops to about 41%.

`main()` is not covered in chat, media, message-store, presence and users: it
binds fixed ports and calls `log.Fatalf`. Everything it calls is tested. In the
gateway only the success path of `main()` that serves on `:8080` is untested.
Generated protobuf packages have no tests.

Notes: the presence suite takes several seconds because of its Redis failure
cases, and `Test_initDB` in message-store expects nothing to listen on
`127.0.0.1:1`.

CI (`.github/workflows/ci.yml`) runs `go mod verify`, a `gofmt` check,
`go build`, `go vet` and `go test -race` with the same coverage summary as
`make cover`, on pushes to `main` or `master` and on every pull request.

The sections below describe manual checks against a running stack
(`docker-compose up` in `docker/`).

## API Testing

### 1. User Registration

```bash
curl -X POST http://localhost:8080/register \
  -H "Content-Type: application/json" \
  -d '{
    "username": "alice",
    "password": "password123",
    "email": "alice@example.com"
  }'
```

Expected response:
```json
{
  "user_id": "abc123...",
  "message": "User created successfully",
  "success": true
}
```

A failed registration (for example a duplicate username) is still HTTP 200,
with only a `message` and no `success` field.

### 2. User Login

```bash
curl -X POST http://localhost:8080/login \
  -H "Content-Type: application/json" \
  -d '{
    "username": "alice",
    "password": "password123"
  }'
```

Expected response:
```json
{
  "user_id": "abc123...",
  "token": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9...",
  "success": true,
  "message": "Login successful"
}
```

A failed login (unknown user, wrong password) is HTTP 200 with only a
`message`; no `token` is returned. Export `TOKEN` and the user IDs for the
commands below.

### 3. Chat History

History is returned newest first (`limit` defaults to 50, max 200). To load
older messages, pass the last message of the previous page as the cursor:
`before_id` is its `message_id` and `before` its `timestamp` in RFC 3339 form,
keeping the fractional seconds. The authenticated user must be one of the two
participants, otherwise the response is 403.

```bash
curl -H "Authorization: Bearer $TOKEN" \
  "http://localhost:8080/chat/history?user1=$ALICE&user2=$BOB&limit=20"

curl -H "Authorization: Bearer $TOKEN" \
  "http://localhost:8080/chat/history?user1=$ALICE&user2=$BOB&limit=20&before=2024-01-01T12:00:00Z&before_id=MESSAGE_ID"
```

The response is `{"messages": [...]}` with timestamps as `{"seconds": ..., "nanos": ...}`
objects; a conversation without messages returns `{}`.

### 4. Media Upload

Only available in the full stack (`docker/docker-compose.yml`), which includes
the object store. The gateway proxies the upload to the media service; the
file goes in the multipart field `file`, and files over 10 MB are rejected
with 413.

```bash
curl -H "Authorization: Bearer $TOKEN" -F "file=@photo.png" http://localhost:8080/upload
```

Expected response:
```json
{
  "media_id": "0b1f...-....png",
  "url": "http://localhost:9000/kubechat-media/0b1f...-....png"
}
```

The URL is public: `curl -O` on it works without credentials, while an
anonymous upload, delete or bucket listing against the object store is refused.

## WebSocket Testing

### Connect to WebSocket

```javascript
const ws = new WebSocket('ws://localhost:8080/ws?token=JWT_TOKEN');

ws.onopen = function(event) {
    console.log('Connected to WebSocket');
    
    // Send a message
    ws.send(JSON.stringify({
        type: 'send_message',
        content: {
            recipient_id: 'RECIPIENT_USER_ID',
            message: 'Hello, World!'
        }
    }));
};

ws.onmessage = function(event) {
    const data = JSON.parse(event.data);
    console.log('Received:', data);
};
```

The server sends `new_message` (also to the sender), `user_status`,
`online_users`, `typing_event` and `read_receipt` frames. Timestamps inside
them are `{"seconds", "nanos"}` objects. Each connection is limited to 5
messages per second (burst of 5); frames over the limit are dropped.

### Get Online Users

```javascript
ws.send(JSON.stringify({
    type: 'get_online_users'
}));
```

## gRPC Testing

### Install grpcurl

```bash
go install github.com/fullstorydev/grpcurl/cmd/grpcurl@latest
```

The services do not enable gRPC reflection, so run grpcurl from the repository
root and point it at the proto files with `-import-path` and `-proto`.

### Test Users Service

```bash
# Create user
grpcurl -plaintext -import-path proto/users -proto users.proto -d '{
  "username": "bob",
  "password": "password123",
  "email": "bob@example.com"
}' localhost:50051 users.UsersService/CreateUser

# Login user
grpcurl -plaintext -import-path proto/users -proto users.proto -d '{
  "username": "bob",
  "password": "password123"
}' localhost:50051 users.UsersService/LoginUser

# Get user
grpcurl -plaintext -import-path proto/users -proto users.proto -d '{
  "user_id": "USER_ID_HERE"
}' localhost:50051 users.UsersService/GetUser
```

### Test Presence Service

```bash
# Set user online
grpcurl -plaintext -import-path proto/presence -proto presence.proto -d '{
  "user_id": "USER_ID_HERE"
}' localhost:50052 presence.PresenceService/SetUserOnline

# Get user status
grpcurl -plaintext -import-path proto/presence -proto presence.proto -d '{
  "user_id": "USER_ID_HERE"
}' localhost:50052 presence.PresenceService/GetUserStatus

# Get online users
grpcurl -plaintext -import-path proto/presence -proto presence.proto -d '{}' localhost:50052 presence.PresenceService/GetOnlineUsers
```

### Test Chat Service

```bash
# Send message
grpcurl -plaintext -import-path proto/chat -proto chat.proto -d '{
  "sender_id": "SENDER_ID",
  "recipient_id": "RECIPIENT_ID",
  "message": "Hello from gRPC!"
}' localhost:50053 chat.ChatService/SendMessage

# Get message history
grpcurl -plaintext -import-path proto/chat -proto chat.proto -d '{
  "user_id1": "USER1_ID",
  "user_id2": "USER2_ID",
  "limit": 10
}' localhost:50053 chat.ChatService/GetMessageHistory
```

## NATS Testing

### Install NATS CLI

```bash
go install github.com/nats-io/natscli/nats@latest
```

### Subscribe to Messages

```bash
# Subscribe to user status updates
nats sub "users.status"

# Subscribe to chat messages for a specific user
nats sub "chat.messages.USER_ID"
```

### Publish Test Messages

```bash
# Publish user status
nats pub "users.status" '{"user_id":"test123","online":true,"timestamp":{"seconds":1704110400}}'

# Publish chat message
nats pub "chat.messages.USER_ID" '{"message_id":"msg123","sender_id":"sender123","recipient_id":"USER_ID","content":"Test message","timestamp":{"seconds":1704110400}}'
```

message-store-service subscribes to `chat.messages.*` and stores every valid
JSON message it sees, so the chat message above also ends up in the `messages`
table.

## Integration Testing

### Test Complete Chat Flow

1. Register two users (Alice and Bob)
2. Login both users to get user IDs
3. Connect both users via WebSocket
4. Send message from Alice to Bob
5. Verify Bob receives the message
6. Check message history
7. Verify presence updates

### Load Testing

```bash
# Install hey for load testing
go install github.com/rakyll/hey@latest

# Test user registration endpoint
hey -n 100 -c 10 -m POST -H "Content-Type: application/json" \
  -d '{"username":"user","password":"pass","email":"user@test.com"}' \
  http://localhost:8080/register

# Test user login endpoint
hey -n 100 -c 10 -m POST -H "Content-Type: application/json" \
  -d '{"username":"alice","password":"password123"}' \
  http://localhost:8080/login
```

## Monitoring

### Check Service Health

```bash
# Check if all services are running
docker-compose -f docker/docker-compose.yml ps

# Or in Kubernetes
kubectl get pods -n kubechat
```

### NATS Monitoring

Access NATS monitoring at: http://localhost:8222

### Object Store

The RustFS web console is at http://localhost:9001/rustfs/console/ (development credentials
`rustfsdev` / `rustfsdevsecret`, see [DEPLOYMENT.md](DEPLOYMENT.md)). Uploaded
files are in the `kubechat-media` bucket.

### Database Monitoring

```bash
# Connect to PostgreSQL
docker-compose -f docker/docker-compose.yml exec postgres psql -U user -d kubechat

# Check messages table
SELECT COUNT(*) FROM messages;
SELECT * FROM messages ORDER BY timestamp DESC LIMIT 10;
```

## Performance Testing

### WebSocket Connection Test

```javascript
// Test multiple simultaneous connections. tokens holds one JWT per user
// (obtained via /login): the gateway keeps one connection per user and closes
// the previous one when the same user connects again.
const connections = [];
for (let i = 0; i < 100; i++) {
    const ws = new WebSocket(`ws://localhost:8080/ws?token=${tokens[i]}`);
    connections.push(ws);
}
```

### Message Throughput Test

```bash
# Use NATS bench for testing message throughput
nats bench pub "chat.messages.test" --msgs 10000 --size 1024
```

The benchmark payloads are not JSON, so message-store-service logs
`Failed to unmarshal message` for each of them and stores nothing.