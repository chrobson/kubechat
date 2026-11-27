package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"

	chat "kubechat/proto/chat"
	presence "kubechat/proto/presence"
	users "kubechat/proto/users"
)

// messageBus is the subset of *nats.Conn used by the gateway.
type messageBus interface {
	Publish(subject string, data []byte) error
	Subscribe(subject string, cb nats.MsgHandler) (*nats.Subscription, error)
}

type Gateway struct {
	usersClient    users.UsersServiceClient
	chatClient     chat.ChatServiceClient
	presenceClient presence.PresenceServiceClient
	natsConn       messageBus
	mediaProxy     *httputil.ReverseProxy
	clients        map[string]*Client
	clientsMutex   sync.RWMutex
	jwtSecret      []byte
}

var (
	wsConnections = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gateway_ws_connections",
		Help: "Current number of active WebSocket connections",
	})
	wsMessages = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "gateway_ws_messages_total",
		Help: "Total number of WS messages sent to clients",
	})
)

type Client struct {
	UserID        string
	Conn          *websocket.Conn
	Send          chan []byte
	Subscriptions []*nats.Subscription
	Limiter       *rate.Limiter
	done          chan struct{} // closed when the read loop exits
}

type Message struct {
	Type      string      `json:"type"`
	UserID    string      `json:"user_id,omitempty"`
	Content   interface{} `json:"content"`
	Timestamp string      `json:"timestamp,omitempty"`
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true // Allow all origins for demo
	},
}

type contextKey string

const userIDKey contextKey = "user_id"

// userIDFromContext returns the authenticated user ID set by authMiddleware.
func userIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(userIDKey).(string)
	return id
}

func (g *Gateway) verifyToken(tokenString string) (string, error) {
	token, err := jwt.Parse(tokenString, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return g.jwtSecret, nil
	})

	if err != nil {
		return "", err
	}

	if claims, ok := token.Claims.(jwt.MapClaims); ok && token.Valid {
		if userID, ok := claims["user_id"].(string); ok {
			return userID, nil
		}
	}

	return "", fmt.Errorf("invalid token claims")
}

func (g *Gateway) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Get token from Authorization header or query param
		authHeader := r.Header.Get("Authorization")
		tokenString := ""

		if len(authHeader) > 7 && authHeader[:7] == "Bearer " {
			tokenString = authHeader[7:]
		} else {
			tokenString = r.URL.Query().Get("token")
		}

		if tokenString == "" {
			http.Error(w, "Unauthorized: Token required", http.StatusUnauthorized)
			return
		}

		userID, err := g.verifyToken(tokenString)
		if err != nil {
			http.Error(w, "Unauthorized: Invalid token", http.StatusUnauthorized)
			return
		}

		// Add userID to context
		ctx := context.WithValue(r.Context(), userIDKey, userID)
		next.ServeHTTP(w, r.WithContext(ctx))
	}
}

func (g *Gateway) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token == "" {
		http.Error(w, "Token required", http.StatusUnauthorized)
		return
	}

	userID, err := g.verifyToken(token)
	if err != nil {
		log.Printf("Token verification failed: %v", err)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WebSocket upgrade failed: %v", err)
		return
	}

	client := &Client{
		UserID:  userID,
		Conn:    conn,
		Send:    make(chan []byte, 256),
		Limiter: rate.NewLimiter(rate.Every(200*time.Millisecond), 5), // 5 msg/s burst
		done:    make(chan struct{}),
	}
	wsConnections.Inc()

	// Subscribe to user's messages and events before adding to clients map
	msgSub := g.subscribeToUserMessages(userID, client)
	eventSub := g.subscribeToUserEvents(userID, client)
	client.Subscriptions = []*nats.Subscription{msgSub, eventSub}

	g.clientsMutex.Lock()
	// Check if user already has a connection and clean it up
	if existingClient, exists := g.clients[userID]; exists {
		existingClient.Conn.Close()
		for _, sub := range existingClient.Subscriptions {
			if sub != nil {
				sub.Unsubscribe()
			}
		}
	}
	g.clients[userID] = client
	g.clientsMutex.Unlock()

	// Set user online
	g.presenceClient.SetUserOnline(context.Background(), &presence.SetUserOnlineRequest{
		UserId: userID,
	})

	go g.writePump(client)
	go g.readPump(client)
}

func (g *Gateway) readPump(client *Client) {
	defer func() {
		// A newer connection for the same user may already have replaced this
		// one; in that case leave its registration and presence untouched.
		g.clientsMutex.Lock()
		current := g.clients[client.UserID] == client
		if current {
			delete(g.clients, client.UserID)
		}
		g.clientsMutex.Unlock()

		// Unsubscribe from NATS messages
		for _, sub := range client.Subscriptions {
			if sub != nil {
				sub.Unsubscribe()
			}
		}

		if current {
			g.presenceClient.SetUserOffline(context.Background(), &presence.SetUserOfflineRequest{
				UserId: client.UserID,
			})
		}

		close(client.done)
		client.Conn.Close()
		wsConnections.Dec()
	}()

	for {
		var msg Message
		err := client.Conn.ReadJSON(&msg)
		if err != nil {
			log.Printf("WebSocket read error: %v", err)
			break
		}

		// Rate limiting
		if !client.Limiter.Allow() {
			log.Printf("Rate limit exceeded for user %s", client.UserID)
			continue
		}

		g.handleMessage(client, &msg)
	}
}

func (g *Gateway) writePump(client *Client) {
	defer client.Conn.Close()

	for {
		select {
		case <-client.done:
			return
		case message, ok := <-client.Send:
			if !ok {
				client.Conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}

			if err := client.Conn.WriteMessage(websocket.TextMessage, message); err != nil {
				log.Printf("WebSocket write error: %v", err)
				return
			}
		}
	}
}

// trySend queues data for the client without blocking. It reports false when
// the client's buffer is full (slow or dead connection). The Send channel is
// never closed by producers: several NATS callbacks write to it concurrently,
// so closing it here would panic the next writer.
func trySend(client *Client, data []byte) bool {
	select {
	case client.Send <- data:
		return true
	default:
		return false
	}
}

func (g *Gateway) handleMessage(client *Client, msg *Message) {
	switch msg.Type {
	case "send_message":
		if content, ok := msg.Content.(map[string]interface{}); ok {
			if recipientID, ok := content["recipient_id"].(string); ok {
				if messageText, ok := content["message"].(string); ok {
					// Send message via chat service
					resp, err := g.chatClient.SendMessage(context.Background(), &chat.SendMessageRequest{
						SenderId:    client.UserID,
						RecipientId: recipientID,
						Message:     messageText,
					})
					if err != nil {
						log.Printf("Failed to send message: %v", err)
					} else {
						log.Printf("Message sent: %s", resp.MessageId)
					}
				}
			}
		}

	case "typing_event":
		if content, ok := msg.Content.(map[string]interface{}); ok {
			recipientID, _ := content["recipient_id"].(string)
			isTyping, _ := content["is_typing"].(bool)

			event := &chat.TypingEvent{
				SenderId:    client.UserID,
				RecipientId: recipientID,
				IsTyping:    isTyping,
			}

			data, _ := json.Marshal(event)
			g.natsConn.Publish("chat.events."+recipientID, data)
		}

	case "read_receipt":
		if content, ok := msg.Content.(map[string]interface{}); ok {
			recipientID, _ := content["recipient_id"].(string)
			messageID, _ := content["message_id"].(string)

			receipt := &chat.ReadReceipt{
				SenderId:    client.UserID,
				RecipientId: recipientID,
				MessageId:   messageID,
			}

			data, _ := json.Marshal(receipt)
			g.natsConn.Publish("chat.events."+recipientID, data)
		}

	case "get_online_users":
		resp, err := g.presenceClient.GetOnlineUsers(context.Background(), &presence.GetOnlineUsersRequest{})
		if err != nil {
			log.Printf("Failed to get online users: %v", err)
			return
		}

		response := Message{
			Type:    "online_users",
			Content: resp.UserIds,
		}

		data, _ := json.Marshal(response)
		if trySend(client, data) {
			wsMessages.Inc()
		}
	}
}

// decodeUserEvent turns a payload published on chat.events.<user> into a
// client message. Read receipts always carry a message_id; anything else is a
// typing event. Note that is_typing cannot be used as a discriminator because
// it is omitted from the JSON when false.
func decodeUserEvent(data []byte) (Message, bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return Message{}, false
	}

	if _, ok := raw["message_id"]; ok {
		receipt := &chat.ReadReceipt{}
		if err := json.Unmarshal(data, receipt); err != nil {
			return Message{}, false
		}
		return Message{Type: "read_receipt", Content: receipt}, true
	}

	event := &chat.TypingEvent{}
	if err := json.Unmarshal(data, event); err != nil {
		return Message{}, false
	}
	return Message{Type: "typing_event", Content: event}, true
}

func (g *Gateway) subscribeToUserEvents(userID string, client *Client) *nats.Subscription {
	subject := "chat.events." + userID
	sub, err := g.natsConn.Subscribe(subject, func(msg *nats.Msg) {
		g.clientsMutex.RLock()
		currentClient, exists := g.clients[userID]
		g.clientsMutex.RUnlock()

		if exists && currentClient == client {
			response, ok := decodeUserEvent(msg.Data)
			if !ok {
				log.Printf("Dropping unrecognised event for user %s", userID)
				return
			}

			data, _ := json.Marshal(response)
			trySend(client, data)
		}
	})

	if err != nil {
		log.Printf("Failed to subscribe to user events: %v", err)
		return nil
	}

	return sub
}

func (g *Gateway) subscribeToUserMessages(userID string, client *Client) *nats.Subscription {
	subject := "chat.messages." + userID
	sub, err := g.natsConn.Subscribe(subject, func(msg *nats.Msg) {
		g.clientsMutex.RLock()
		currentClient, exists := g.clients[userID]
		g.clientsMutex.RUnlock()

		// Only process if this is still the current client for this user
		if exists && currentClient == client {
			chatMessage := &chat.Message{}
			err := json.Unmarshal(msg.Data, chatMessage)
			if err != nil {
				log.Printf("Failed to unmarshal chat message: %v", err)
				return
			}

			response := Message{
				Type:    "new_message",
				Content: chatMessage,
			}

			data, _ := json.Marshal(response)
			if !trySend(client, data) {
				log.Printf("Send buffer full for user %s, dropping message", userID)
			}
		}
	})

	if err != nil {
		log.Printf("Failed to subscribe to user messages: %v", err)
		return nil
	}

	return sub
}

func (g *Gateway) subscribeToUserStatus() {
	g.natsConn.Subscribe("users.status", func(msg *nats.Msg) {
		statusEvent := &presence.UserStatusEvent{}
		err := json.Unmarshal(msg.Data, statusEvent)
		if err != nil {
			log.Printf("Failed to unmarshal status event: %v", err)
			return
		}

		response := Message{
			Type:    "user_status",
			Content: statusEvent,
		}

		data, _ := json.Marshal(response)

		// Broadcast to all connected clients
		g.clientsMutex.RLock()
		for _, client := range g.clients {
			if !trySend(client, data) {
				log.Printf("Send buffer full for user %s, dropping status update", client.UserID)
			}
		}
		g.clientsMutex.RUnlock()
	})
}

func (g *Gateway) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var loginReq users.LoginUserRequest
	err := json.NewDecoder(r.Body).Decode(&loginReq)
	if err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	resp, err := g.usersClient.LoginUser(context.Background(), &loginReq)
	if err != nil {
		http.Error(w, "Login failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (g *Gateway) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var createReq users.CreateUserRequest
	err := json.NewDecoder(r.Body).Decode(&createReq)
	if err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	resp, err := g.usersClient.CreateUser(context.Background(), &createReq)
	if err != nil {
		http.Error(w, "Registration failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (g *Gateway) handleGetUser(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Extract user ID from URL path
	path := r.URL.Path
	if len(path) <= 6 { // "/user/" is 6 characters
		http.Error(w, "User ID required", http.StatusBadRequest)
		return
	}
	userID := path[6:] // Remove "/user/" prefix

	resp, err := g.usersClient.GetUser(context.Background(), &users.GetUserRequest{
		UserId: userID,
	})
	if err != nil {
		http.Error(w, "User not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

const defaultHistoryLimit = 50

// historyRequest parses pagination parameters for /chat/history:
//
//	limit      page size (default 50)
//	before     RFC 3339 timestamp of the oldest message already loaded
//	before_id  message_id of that message (required with before)
//
// Pages are returned newest first; pass the last message of a page as the
// cursor to fetch the next (older) one.
func historyRequest(q url.Values) (*chat.GetMessageHistoryRequest, error) {
	req := &chat.GetMessageHistoryRequest{Limit: defaultHistoryLimit}

	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid limit")
		}
		req.Limit = int32(min(n, 200))
	}

	before, beforeID := q.Get("before"), q.Get("before_id")
	if (before == "") != (beforeID == "") {
		return nil, fmt.Errorf("before and before_id must be used together")
	}
	if before != "" {
		ts, err := time.Parse(time.RFC3339Nano, before)
		if err != nil {
			return nil, fmt.Errorf("invalid before timestamp, expected RFC 3339")
		}
		req.LastTimestamp = timestamppb.New(ts)
		req.LastMessageId = beforeID
	}

	return req, nil
}

func (g *Gateway) handleGetChatHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Extract parameters from query string
	userID1 := r.URL.Query().Get("user1")
	userID2 := r.URL.Query().Get("user2")

	if userID1 == "" || userID2 == "" {
		http.Error(w, "Both user1 and user2 parameters required", http.StatusBadRequest)
		return
	}

	// Verify that the authenticated user is one of the participants
	authUserID := userIDFromContext(r.Context())
	if userID1 != authUserID && userID2 != authUserID {
		http.Error(w, "Forbidden: You can only access your own chat history", http.StatusForbidden)
		return
	}

	histReq, err := historyRequest(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	histReq.UserId1 = userID1
	histReq.UserId2 = userID2

	// Get chat history from chat service
	resp, err := g.chatClient.GetMessageHistory(r.Context(), histReq)
	if err != nil {
		log.Printf("Failed to get chat history: %v", err)
		http.Error(w, "Failed to get chat history", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// demoPagePath is the static page served for every route not handled by the
// gateway.
const demoPagePath = "/app/demo/index.html"

// envOr returns the value of the environment variable key, or def when the
// variable is unset or empty.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// config holds the gateway settings read from the environment.
type config struct {
	metricsAddr string
	usersURL    string
	chatURL     string
	presenceURL string
	natsURL     string
	mediaURL    string
}

// configFromEnv reads the gateway settings, falling back to the defaults for
// a local setup.
func configFromEnv() config {
	return config{
		metricsAddr: envOr("METRICS_ADDR_GATEWAY", ":9090"),
		usersURL:    envOr("USERS_SERVICE_URL", "localhost:50051"),
		chatURL:     envOr("CHAT_SERVICE_URL", "localhost:50053"),
		presenceURL: envOr("PRESENCE_SERVICE_URL", "localhost:50052"),
		natsURL:     envOr("NATS_URL", nats.DefaultURL),
		mediaURL:    envOr("MEDIA_SERVICE_URL", "http://localhost:8081"),
	}
}

// jwtSecretFromEnv returns JWT_SECRET, falling back to a demo secret.
func jwtSecretFromEnv() string {
	secret := os.Getenv("JWT_SECRET")
	if secret == "" {
		log.Println("WARNING: JWT_SECRET not set; using default for demo")
		secret = "default_secret_change_me"
	}
	return secret
}

// registerCollectors registers the gateway metrics with reg.
func registerCollectors(reg prometheus.Registerer) {
	reg.MustRegister(wsConnections, wsMessages)
}

// registerMetricsRoute exposes the default Prometheus registry on mux.
func registerMetricsRoute(mux *http.ServeMux) {
	mux.Handle("/metrics", promhttp.Handler())
}

// dialService creates a lazily connecting, plaintext gRPC client for target.
func dialService(target string) (*grpc.ClientConn, error) {
	return grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
}

// newMediaProxy returns a reverse proxy forwarding requests to rawURL.
func newMediaProxy(rawURL string) (*httputil.ReverseProxy, error) {
	remote, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	return httputil.NewSingleHostReverseProxy(remote), nil
}

func newGateway(
	usersConn, chatConn, presenceConn grpc.ClientConnInterface,
	bus messageBus,
	proxy *httputil.ReverseProxy,
	secret []byte,
) *Gateway {
	return &Gateway{
		usersClient:    users.NewUsersServiceClient(usersConn),
		chatClient:     chat.NewChatServiceClient(chatConn),
		presenceClient: presence.NewPresenceServiceClient(presenceConn),
		natsConn:       bus,
		mediaProxy:     proxy,
		clients:        make(map[string]*Client),
		jwtSecret:      secret,
	}
}

// registerRoutes registers the gateway's HTTP API on mux. Unmatched paths
// serve the file at demoPage.
func registerRoutes(mux *http.ServeMux, gateway *Gateway, demoPage string) {
	mux.HandleFunc("/ws", gateway.handleWebSocket)
	mux.HandleFunc("/login", gateway.handleLogin)
	mux.HandleFunc("/register", gateway.handleRegister)
	mux.HandleFunc("/upload", gateway.authMiddleware(func(w http.ResponseWriter, r *http.Request) {
		gateway.mediaProxy.ServeHTTP(w, r)
	}))
	mux.HandleFunc("/user/", gateway.authMiddleware(gateway.handleGetUser))
	mux.HandleFunc("/chat/history", gateway.authMiddleware(gateway.handleGetChatHistory))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, demoPage)
	})
}

func main() {
	// Metrics
	registerCollectors(prometheus.DefaultRegisterer)
	cfg := configFromEnv()
	go func() {
		registerMetricsRoute(http.DefaultServeMux)
		log.Printf("Gateway metrics on %s", cfg.metricsAddr)
		_ = http.ListenAndServe(cfg.metricsAddr, nil)
	}()
	// Connect to gRPC services
	usersConn, err := dialService(cfg.usersURL)
	if err != nil {
		log.Fatalf("Failed to connect to users service: %v", err)
	}
	defer usersConn.Close()

	chatConn, err := dialService(cfg.chatURL)
	if err != nil {
		log.Fatalf("Failed to connect to chat service: %v", err)
	}
	defer chatConn.Close()

	presenceConn, err := dialService(cfg.presenceURL)
	if err != nil {
		log.Fatalf("Failed to connect to presence service: %v", err)
	}
	defer presenceConn.Close()

	// Connect to NATS
	nc, err := nats.Connect(cfg.natsURL)
	if err != nil {
		log.Fatalf("Failed to connect to NATS: %v", err)
	}
	defer nc.Close()

	// Media Proxy
	proxy, err := newMediaProxy(cfg.mediaURL)
	if err != nil {
		log.Fatalf("Failed to parse media URL: %v", err)
	}

	gateway := newGateway(usersConn, chatConn, presenceConn, nc, proxy, []byte(jwtSecretFromEnv()))

	// Subscribe to user status updates
	gateway.subscribeToUserStatus()

	// HTTP routes
	registerRoutes(http.DefaultServeMux, gateway, demoPagePath)

	log.Println("API Gateway listening on :8080")
	log.Fatal(http.ListenAndServe(":8080", nil))
}
