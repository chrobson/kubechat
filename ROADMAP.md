# KubeChat Roadmap

This roadmap lists the open work on KubeChat, grouped by theme and ordered by priority inside each theme. Every item describes what the code does today and a concrete change, and is rated by **Impact** (high, medium, low: how much it improves correctness, safety or the product) and **Effort** (S: under two hours, M: under two days, L: more). The top of the document picks the ten most valuable next steps, and the end groups all items into milestones.

## Top 10 next steps

| # | Item | Why it matters | Impact | Effort |
|---|------|----------------|--------|--------|
| 1 | [Require a real JWT secret and validate token claims](#require-a-real-jwt-secret-and-validate-token-claims) | The Kubernetes deployment signs tokens with a secret committed to the repository, so anyone can forge a token for any user | high | S |
| 2 | [Fix stored XSS in the web client](#fix-stored-xss-in-the-web-client) | Any registered user can run script in every recipient's session and steal their token | high | S |
| 3 | [Stop message-store from running without a database](#stop-message-store-from-running-without-a-database) | Seen in a real run: every message was dropped while the API reported success; the start order is now guarded outside the service, the service itself is unchanged | high | S |
| 4 | [Persist messages before fanning them out](#persist-messages-before-fanning-them-out) | Senders are told a message was sent even when it was never stored, and any NATS payload can write a bogus row into history | high | M |
| 5 | [Persist users in Postgres with random IDs](#persist-users-in-postgres-with-random-ids) | After a restart anyone can re-register a name and take over its ID and history, and two replicas disagree on who exists | high | M |
| 6 | [Make NATS connections resilient](#make-nats-connections-resilient) | After two minutes of NATS downtime services stay up but deliver nothing until restarted | high | S |
| 7 | [Add WebSocket keepalives, deadlines and frame limits](#add-websocket-keepalives-deadlines-and-frame-limits) | Dead connections leak resources and one client can send frames of any size | high | S |
| 8 | [Complete the Kubernetes manifests](#complete-the-kubernetes-manifests) | Presence crash-loops in the cluster because Redis is not deployed, and no manifest has run on a cluster yet | high | S |
| 9 | [Lock down internal ports and authenticate service traffic](#lock-down-internal-ports-and-authenticate-service-traffic) | Backends trust every caller and compose publishes their ports on the host; closing those ports alone is S | high | M |
| 10 | [Build media keys and URLs that always resolve](#build-media-keys-and-urls-that-always-resolve) | An upload whose file extension contains `#`, `?` or `%` succeeds but returns a link that cannot be opened | medium | S |

Ranks 1 to 5 are the blockers: token forgery, script injection, account takeover and silent message loss. Ranks 6 to 9 follow by value for effort. Rank 10 is a confirmed defect that loses an upload and is small to fix; it took the place of graceful shutdown, which now leads the rest of Milestone 1.

## Reliability and correctness

### Stop message-store from running without a database
- **Today:** `connectDB` in `services/message-store/main.go` pings once; on failure `main` continues with a nil database, after which `StoreMessage` logs the message body and returns `Success: true` and `GetMessageHistory` returns an empty page. On a fresh volume this happened in practice: delivery worked, nothing was stored and `/chat/history` returned `{}`. The three compose files now gate the service on a Postgres healthcheck and `k8s/message-store-service.yaml` waits in an init container, which covers `docker compose up` and pod starts only; a start in any other order, such as a manual run or a restart while Postgres is down, still drops every message. `dbConnStr` also ignores the `DATABASE_URL` that the compose files and the manifest set, and `connectDB` logs the connection string with its password.
- **Proposal:** Retry `PingContext` with a bounded backoff and exit non-zero when the database stays unreachable, return `codes.Unavailable` instead of the nil-database branches, and read `DATABASE_URL` with a `DB_*` fallback. Stop logging the connection string and message content; the init container can go once the service retries.
- **Impact:** high, **Effort:** S

### Persist messages before fanning them out
- **Today:** `SendMessage` in `services/chat/main.go` publishes to NATS first, then calls `StoreMessage` and only logs a failure before returning `Success: true`, so a message can be delivered live and be missing from history. `subscribeToMessages` in `services/message-store/main.go` also stores every copy seen on `chat.messages.*`, so each message reaches `StoreMessage` three times (hidden by `ON CONFLICT`) and any NATS publisher can write into history. `handleChatMessage` checks no fields: a payload of `{}` or `null` is inserted with an empty message ID and a 1970 timestamp, and that row then swallows every later message without an ID through `ON CONFLICT DO NOTHING`.
- **Proposal:** Make the insert the commit point: store first, return `codes.Unavailable` when it fails, and publish only after success. Remove `subscribeToMessages` and `handleChatMessage` so chat is the single writer, let `StoreMessage` reject a request without message ID, sender, recipient or timestamp, and update the chat test that expects a store failure to be non-fatal.
- **Impact:** high, **Effort:** M

### Persist users in Postgres with random IDs
- **Today:** Accounts live in the `users` map of `server` in `services/users/main.go` while `k8s/users-service.yaml` runs two replicas, so login succeeds or fails depending on which pod a gateway is pinned to, and every restart wipes all accounts. `generateUserID` hashes the username, so after a wipe whoever re-registers a name receives the old user ID and that user's stored history; `createDemoUsers` in `demo/index.html` re-creates alice, bob and charlie with a known password on every page load.
- **Proposal:** Add a `users` table with `UNIQUE(username)` behind a small repository interface (keep an in-memory implementation for unit tests) and issue random IDs with the existing, unused `generateID`. Remove or flag-gate `createDemoUsers`, and set `replicas: 1` until this lands.
- **Impact:** high, **Effort:** M

### Make NATS connections resilient
- **Today:** The gateway, chat, message-store and presence each call `nats.Connect` in `main` with default options (60 reconnect attempts, 2 s apart) and no handlers, so after about two minutes of NATS downtime the connection closes for good while the process looks healthy. In the gateway, `subscribeToUserMessages` and `subscribeToUserEvents` return nil on error and `handleWebSocket` registers the client anyway; `subscribeToUserStatus` ignores its subscription error, and `subscribeToMessages` in message-store only logs one.
- **Proposal:** Connect with `nats.MaxReconnects(-1)`, a jittered `ReconnectWait`, `RetryOnFailedConnect(true)` and Disconnect, Reconnect, Closed and Error handlers that log and feed readiness (exit on Closed). Close the WebSocket with an error code when either subscription fails, and treat a failed startup subscription as fatal.
- **Impact:** high, **Effort:** S

### Add WebSocket keepalives, deadlines and frame limits
- **Today:** `readPump` in `services/api-gateway/main.go` blocks in `ReadJSON` with no read deadline, pong handler or `SetReadLimit`, and `writePump` writes without a deadline. Half-open connections therefore leak goroutines, NATS subscriptions and an online presence entry, and one client can send an arbitrarily large frame. The token is checked only at upgrade in `handleWebSocket`, and `upgrader.CheckOrigin` accepts every origin.
- **Proposal:** Apply the standard gorilla pattern: `SetReadLimit` (16 to 64 KiB), a read deadline extended by `SetPongHandler`, a ping ticker in `writePump` and `SetWriteDeadline` before each write. Record the token expiry on `Client` and close the socket when it passes, and read allowed origins from an `ALLOWED_ORIGINS` variable.
- **Impact:** high, **Effort:** S

### Build media keys and URLs that always resolve
- **Today:** `handleUpload` in `services/media/main.go` builds the object key from a UUID plus `filepath.Ext` of the client's file name, and both `handleUpload` and `GetMetadata` format the URL without escaping. A file named `report.x#y`, `report.a?b` or `a.100%` is stored and answered with 200, but the returned URL does not lead to the object (404 or an invalid URL when fetched in a test against the in-process S3 server), so the upload is lost to its sender. No test asserts the URL for such names.
- **Proposal:** Keep an extension only when it consists of letters and digits (later derive it from the detected type, see the upload validation item) and escape the key with `url.PathEscape` when building the URL. Add a test that uploads such names and fetches the returned URL.
- **Impact:** medium, **Effort:** S

### Shut down gracefully and expose health checks
- **Today:** No service installs a signal handler, so SIGTERM ends the process at once (exit status 143 measured for users, chat, presence and message-store) and deferred `Close` calls never run: `run` in `services/message-store/main.go` and `serve` in `services/users/main.go` stop gracefully on context cancellation, but `main` passes `context.Background()`, and the other services block in `Serve` or `http.ListenAndServe` without timeouts. Rolling updates therefore cut in-flight RPCs, uploads and WebSocket sessions. The secondary listeners (media's upload port and the metrics ports of the gateway, users, chat and message-store) discard the `ListenAndServe` error, so a port that cannot be bound leaves the process running without uploads or metrics. No gRPC server registers `grpc.health.v1`, there is no `/healthz` or `/readyz`, and only `k8s/rustfs.yaml` defines a probe, so a closed NATS connection or a missing database is never detected.
- **Proposal:** Use `signal.NotifyContext` in every `main`, then `GracefulStop`, `http.Server.Shutdown` and `nc.Drain()`; in the gateway send a going-away close frame and mark users offline. Build explicit `http.Server` values with `ReadHeaderTimeout` and `IdleTimeout`, treat listener failures as fatal, register the gRPC health service, add `/healthz` and `/readyz` to the gateway and media, and add probes plus `terminationGracePeriodSeconds` to the manifests.
- **Impact:** high, **Effort:** M

### Acknowledge sent messages and make retries idempotent
- **Today:** For `send_message`, `handleMessage` in `services/api-gateway/main.go` only logs the `SendMessage` result; frames over the rate limit are dropped in `readPump` and frames with an unexpected content shape are skipped, all without a reply (a frame that is not valid JSON closes the connection). When a client's `Send` buffer is full, `trySend` drops the message while the socket stays open, and `SendMessageRequest` in `proto/chat/chat.proto` has no client-supplied ID, so a retry creates a duplicate.
- **Proposal:** Accept a `client_msg_id` and answer every `send_message` with an `ack` frame (`client_msg_id`, `message_id`) or an `error` frame (`rate_limited`, `invalid`, `unavailable`). Then carry `client_msg_id` through `SendMessageRequest` as an idempotency key unique per sender, close the connection with a dedicated code on buffer overflow so clients refetch history, and add a `delivered` event once event types are explicit.
- **Impact:** high, **Effort:** M

### Fix presence for crashes, multiple devices and gateway replicas
- **Today:** `SetUserOnline` in `services/presence/main.go` adds the user to a Redis set with no expiry, and only the deferred `SetUserOffline` call in the gateway's `readPump` removes it, so a killed gateway pod leaves its users online forever. `Gateway.clients` holds one connection per user: a second device kicks the first on the same pod, and across two pods either disconnect marks the user offline. `subscribeToUserStatus` also broadcasts every status change to every socket.
- **Proposal:** Track presence per connection with a TTL refreshed by a gateway heartbeat tied to WebSocket ping/pong, and report offline only when the last connection is gone. Keep `map[userID]map[connID]*Client` in the gateway, check the presence RPC errors, and publish status on per-user subjects that gateways subscribe to for a user's contacts only.
- **Impact:** high, **Effort:** M

### Reject malformed read receipts and typing events
- **Today:** The `read_receipt` branch of `handleMessage` in `services/api-gateway/main.go` ignores failed type assertions, so a receipt whose `message_id` is missing or not a string is published with an empty ID. Its JSON then has no `message_id` key, and `decodeUserEvent`, which tells the two event kinds apart only by that key, delivers it to the recipient as a `typing_event` that reads as "stopped typing" (reproduced in a throwaway test; the bundled client always sends the ID). A frame without `recipient_id` is published to the invalid subject `chat.events.`, and both branches discard the `Publish` error.
- **Proposal:** Answer frames without a string `recipient_id`, and receipts without a `message_id`, with an error frame instead of publishing them, and check `Publish` errors. Add an explicit `type` field to the payload on `chat.events.<user>` so `decodeUserEvent` stops guessing; the typed protocol item replaces this later.
- **Impact:** medium, **Effort:** S

### Validate chat message input
- **Today:** `SendMessage` in `services/chat/main.go` accepts any sender, recipient and content: an empty recipient is published to `chat.messages.` (delivered to nobody), stored and reported as success, and a message to oneself is delivered twice. IDs are appended to the subject unchecked, so a `.`, `*`, `>` or space in an ID changes or breaks the subject.
- **Proposal:** Return `codes.InvalidArgument` unless both IDs match the user ID format and the message is non-empty and at most about 4 KiB, and skip the second publish when sender equals recipient.
- **Impact:** medium, **Effort:** S

### Return correct gRPC and HTTP statuses and cap request bodies
- **Today:** `handleLogin` and `handleRegister` in `services/api-gateway/main.go` relay `Success: false` responses with HTTP 200 (observed for a duplicate username and a wrong password) and without a `success` field, because false is omitted from the JSON; they turn every gRPC error into 500 and decode bodies without `http.MaxBytesReader`. `handleGetUser` answers 404 for any backend error, so an outage looks like a missing user. The backends return bare errors that travel as gRPC code `Unknown`: `GetUser` for a missing user, and `CreateUser` for a password longer than 72 bytes, which surfaces as 500. `SendMessage` in chat and `StoreMessage` and `DeleteMessage` in message-store return a response together with an error, and gRPC discards the response.
- **Proposal:** Return gRPC status codes (`InvalidArgument`, `AlreadyExists`, `Unauthenticated`, `NotFound`, `Unavailable`) and no response on failure, and map them in the gateway with `status.Code` to 400, 409, 401, 404 and 503. Keep a JSON body with an explicit `success` and `message`, because `login` and `register` in `demo/index.html` parse it, and wrap request bodies in `http.MaxBytesReader`.
- **Impact:** medium, **Effort:** S

### Bound backend calls with deadlines and keepalives
- **Today:** The gateway calls its backends with `context.Background()` in `handleLogin`, `handleRegister`, `handleGetUser`, `handleMessage` and `handleWebSocket`, and `dialService` sets no keepalive, so a hung backend blocks a WebSocket read loop or a login until TCP gives up. In message-store, `handleChatMessage` stores with `context.Background()` and the connection pool has no limits; `GetMessageHistory` in chat adds no deadline of its own. The `context.WithTimeout` calls in `CreateUser`, `LoginUser` and `GetUser` of the users service bound nothing, because the derived context is never read.
- **Proposal:** Derive every outbound call from the request context with a 2 to 5 s timeout, or install a client interceptor that applies a default deadline, and add `grpc.WithKeepaliveParams`. In message-store set `SetMaxOpenConns`, `SetMaxIdleConns` and `SetConnMaxLifetime`; in users drop the unused timeouts or check `ctx.Err()` before the bcrypt work.
- **Impact:** medium, **Effort:** S

### Index and harden history pagination
- **Today:** The `messages` table created by `createSchema` in `services/message-store/main.go` has only its primary key and `UNIQUE(message_id)`, while `historyQuery` filters on an OR of both sender and recipient pairs and sorts by `timestamp DESC, message_id DESC`: a full scan plus sort for every page. `GetMessageHistory` logs and skips rows that fail to scan, so a client gets a partial page reported as success, and it returns no next cursor.
- **Proposal:** Add an index on `(LEAST(sender_id, recipient_id), GREATEST(sender_id, recipient_id), timestamp DESC, message_id DESC)` and rewrite `historyQuery` to filter on the same expressions with a row-value cursor comparison; the index and query rewrite alone are an S-sized win. Fail the request on scan errors, reject a cursor without an ID, and return `next_cursor` and `has_more`.
- **Impact:** medium, **Effort:** M

### Surface Redis and NATS errors in presence
- **Today:** `GetUserStatus` in `services/presence/main.go` treats any Redis error like an unknown user and answers offline, last seen now, with no error, while `SetUserOnline` and `GetOnlineUsers` return the error in the same situation. `SetUserOnline` and `SetUserOffline` ignore the result of `Publish` on `users.status`, so Redis and the connected clients can disagree without a line in the log.
- **Proposal:** Return `codes.Unavailable` from `GetUserStatus` on a Redis error and keep the offline answer for a missing key only. Log failed publishes and count them in a metric.
- **Impact:** low, **Effort:** S

### Harden the media bucket bootstrap
- **Today:** `ensureBucket` in `services/media/main.go` writes the public-read policy on every start of every replica and replaces whatever policy the bucket had, so a bucket an operator provisioned as private becomes readable by anyone. Only the bucket check has a timeout: `CreateBucket` and `SetPublicRead` run on the `context.Background()` passed by `main`, and a store that stops answering at that point can stall the start for minutes (derived from the client library's retries, not reproduced). `waitForBucketCheck` retries every error for its 30 s budget, wrong credentials included, logging "Object store is not ready" until the fatal.
- **Proposal:** Make the policy an explicit setting (for example `S3_PUBLIC_READ`, on in the bundled stacks) and update the startup description in `DEPLOYMENT.md`, which documents the current overwrite. Bound both calls with a timeout from `retryPolicy`, and fail fast on signature and access-key errors once it is confirmed that no supported store returns them while it starts.
- **Impact:** low, **Effort:** S

## Security

### Require a real JWT secret and validate token claims
- **Today:** `jwtSecretFromEnv` in both `services/users/main.go` and `services/api-gateway/main.go` falls back to the committed `default_secret_change_me` when `JWT_SECRET` is unset, and neither `k8s/users-service.yaml` nor `k8s/api-gateway.yaml` sets it, so the documented cluster deployment signs tokens with a public secret. Because `generateUserID` is a hash of the username, anyone can mint a token for any user offline, and `verifyToken` does not require `exp`.
- **Proposal:** Fail fast when `JWT_SECRET` is empty or shorter than 32 bytes, add a Kubernetes Secret referenced with `secretKeyRef`, and use `${JWT_SECRET:?}` in compose with `demo/start-demo.sh` generating a value. Pass `jwt.WithValidMethods([]string{"HS256"})` and `jwt.WithExpirationRequired()` in `verifyToken`.
- **Impact:** high, **Effort:** S

### Fix stored XSS in the web client
- **Today:** `demo/index.html`, served by the gateway at `/`, interpolates message content and usernames into `innerHTML` in `addMessageToUI`, `showInPageNotification`, `updateUserList`, `getUserInfo` and `updateUserListUnreadCounts`, and `CreateUser` accepts any non-empty username. Any registered user can run script in every recipient's session, replayed from history, and read the JWT held by the page.
- **Proposal:** Render user-controlled values with `textContent` and `createElement`, and build the image element only after checking that the URL is http(s) and points at the media host. Add a username allow-list such as `^[A-Za-z0-9_.-]{3,32}$` in `CreateUser`.
- **Impact:** high, **Effort:** S

### Lock down internal ports and authenticate service traffic
- **Today:** All authorization lives in the gateway: every gRPC server is a bare `grpc.NewServer()`, clients use `insecure.NewCredentials()`, NATS and Redis have no credentials, and the compose files publish the gRPC, NATS, Redis and Postgres ports on the host. Anyone who reaches those ports can call `SendMessage` with an arbitrary `SenderId`, read any pair's history, call `DeleteMessage` or subscribe to `chat.messages.*`; `k8s/` has no NetworkPolicy.
- **Proposal:** Quick win (S): publish only the gateway's port 8080 and the object store's download port in the compose files. Then enable NATS users with subject permissions, a Redis password, a shared-token interceptor or mTLS on the gRPC servers, and default-deny NetworkPolicies.
- **Impact:** high, **Effort:** M

### Rate limit and harden login and registration
- **Today:** The only limiter is the per-connection `Limiter` on the gateway's `Client`, so `/login` and `/register` allow unlimited password guessing and account creation, and `CreateUser` in `services/users/main.go` enforces only a non-empty password with no length cap on username or e-mail. `LoginUser` hands the password to bcrypt, which ignores everything after 72 bytes, so a longer password is accepted when its first 72 bytes match the registered one, although `CreateUser` rejects such passwords. `CreateUser` and `LoginUser` hold the exclusive `mutex` across bcrypt and a linear scan of the map, so a few tens of requests per second stall every login; the `Online` flag set by `LoginUser` is never cleared.
- **Proposal:** Add per-IP and per-username token buckets with backoff on `/login`, `/register` and `/upload` using `golang.org/x/time/rate` (already a dependency), fed with the real client IP behind the LoadBalancer. Enforce a password length of 10 characters to 72 bytes in both RPCs and field caps, run bcrypt outside the lock, and drop `Online` in favour of the presence service.
- **Impact:** high, **Effort:** M

### Stop leaking usernames and e-mail addresses
- **Today:** `LoginUser` in `services/users/main.go` answers "User not found" or "Invalid password" and skips bcrypt for unknown users, which gives both a message and a timing oracle. `handleGetUser` in the gateway returns any user's e-mail to any authenticated caller, and the `get_online_users` branch of `handleMessage` hands the full online list to every client.
- **Proposal:** Return one generic failure with HTTP 401 and run a dummy bcrypt comparison for unknown users. Include `email` only when the caller is the user themself (compare with `userIDFromContext`); the bundled client reads only `username`.
- **Impact:** medium, **Effort:** S

### Move credentials into secrets
- **Today:** The Postgres password is a literal in `k8s/postgres.yaml`, in the `DATABASE_URL` of `k8s/message-store-service.yaml` and in all three compose files, with no Secret behind it. The object store keys do reach the pods through `secretKeyRef`, but the `rustfs-credentials` Secret is committed with development values in `k8s/rustfs.yaml`, and `docker/docker-compose.yml` falls back to the same values when `S3_ACCESS_KEY` and `S3_SECRET_KEY` are unset. `dbConnStr` in `services/message-store/main.go` silently falls back to `user` and `password`, so deployments work only because the defaults happen to match, and it inserts the values into the URL unescaped, so a password containing `@`, `/` or `?` breaks the connection string.
- **Proposal:** Create the Secrets outside the repository (a documented `kubectl create secret` step) and feed `DB_USER`, `DB_PASSWORD` and the object store keys through `secretKeyRef`; use an untracked `.env` with `${VAR:?}` guards for compose. Require the database password explicitly instead of defaulting it, and build the connection string with `net/url`.
- **Impact:** medium, **Effort:** S

### Validate uploads and close the direct media port
- **Today:** `handleUpload` in `services/media/main.go` stores the Content-Type from the multipart header under a key that ends in the client's file extension, so any type (for example `text/html`) is served from the public-read bucket. The handler has no authentication of its own while `docker/docker-compose.yml` publishes port 8081, the gateway proxy forwards no user ID so objects have no owner, and the form is parsed with `maxUploadSize` as its in-memory limit with no cap on concurrent uploads. `GetMetadata` returns the store error unmapped, so a missing object or an empty ID reaches the caller as gRPC code `Unknown` (observed).
- **Proposal:** Sniff the type with `http.DetectContentType` against an image allow-list, derive the extension from it and store `Content-Disposition: attachment`. Have the gateway set a trusted `X-User-ID` header that media stores as object metadata and requires, stop publishing 8081, stream the part into the store behind a semaphore, and map `GetMetadata` errors to `codes.NotFound` and `codes.InvalidArgument`.
- **Impact:** medium, **Effort:** M

### Move tokens out of URLs and terminate TLS
- **Today:** `authMiddleware` in `services/api-gateway/main.go` falls back to `?token=` on every REST route and `handleWebSocket` accepts only a query token, which the `/upload` proxy forwards verbatim to media. The gateway serves plain HTTP behind a LoadBalancer on port 80, `connectWebSocket` in `demo/index.html` hardcodes `ws://`, and `generateJWT` issues 24 hour tokens with no revocation or refresh.
- **Proposal:** Accept REST tokens only from the `Authorization` header, and authenticate WebSockets with a short-lived single-use ticket or a `Sec-WebSocket-Protocol` value. Terminate TLS at an Ingress (cert-manager) or with `ListenAndServeTLS`, derive `wss://` from `location.protocol`, and shorten access tokens with a refresh flow.
- **Impact:** medium, **Effort:** M

### Add security headers to gateway responses
- **Today:** No handler registered by `registerRoutes` in `services/api-gateway/main.go` sets a security header, so the page served at `/` has no Content-Security-Policy, frame protection, `X-Content-Type-Options` or `Referrer-Policy`, and there is no HSTS.
- **Proposal:** Add a middleware that sets `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer` and, once TLS is in place, `Strict-Transport-Security`. Add a CSP only after the inline script and inline event handlers of `demo/index.html` move to an external file, with the WebSocket endpoint in `connect-src` and the media host in `img-src`.
- **Impact:** low, **Effort:** S

## Product features

### Add a conversation inbox and contact list
- **Today:** The client builds its contact list only from `get_online_users` (`updateUserList` in `demo/index.html`), so offline users cannot be found and past conversations vanish when the partner logs off. The backend has no "list my conversations" query (`historyQuery` serves one known pair), and read receipts are only published on `chat.events.<user>` by `handleMessage`, never stored, so unread state is lost on reload.
- **Proposal:** Add `ListConversations(user_id, cursor)` to message-store and chat, returning partner, last message and unread count, backed by a `conversation_reads` table that the read receipt path updates. Expose it as `GET /conversations` and render it as the inbox with online state as a badge; build it after users are persisted.
- **Impact:** high, **Effort:** M

### Make media messages first-class attachments
- **Today:** `uploadFile` in `demo/index.html` sends the returned URL as the text `IMAGE:<url>` and `addMessageToUI` turns that prefix into an image, so attachments are permanent public URLs embedded in message text. `GetMetadata` in `services/media/main.go` has no callers and the gateway proxies only `/upload`.
- **Proposal:** Add `repeated Attachment attachments` (media ID, MIME type, size) to `SendMessageRequest` and `Message`, and let chat validate each media ID through `GetMetadata`. Make the bucket private and serve `GET /media/{id}` through the gateway with an access check and a redirect to a short-lived presigned URL (a new method on `objectStore`).
- **Impact:** high, **Effort:** L

### Add group conversations
- **Today:** Every layer assumes two participants: `Message` in `proto/chat/chat.proto` and the `messages` table carry `sender_id` and `recipient_id`, `historyQuery` filters on the pair, `SendMessage` publishes to exactly two subjects, and `handleGetChatHistory` only checks that the caller is one of the two users.
- **Proposal:** Introduce `conversations` and `conversation_members` tables and a `conversation_id` on messages, keeping direct messages as a conversation derived from the sorted user pair. Fan out to members, add `CreateConversation`, `AddMember` and `LeaveConversation` RPCs with membership checks in the gateway, and build this after persistent users, migrations and the inbox.
- **Impact:** high, **Effort:** L

### Let users edit and delete messages
- **Today:** `DeleteMessage` in `services/message-store/main.go` is implemented with a sender check, but `ChatService` has no edit or delete RPC and `handleMessage` in the gateway has no frame type for either, so it is dead code. It hard-deletes the row, and the table has no `edited_at` or `deleted_at`.
- **Proposal:** Add both columns (soft delete with a tombstone in history), `EditMessage` and `DeleteMessage` RPCs in chat that publish `message_edited` and `message_deleted` events, and matching WebSocket frames with a time limit on edits. Do this after the typed protocol and migrations exist.
- **Impact:** medium, **Effort:** M

### Add message and user search
- **Today:** There is no search anywhere: `ChatService` exposes only `SendMessage` and `GetMessageHistory`, and `UsersService` can look a user up only by ID (`GetUser`).
- **Proposal:** Add a generated `tsvector` column with a GIN index (the `simple` configuration unless the content language is known) and a `SearchMessages` RPC limited to conversations the caller takes part in, ranked with `ts_rank`. Add `SearchUsers(prefix)` once users are persisted, and escape `ts_headline` output in the client.
- **Impact:** medium, **Effort:** M

### Notify offline users with Web Push
- **Today:** A message to an offline user is only stored: nothing consumes `chat.messages.<recipient>` for users who are not connected, and `showNotification` in `demo/index.html` works only while the page is open because there is no service worker.
- **Proposal:** Once JetStream is in place, add a small notifier service with a durable consumer that checks presence and sends Web Push (VAPID) to subscriptions stored in a `push_subscriptions` table. The gateway must serve the service worker on its own route (`registerRoutes` returns the demo page for every other path), and push needs HTTPS outside localhost.
- **Impact:** low, **Effort:** L

## Architecture

### Adopt versioned schema migrations
- **Today:** `createSchema` in `services/message-store/main.go` runs `CREATE TABLE IF NOT EXISTS messages` at startup, so there is no migration history and no managed way to add indexes, a users table, `conversation_id` or `edited_at`. Columns are `TIMESTAMP` without time zone, which is harmless only while every container runs in UTC.
- **Proposal:** Adopt goose or golang-migrate with embedded SQL: migration 001 reproduces the current table, 002 converts to `TIMESTAMPTZ` and adds the history index. Run migrations from a Job or a single startup step before message-store is scaled beyond one replica.
- **Impact:** high, **Effort:** M

### Move delivery to NATS JetStream with reconnect sync
- **Today:** Delivery uses core NATS (`SendMessage` in chat, `subscribeToUserMessages` in the gateway), which is fire-and-forget: a recipient whose gateway pod is restarting gets nothing live, and catching up means paging `/chat/history` backwards for a known pair. Neither the compose files nor `k8s/nats.yaml` start NATS with `-js`.
- **Proposal:** Create a `CHAT` stream over the message subjects and publish after the Postgres insert with `Nats-Msg-Id` set to the message ID. Let gateways consume through JetStream consumers and add a `sync{since_message_id}` frame that replays missed messages on connect.
- **Impact:** high, **Effort:** L

### Define a typed, versioned WebSocket protocol
- **Today:** Inbound frames are `Message` values whose `Content interface{}` is picked apart by type assertions in `handleMessage`, and `decodeUserEvent` in `services/api-gateway/main.go` guesses the event type (a `message_id` field means read receipt, anything else typing), which breaks with a third event type. Protobuf structs are marshalled with `encoding/json`, so timestamps reach clients as `{seconds, nanos}` and false booleans are dropped: an offline `user_status` event carries no `online` key and a typing-stopped event no `is_typing`.
- **Proposal:** Define `proto/realtime/v1/events.proto` with `ClientFrame` and `ServerFrame` oneofs, marshal with `protojson` (`UseProtoNames`, `EmitUnpopulated`), and negotiate the version through `Sec-WebSocket-Protocol`. This changes the wire format, so the demo client and the gateway tests must change in the same step.
- **Impact:** medium, **Effort:** M

### Version and document the public HTTP API
- **Today:** `registerRoutes` in `services/api-gateway/main.go` mounts unversioned paths (`/login`, `/register`, `/user/`, `/chat/history`), handlers such as `handleLogin` decode into and encode generated proto structs so the internal gRPC schema is the public contract, errors are `text/plain`, and `handleGetUser` extracts the ID by slicing the path. The only description is a few bullet lines in `README.md` and the curl examples in `TESTING.md`.
- **Proposal:** Mount routes under `/api/v1` with method-aware `ServeMux` patterns, keep the old paths as aliases for one release, and use one JSON error shape `{code, message}`. Either generate REST from proto annotations (grpc-gateway or connect-go) or maintain an `openapi.yaml` validated in CI.
- **Impact:** medium, **Effort:** M

### Extract shared config, auth and server bootstrap packages
- **Today:** Setup code is re-implemented per service: env helpers (`envOr` in the gateway and message-store, `loadConfig` in chat, presence and media), the NATS connection and the metrics listener (four services each). `jwtSecretFromEnv` is duplicated in users and the gateway, and nothing shared keeps token issuing (`generateJWT`) and verification (`verifyToken`) in sync. Configuration has drifted: five of the six application manifests in `k8s/` set `PORT`, which no service reads, and listen addresses are hardcoded. The seams added for the tests differ per service (`serve` in users and `run` in message-store take a context, chat, presence and media build a server with `newGRPCServer`), and `issueToken` on the users `server` exists only so a test can reach an error branch.
- **Proposal:** Create `internal/config` (typed, validated at startup, missing settings reported by name), `internal/auth` (issue and verify with shared claims) and `internal/platform` (gRPC server with health, interceptors and graceful stop, NATS with handlers, metrics on its own mux). Honour `PORT` or remove it from the manifests; a `cmd/` plus `internal/` relayout is not worth the churn at this size.
- **Impact:** medium, **Effort:** M

## Platform and deployment

### Complete the Kubernetes manifests
- **Today:** `k8s/` has no Redis manifest and `k8s/presence-service.yaml` sets no `REDIS_ADDR`, so the presence service exits at startup when its Redis ping fails and crash-loops in the cluster (`DEPLOYMENT.md` documents the gap). Applying the directory in one command works only after `namespace.yaml` was applied on its own, because files are applied alphabetically. The manifests pass a strict schema check, but none has been applied to a cluster in its current state, so the volume claim, `fsGroup`, Secret wiring and probe of `k8s/rustfs.yaml` and the init container of `k8s/message-store-service.yaml` are unproven.
- **Proposal:** Add `k8s/redis.yaml` with a Service and set `REDIS_ADDR` in the presence manifest. Add a `kustomization.yaml` so `kubectl apply -k k8s/` works in one pass, update the Kubernetes steps in `DEPLOYMENT.md`, and prove the result on a kind or minikube cluster.
- **Impact:** high, **Effort:** S

### Finish the object store rollout
- **Today:** RustFS and the media service run in `docker/docker-compose.yml` and in `k8s/` only: `docker-compose.simple.yml` (used by `demo/start-demo.sh`) and `docker-compose.demo.yml` define neither and set no `MEDIA_SERVICE_URL`, so the upload control of the default demo cannot work. In Kubernetes `PUBLIC_MEDIA_URL` is `http://localhost:9000` and the `rustfs` Service is ClusterIP, so media links open only behind a `kubectl port-forward`. The RustFS image writes its server log to `/logs/rustfs.log` in the container's writable layer, so `docker logs` and `kubectl logs` show only the entrypoint lines while the file keeps growing.
- **Proposal:** Add RustFS and the media service to the demo stack (or to a single compose file with profiles). Expose the S3 port through an Ingress or LoadBalancer and point `PUBLIC_MEDIA_URL` at it, or serve downloads through the gateway. Send the RustFS log to stdout (an empty `RUSTFS_OBS_LOG_DIRECTORY` should do it according to the image entrypoint, untested) or mount a volume at `/logs`.
- **Impact:** medium, **Effort:** M

### Give Postgres durable storage and a supported version
- **Today:** `k8s/postgres.yaml` mounts an `emptyDir` as the data directory, so all chat history is lost whenever the pod is replaced, and it defines no probe. The image is `postgres:13` in `k8s/` and in all three compose files, a major version that reached end of life in November 2025.
- **Proposal:** Use a StatefulSet with `volumeClaimTemplates` (or a PVC with the Recreate strategy) and add `pg_isready` probes. Move to a supported major such as 17, with a documented dump and restore (or a volume reset for the demo), because a version 13 data directory will not start under a newer major.
- **Impact:** high, **Effort:** M

### Run workloads as non-root with resource limits
- **Today:** None of the six `docker/Dockerfile.*` files declares a `USER` (five use `WORKDIR /root/`). No Deployment in `k8s/` sets resource requests or limits, and only `k8s/rustfs.yaml` sets a `securityContext`, so a compromise of the internet-facing gateway yields root in the container and nothing bounds memory. There are no HPA or PodDisruptionBudget objects for the two-replica services.
- **Proposal:** Run as a non-root user (distroless `static:nonroot` or `USER 10001`) and add `runAsNonRoot`, `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, dropped capabilities, `automountServiceAccountToken: false` and requests and limits to every Deployment. Add HPA and PDB for the gateway and chat only; users cannot scale until its store is persistent.
- **Impact:** medium, **Effort:** M

### Pin the remaining images and tag application images
- **Today:** The object store image is pinned, but `nats:latest`, `redis:alpine` and the `alpine:latest` runtime stage of every `docker/Dockerfile.*` still float, and the manifests deploy `kubechat/*:latest` with `imagePullPolicy: IfNotPresent`. Builds are not reproducible and a node can keep a stale image indefinitely.
- **Proposal:** Pin explicit NATS, Redis and Alpine (or distroless) versions, ideally by digest, and update the same references in `DEPLOYMENT.md`. Tag application images with the git SHA and set the tag through kustomize `images:`.
- **Impact:** medium, **Effort:** S

### Consolidate the Dockerfiles
- **Today:** The six `docker/Dockerfile.*` files differ only in service path, binary name, `EXPOSE` and the gateway's copy of the demo page; `COPY . .` runs without a `.dockerignore`, so any change in the repository, docs included, recompiles all six images, and there are no BuildKit cache mounts. A full build took over two minutes and about 1.7 GB of build cache. The gateway image ships the demo UI at the hardcoded `demoPagePath`.
- **Proposal:** Replace them with one `docker/Dockerfile` parametrized by `ARG SERVICE`, using `--mount=type=cache`, an explicit `CGO_ENABLED=0`, `-trimpath` and a `.dockerignore`. Embed the demo page with `go:embed` or make its directory configurable.
- **Impact:** medium, **Effort:** M

### Consolidate the compose files and drop unread settings
- **Today:** Three compose files repeat the same services: `docker-compose.simple.yml` and `docker-compose.demo.yml` differ in a handful of lines and the latter is started by no script. They set variables no service reads (`DATABASE_URL`, and `NATS_URL` for users in `docker-compose.simple.yml`), and two still carry the obsolete `version` key, which prints a warning on every command. `demo/start-demo.sh` picks `docker compose` when it is available, while the guides still use the v1 `docker-compose` command throughout.
- **Proposal:** Collapse to one compose file with profiles, drop `version`, and replace `DATABASE_URL` by the `DB_*` variables until the code reads it. Use `docker compose` in the guides as well, and let them refer to `go.mod` for the Go version.
- **Impact:** medium, **Effort:** M

## Observability

### Serve the API and metrics from dedicated muxes
- **Today:** Every HTTP listener serves `http.DefaultServeMux`. `main` in `services/api-gateway/main.go` registers the metrics route and the API on it and serves it on `:9090` and `:8080`, so `/metrics` and the handlers that dependencies register there, `/debug/vars` (command line and memory statistics) and the gRPC trace pages `/debug/requests` and `/debug/events` (local callers only by default), are reachable unauthenticated through the LoadBalancer, and the API also answers on the metrics port. The same debug pages answer on the metrics ports of users, chat and message-store (observed) and, for the trace pages, on media's upload port. `wsMessages` is incremented only for `online_users` replies, so `gateway_ws_messages_total` does not count chat traffic.
- **Proposal:** Give every API and every metrics endpoint its own `http.NewServeMux` and `http.Server`, which also removes the nested mux that media mounts through `newHTTPHandler`, and declare the metrics port as a named `containerPort` that the Service does not publish. Increment `wsMessages` in `writePump` after each successful write.
- **Impact:** medium, **Effort:** S

### Add structured logs, request IDs and metrics for every service
- **Today:** All services log free text through the standard `log` package, presence and media register no Prometheus metrics, and the other four expose one or two custom metrics each (`wsConnections`, `publishLatency`, `dbQueryLatency`, `loginSuccess`) without request histograms or interceptors. Nothing correlates a request across the gateway, chat, message-store and NATS hops, and no manifest declares the metrics ports.
- **Proposal:** Start with `log/slog` JSON output carrying a service attribute and a request ID propagated through gRPC metadata, add metrics to presence and media, and declare the metrics ports. Then add gRPC interceptors and HTTP middleware for rate, error and duration metrics; treat OpenTelemetry tracing as a later, optional step.
- **Impact:** medium, **Effort:** L

## Testing and CI

### Add integration and end-to-end smoke tests
- **Today:** The suite consists of unit tests against fakes (sqlmock in message-store, miniredis in presence, an in-package S3 server in media, in-process fakes elsewhere), so no automated test runs `historyQuery` or `createSchema` against real Postgres, a real NATS server or an object store; sqlmock matches query text only and cannot catch SQL errors. A manual run of the compose stack found the message-store startup race that no unit test could, and the complete chat flow in `TESTING.md` is still a manual checklist. The subtests for a context cancelled before serving in `Test_serve` (users) and `Test_run` (message-store) catch a regression only in roughly one run out of four.
- **Proposal:** Add `//go:build integration` tests for message-store against real Postgres, the chat to store to gateway fan-out and the upload path, with a `make test-integration` target. Run them in CI with service containers or a compose-based smoke script (register, login, two WebSockets, send, check history, upload and download) before adding heavier test dependencies.
- **Impact:** medium, **Effort:** M

### Add vulnerability, lint and image build checks to CI
- **Today:** `.github/workflows/ci.yml` has one job (module verify, gofmt, build, vet, race tests, coverage summary): no `govulncheck`, no linter, no build of the Docker images and no check on the generated protos or the manifests. There is no `.github/dependabot.yml`, and actions are referenced by mutable tags.
- **Proposal:** In this order: add Dependabot for gomod, docker and github-actions, a `govulncheck ./...` step, and a build matrix for the Dockerfiles so a Go or base-image bump that breaks an image is caught. Then add golangci-lint, kubeconform, `docker compose config`, an image scan, `buf lint` and `buf breaking` for `proto/`, and mirror the lint and vulnerability targets in the `Makefile`.
- **Impact:** medium, **Effort:** M

## Suggested milestones

### Milestone 1: make it correct and safe to run
- Require a real JWT secret and validate token claims
- Fix stored XSS in the web client
- Stop message-store from running without a database
- Persist messages before fanning them out
- Persist users in Postgres with random IDs
- Make NATS connections resilient
- Add WebSocket keepalives, deadlines and frame limits
- Complete the Kubernetes manifests
- Lock down internal ports and authenticate service traffic
- Build media keys and URLs that always resolve
- Shut down gracefully and expose health checks
- Reject malformed read receipts and typing events
- Validate chat message input
- Return correct gRPC and HTTP statuses and cap request bodies
- Bound backend calls with deadlines and keepalives
- Rate limit and harden login and registration
- Stop leaking usernames and e-mail addresses
- Move credentials into secrets
- Serve the API and metrics from dedicated muxes

### Milestone 2: durable messaging and real persistence
- Adopt versioned schema migrations
- Index and harden history pagination
- Give Postgres durable storage and a supported version
- Acknowledge sent messages and make retries idempotent
- Move delivery to NATS JetStream with reconnect sync
- Fix presence for crashes, multiple devices and gateway replicas
- Surface Redis and NATS errors in presence
- Validate uploads and close the direct media port
- Move tokens out of URLs and terminate TLS

### Milestone 3: product features
- Define a typed, versioned WebSocket protocol
- Version and document the public HTTP API
- Add a conversation inbox and contact list
- Make media messages first-class attachments
- Add group conversations
- Let users edit and delete messages
- Add message and user search
- Notify offline users with Web Push

### Milestone 4: operability
- Extract shared config, auth and server bootstrap packages
- Finish the object store rollout
- Harden the media bucket bootstrap
- Run workloads as non-root with resource limits
- Pin the remaining images and tag application images
- Consolidate the Dockerfiles
- Consolidate the compose files and drop unread settings
- Add security headers to gateway responses
- Add structured logs, request IDs and metrics for every service
- Add integration and end-to-end smoke tests
- Add vulnerability, lint and image build checks to CI

## Recently completed

- **Toolchain and dependencies:** Go upgraded to 1.27.4 and every module dependency updated; all six service images were built with `golang:1.27-alpine`.
- **Tests:** the suite was rewritten and extended on `github.com/ctx42/testing`, with small extractions from `main()` to make startup code testable; `gofmt`, `go vet` and `go test -race` pass for all six services. The extractions were reviewed against the previous commit, by diff for the gateway and media and by running old and new binaries of users, chat, presence and message-store side by side, and no behaviour change was found. The review fixed one latent defect: `serve` (users) and `run` (message-store) now return nil when the context is cancelled before serving starts.
- **Object storage:** the MinIO server was replaced by RustFS 1.0.7 (Apache-2.0, pinned image) in `docker/docker-compose.yml`. The media service talks to a vendor-neutral `objectStore` interface configured through `S3_*` variables (with a deprecated `MINIO_*` fallback), creates the bucket and applies the public-read policy on every start, retries the first bucket check for up to 30 s and rejects a malformed bucket name at once. Checked against a real RustFS container: upload, byte-identical anonymous download, refusal of anonymous writes and listing, and restarts of either side. Not exercised: the `MINIO_*` fallback and TLS against a live store, other S3 servers, and two replicas bootstrapping at the same moment.
- **Startup order:** all three compose files gate message-store on a Postgres healthcheck that probes TCP, and `k8s/message-store-service.yaml` waits for Postgres in an init container. With `docker/docker-compose.yml` and an empty volume the whole flow passed (register, login, upload through the gateway, two WebSockets, history). That run used images built minutes earlier from the same tree, so the fixes made during review (bucket name check, cancelled-context result) rest on unit tests; the simple and demo files were started only up to message-store.
- **Kubernetes:** manifests for the media service and RustFS were added and `k8s/api-gateway.yaml` sets `MEDIA_SERVICE_URL`. All 21 resources pass a strict schema check and the RustFS, media and init container settings were emulated with plain Docker; nothing was applied to a cluster.
