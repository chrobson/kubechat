package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"

	chat "kubechat/proto/chat"
	messagestore "kubechat/proto/messagestore"
)

// publisher is the subset of *nats.Conn used by the chat service.
type publisher interface {
	Publish(subject string, data []byte) error
}

type server struct {
	chat.UnimplementedChatServiceServer
	natsConn         publisher
	messageStoreConn messagestore.MessageStoreServiceClient
}

var (
	publishLatency = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "chat_nats_publish_seconds",
		Help:    "Latency of NATS publish operations",
		Buckets: prometheus.DefBuckets,
	})
)

func (s *server) SendMessage(ctx context.Context, req *chat.SendMessageRequest) (*chat.SendMessageResponse, error) {
	// Set a timeout for the whole operation
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	messageID := generateMessageID()
	now := time.Now()

	message := &chat.Message{
		MessageId:   messageID,
		SenderId:    req.SenderId,
		RecipientId: req.RecipientId,
		Content:     req.Message,
		Timestamp:   timestamppb.New(now),
	}

	// Publish message to NATS for real-time delivery
	messageData, err := json.Marshal(message)
	if err != nil {
		return &chat.SendMessageResponse{
			Success: false,
			Error:   "Failed to marshal message",
		}, err
	}

	// Publish to recipient's channel
	recipientSubject := "chat.messages." + req.RecipientId
	publishStart := time.Now()
	err = s.natsConn.Publish(recipientSubject, messageData)
	if err != nil {
		return &chat.SendMessageResponse{
			Success: false,
			Error:   "Failed to publish message to recipient",
		}, err
	}
	publishLatency.Observe(time.Since(publishStart).Seconds())

	// Also publish to sender's channel so they can see their own message
	senderSubject := "chat.messages." + req.SenderId
	err = s.natsConn.Publish(senderSubject, messageData)
	if err != nil {
		log.Printf("Failed to publish message to sender: %v", err)
		// Don't return error for sender notification failure, message was delivered to recipient
	}

	// Store message in message store service
	if s.messageStoreConn != nil {
		storeReq := &messagestore.StoreMessageRequest{
			MessageId:   messageID,
			SenderId:    req.SenderId,
			RecipientId: req.RecipientId,
			Content:     req.Message,
			Timestamp:   timestamppb.New(now),
		}
		_, err := s.messageStoreConn.StoreMessage(ctx, storeReq)
		if err != nil {
			log.Printf("Failed to store message: %v", err)
		}
	}

	return &chat.SendMessageResponse{
		MessageId: messageID,
		Success:   true,
	}, nil
}

func (s *server) GetMessageHistory(ctx context.Context, req *chat.GetMessageHistoryRequest) (*chat.GetMessageHistoryResponse, error) {
	if s.messageStoreConn == nil {
		return &chat.GetMessageHistoryResponse{
			Messages: []*chat.Message{},
		}, nil
	}

	storeReq := &messagestore.GetMessageHistoryRequest{
		UserId1:       req.UserId1,
		UserId2:       req.UserId2,
		Limit:         req.Limit,
		Offset:        req.Offset,
		LastMessageId: req.LastMessageId,
		LastTimestamp: req.LastTimestamp,
	}

	resp, err := s.messageStoreConn.GetMessageHistory(ctx, storeReq)
	if err != nil {
		return nil, err
	}

	var messages []*chat.Message
	for _, stored := range resp.Messages {
		messages = append(messages, &chat.Message{
			MessageId:   stored.MessageId,
			SenderId:    stored.SenderId,
			RecipientId: stored.RecipientId,
			Content:     stored.Content,
			Timestamp:   stored.Timestamp,
		})
	}

	return &chat.GetMessageHistoryResponse{
		Messages: messages,
	}, nil
}

func generateMessageID() string {
	bytes := make([]byte, 16)
	rand.Read(bytes)
	return hex.EncodeToString(bytes)
}

// config holds the service settings read from the environment.
type config struct {
	metricsAddr     string
	natsURL         string
	messageStoreURL string
}

// loadConfig builds the configuration using getenv to look up variables and
// applies defaults for unset ones.
func loadConfig(getenv func(string) string) config {
	cfg := config{
		metricsAddr:     getenv("METRICS_ADDR_CHAT"),
		natsURL:         getenv("NATS_URL"),
		messageStoreURL: getenv("MESSAGE_STORE_URL"),
	}
	if cfg.metricsAddr == "" {
		cfg.metricsAddr = ":9092"
	}
	if cfg.natsURL == "" {
		cfg.natsURL = nats.DefaultURL
	}
	if cfg.messageStoreURL == "" {
		cfg.messageStoreURL = "localhost:50054"
	}
	return cfg
}

// registerMetricsHandler exposes the Prometheus metrics on mux.
func registerMetricsHandler(mux *http.ServeMux) {
	mux.Handle("/metrics", promhttp.Handler())
}

// dialMessageStore creates a message store client for the given target. The
// returned closer releases the underlying connection.
func dialMessageStore(target string) (messagestore.MessageStoreServiceClient, io.Closer, error) {
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, nil, err
	}
	return messagestore.NewMessageStoreServiceClient(conn), conn, nil
}

// newGRPCServer returns a gRPC server with the chat service registered.
func newGRPCServer(pub publisher, store messagestore.MessageStoreServiceClient) *grpc.Server {
	s := grpc.NewServer()
	chat.RegisterChatServiceServer(s, &server{
		natsConn:         pub,
		messageStoreConn: store,
	})
	return s
}

func main() {
	cfg := loadConfig(os.Getenv)

	// Metrics
	prometheus.MustRegister(publishLatency)
	go func() {
		registerMetricsHandler(http.DefaultServeMux)
		log.Printf("Chat metrics on %s", cfg.metricsAddr)
		_ = http.ListenAndServe(cfg.metricsAddr, nil)
	}()

	// Connect to NATS
	nc, err := nats.Connect(cfg.natsURL)
	if err != nil {
		log.Fatalf("Failed to connect to NATS: %v", err)
	}
	defer nc.Close()

	// Connect to message store service (optional)
	messageStoreConn, closer, err := dialMessageStore(cfg.messageStoreURL)
	if err != nil {
		log.Printf("Failed to connect to message store service: %v", err)
	} else {
		defer closer.Close()
	}

	lis, err := net.Listen("tcp", ":50053")
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	s := newGRPCServer(nc, messageStoreConn)

	log.Println("Chat service listening on :50053")
	if err := s.Serve(lis); err != nil {
		log.Fatalf("Failed to serve: %v", err)
	}
}
