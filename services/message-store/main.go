package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	_ "github.com/lib/pq"
	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	chat "kubechat/proto/chat"
	messagestore "kubechat/proto/messagestore"
)

// subscriber is the subset of *nats.Conn used by the message store.
type subscriber interface {
	Subscribe(subject string, cb nats.MsgHandler) (*nats.Subscription, error)
}

type server struct {
	messagestore.UnimplementedMessageStoreServiceServer
	db       *sql.DB
	natsConn subscriber
}

var (
	dbQueryLatency = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "messagestore_db_query_seconds",
		Help:    "Latency of DB queries",
		Buckets: prometheus.DefBuckets,
	})
)

func (s *server) StoreMessage(ctx context.Context, req *messagestore.StoreMessageRequest) (*messagestore.StoreMessageResponse, error) {
	// If database is not available, just log and return success
	if s.db == nil {
		log.Printf("Database not available, message not persisted: %s from %s to %s",
			req.Content, req.SenderId, req.RecipientId)
		return &messagestore.StoreMessageResponse{
			Success: true,
		}, nil
	}

	query := `
		INSERT INTO messages (message_id, sender_id, recipient_id, content, timestamp, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (message_id) DO NOTHING`

	_, err := s.db.ExecContext(ctx, query,
		req.MessageId,
		req.SenderId,
		req.RecipientId,
		req.Content,
		req.Timestamp.AsTime(),
		time.Now(),
	)

	if err != nil {
		log.Printf("Failed to store message in database: %v", err)
		return &messagestore.StoreMessageResponse{
			Success: false,
			Error:   err.Error(),
		}, err
	}

	return &messagestore.StoreMessageResponse{
		Success: true,
	}, nil
}

func (s *server) GetMessageHistory(ctx context.Context, req *messagestore.GetMessageHistoryRequest) (*messagestore.GetMessageHistoryResponse, error) {
	// If database is not available, return empty history
	if s.db == nil {
		log.Printf("Database not available, returning empty message history")
		return &messagestore.GetMessageHistoryResponse{
			Messages: []*messagestore.StoredMessage{},
		}, nil
	}

	query, args := historyQuery(req)
	qStart := time.Now()
	rows, err := s.db.QueryContext(ctx, query, args...)

	if err != nil {
		log.Printf("Failed to query message history: %v", err)
		return nil, err
	}
	defer rows.Close()
	dbQueryLatency.Observe(time.Since(qStart).Seconds())

	var messages []*messagestore.StoredMessage
	for rows.Next() {
		var msg messagestore.StoredMessage
		var timestamp, createdAt time.Time

		err := rows.Scan(
			&msg.MessageId,
			&msg.SenderId,
			&msg.RecipientId,
			&msg.Content,
			&timestamp,
			&createdAt,
		)
		if err != nil {
			log.Printf("Error scanning message: %v", err)
			continue
		}

		msg.Timestamp = timestamppb.New(timestamp)
		msg.CreatedAt = timestamppb.New(createdAt)
		messages = append(messages, &msg)
	}
	if err := rows.Err(); err != nil {
		log.Printf("Failed to read message history: %v", err)
		return nil, err
	}

	return &messagestore.GetMessageHistoryResponse{
		Messages: messages,
	}, nil
}

const (
	defaultHistoryLimit = 50
	maxHistoryLimit     = 200
)

// historyQuery builds the SQL query and arguments for a page of conversation
// history between two users. When a cursor (LastTimestamp + LastMessageId) is
// given, keyset pagination is used; otherwise it falls back to LIMIT/OFFSET.
func historyQuery(req *messagestore.GetMessageHistoryRequest) (string, []interface{}) {
	limit := req.Limit
	switch {
	case limit <= 0:
		limit = defaultHistoryLimit
	case limit > maxHistoryLimit:
		limit = maxHistoryLimit
	}
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}

	if req.LastTimestamp != nil {
		// Cursor-based pagination: filter by timestamp and message_id to handle same-second messages
		query := `
			SELECT message_id, sender_id, recipient_id, content, timestamp, created_at
			FROM messages
			WHERE ((sender_id = $1 AND recipient_id = $2) OR (sender_id = $2 AND recipient_id = $1))
			  AND (timestamp < $3 OR (timestamp = $3 AND message_id < $4))
			ORDER BY timestamp DESC, message_id DESC
			LIMIT $5`
		return query, []interface{}{req.UserId1, req.UserId2, req.LastTimestamp.AsTime(), req.LastMessageId, limit}
	}

	// Standard query (first page or legacy offset)
	query := `
		SELECT message_id, sender_id, recipient_id, content, timestamp, created_at
		FROM messages
		WHERE (sender_id = $1 AND recipient_id = $2) OR (sender_id = $2 AND recipient_id = $1)
		ORDER BY timestamp DESC, message_id DESC
		LIMIT $3 OFFSET $4`
	return query, []interface{}{req.UserId1, req.UserId2, limit, offset}
}

func (s *server) DeleteMessage(ctx context.Context, req *messagestore.DeleteMessageRequest) (*messagestore.DeleteMessageResponse, error) {
	if s.db == nil {
		return &messagestore.DeleteMessageResponse{
			Success: false,
			Error:   "Database not available",
		}, nil
	}

	query := `DELETE FROM messages WHERE message_id = $1 AND sender_id = $2`

	result, err := s.db.ExecContext(ctx, query, req.MessageId, req.UserId)
	if err != nil {
		return &messagestore.DeleteMessageResponse{
			Success: false,
			Error:   err.Error(),
		}, err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return &messagestore.DeleteMessageResponse{
			Success: false,
			Error:   err.Error(),
		}, err
	}

	if rowsAffected == 0 {
		return &messagestore.DeleteMessageResponse{
			Success: false,
			Error:   "Message not found or not authorized to delete",
		}, nil
	}

	return &messagestore.DeleteMessageResponse{
		Success: true,
	}, nil
}

func (s *server) subscribeToMessages() {
	_, err := s.natsConn.Subscribe("chat.messages.*", func(msg *nats.Msg) {
		s.handleChatMessage(msg.Data)
	})

	if err != nil {
		log.Printf("Failed to subscribe to messages: %v", err)
	} else {
		log.Println("Subscribed to chat messages from NATS")
	}
}

// handleChatMessage persists a chat message received from NATS.
func (s *server) handleChatMessage(data []byte) {
	var message chat.Message
	err := json.Unmarshal(data, &message)
	if err != nil {
		log.Printf("Failed to unmarshal message: %v", err)
		return
	}

	// Store the message
	storeReq := &messagestore.StoreMessageRequest{
		MessageId:   message.MessageId,
		SenderId:    message.SenderId,
		RecipientId: message.RecipientId,
		Content:     message.Content,
		Timestamp:   message.Timestamp,
	}

	_, err = s.StoreMessage(context.Background(), storeReq)
	if err != nil {
		log.Printf("Failed to store message from NATS: %v", err)
	}
}

// envOr returns the value of the environment variable key or def when it is
// not set or empty.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// dbConnStr builds the database connection string from the environment.
func dbConnStr() string {
	dbHost := envOr("DB_HOST", "postgres") // Docker service name
	dbPort := envOr("DB_PORT", "5432")
	dbUser := envOr("DB_USER", "user")
	dbPassword := envOr("DB_PASSWORD", "password")
	dbName := envOr("DB_NAME", "kubechat")

	return fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable",
		dbUser, dbPassword, dbHost, dbPort, dbName)
}

func initDB() (*sql.DB, error) {
	return connectDB(sql.Open)
}

// connectDB opens the database with the given opener, checks the connection
// and creates the schema.
func connectDB(open func(driverName, dsn string) (*sql.DB, error)) (*sql.DB, error) {
	connStr := dbConnStr()

	log.Printf("Attempting to connect to database: %s", connStr)

	db, err := open("postgres", connStr)
	if err != nil {
		log.Printf("Failed to open database connection: %v", err)
		return nil, err
	}

	// Test the connection
	err = db.Ping()
	if err != nil {
		log.Printf("Failed to ping database: %v", err)
		db.Close()
		return nil, err
	}

	err = createSchema(db)
	if err != nil {
		log.Printf("Failed to create table: %v", err)
		db.Close()
		return nil, err
	}

	log.Println("Successfully connected to database and created tables")
	return db, nil
}

// createSchema creates the messages table when it does not exist.
func createSchema(db *sql.DB) error {
	createTableQuery := `
		CREATE TABLE IF NOT EXISTS messages (
			id SERIAL PRIMARY KEY,
			message_id VARCHAR(255) UNIQUE NOT NULL,
			sender_id VARCHAR(255) NOT NULL,
			recipient_id VARCHAR(255) NOT NULL,
			content TEXT NOT NULL,
			timestamp TIMESTAMP NOT NULL,
			created_at TIMESTAMP NOT NULL
		)`

	_, err := db.Exec(createTableQuery)
	return err
}

// run serves the gRPC API on lis until serving fails or ctx is cancelled, in
// which case it stops gracefully and returns nil.
func run(ctx context.Context, lis net.Listener, db *sql.DB, nc subscriber) error {
	s := grpc.NewServer()
	messageStoreServer := &server{
		db:       db,
		natsConn: nc,
	}

	// Subscribe to incoming messages from NATS
	if nc != nil {
		go messageStoreServer.subscribeToMessages()
	}

	messagestore.RegisterMessageStoreServiceServer(s, messageStoreServer)

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			s.GracefulStop()
		case <-done:
		}
	}()

	// Serve reports ErrServerStopped when ctx was cancelled before it started.
	if err := s.Serve(lis); !errors.Is(err, grpc.ErrServerStopped) {
		return err
	}
	return nil
}

func main() {
	// Metrics
	prometheus.MustRegister(dbQueryLatency)
	metricsAddr := envOr("METRICS_ADDR_STORE", ":9093")
	go func() {
		http.Handle("/metrics", promhttp.Handler())
		log.Printf("Message-store metrics on %s", metricsAddr)
		_ = http.ListenAndServe(metricsAddr, nil)
	}()

	// Connect to database
	db, err := initDB()
	if err != nil {
		log.Printf("Database connection failed, running without persistence: %v", err)
	}

	// Connect to NATS
	nc, err := nats.Connect(envOr("NATS_URL", nats.DefaultURL))
	if err != nil {
		log.Fatalf("Failed to connect to NATS: %v", err)
	}
	defer nc.Close()

	lis, err := net.Listen("tcp", ":50054")
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	log.Println("Message store service listening on :50054")
	if err := run(context.Background(), lis, db, nc); err != nil {
		log.Fatalf("Failed to serve: %v", err)
	}
}
