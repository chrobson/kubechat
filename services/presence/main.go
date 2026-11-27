package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"
	presence "kubechat/proto/presence"
)

// publisher is the subset of *nats.Conn used by the presence service.
type publisher interface {
	Publish(subject string, data []byte) error
}

type server struct {
	presence.UnimplementedPresenceServiceServer
	redisClient *redis.Client
	natsConn    publisher
}

const (
	onlineUsersKey = "presence:online"
	userStatusKey  = "presence:status:%s"
)

func (s *server) SetUserOnline(ctx context.Context, req *presence.SetUserOnlineRequest) (*presence.SetUserOnlineResponse, error) {
	now := time.Now()

	// Store in Redis Set and Hash
	pipe := s.redisClient.Pipeline()
	pipe.SAdd(ctx, onlineUsersKey, req.UserId)
	pipe.HSet(ctx, fmt.Sprintf(userStatusKey, req.UserId), "online", true, "last_seen", now.Format(time.RFC3339))
	_, err := pipe.Exec(ctx)

	if err != nil {
		log.Printf("Failed to set user online in Redis: %v", err)
		return nil, err
	}

	// Publish status update to NATS
	event := &presence.UserStatusEvent{
		UserId:    req.UserId,
		Online:    true,
		Timestamp: timestamppb.New(now),
	}

	eventData, _ := json.Marshal(event)
	s.natsConn.Publish("users.status", eventData)

	return &presence.SetUserOnlineResponse{
		Success: true,
		Message: "User set to online",
	}, nil
}

func (s *server) SetUserOffline(ctx context.Context, req *presence.SetUserOfflineRequest) (*presence.SetUserOfflineResponse, error) {
	now := time.Now()

	// Update Redis
	pipe := s.redisClient.Pipeline()
	pipe.SRem(ctx, onlineUsersKey, req.UserId)
	pipe.HSet(ctx, fmt.Sprintf(userStatusKey, req.UserId), "online", false, "last_seen", now.Format(time.RFC3339))
	_, err := pipe.Exec(ctx)

	if err != nil {
		log.Printf("Failed to set user offline in Redis: %v", err)
		return nil, err
	}

	// Publish status update to NATS
	event := &presence.UserStatusEvent{
		UserId:    req.UserId,
		Online:    false,
		Timestamp: timestamppb.New(now),
	}

	eventData, _ := json.Marshal(event)
	s.natsConn.Publish("users.status", eventData)

	return &presence.SetUserOfflineResponse{
		Success: true,
		Message: "User set to offline",
	}, nil
}

func (s *server) GetUserStatus(ctx context.Context, req *presence.GetUserStatusRequest) (*presence.GetUserStatusResponse, error) {
	res, err := s.redisClient.HGetAll(ctx, fmt.Sprintf(userStatusKey, req.UserId)).Result()
	if err != nil || len(res) == 0 {
		return &presence.GetUserStatusResponse{
			UserId:   req.UserId,
			Online:   false,
			LastSeen: timestamppb.New(time.Now()),
		}, nil
	}

	online := res["online"] == "1"
	lastSeen, _ := time.Parse(time.RFC3339, res["last_seen"])

	return &presence.GetUserStatusResponse{
		UserId:   req.UserId,
		Online:   online,
		LastSeen: timestamppb.New(lastSeen),
	}, nil
}

func (s *server) GetOnlineUsers(ctx context.Context, req *presence.GetOnlineUsersRequest) (*presence.GetOnlineUsersResponse, error) {
	onlineUsers, err := s.redisClient.SMembers(ctx, onlineUsersKey).Result()
	if err != nil {
		log.Printf("Failed to get online users from Redis: %v", err)
		return nil, err
	}

	return &presence.GetOnlineUsersResponse{
		UserIds: onlineUsers,
	}, nil
}

// config holds the service settings read from the environment.
type config struct {
	natsURL   string
	redisAddr string
}

// loadConfig builds the configuration using getenv to look up variables and
// applies defaults for unset ones.
func loadConfig(getenv func(string) string) config {
	cfg := config{
		natsURL:   getenv("NATS_URL"),
		redisAddr: getenv("REDIS_ADDR"),
	}
	if cfg.natsURL == "" {
		cfg.natsURL = nats.DefaultURL
	}
	if cfg.redisAddr == "" {
		cfg.redisAddr = "localhost:6379"
	}
	return cfg
}

// newRedisClient connects to Redis at addr and verifies the connection.
func newRedisClient(ctx context.Context, addr string) (*redis.Client, error) {
	rdb := redis.NewClient(&redis.Options{
		Addr: addr,
	})
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, err
	}
	return rdb, nil
}

// newGRPCServer returns a gRPC server with the presence service registered.
func newGRPCServer(rdb *redis.Client, pub publisher) *grpc.Server {
	s := grpc.NewServer()
	presence.RegisterPresenceServiceServer(s, &server{
		redisClient: rdb,
		natsConn:    pub,
	})
	return s
}

func main() {
	cfg := loadConfig(os.Getenv)

	// Connect to NATS
	nc, err := nats.Connect(cfg.natsURL)
	if err != nil {
		log.Fatalf("Failed to connect to NATS: %v", err)
	}
	defer nc.Close()

	// Connect to Redis
	rdb, err := newRedisClient(context.Background(), cfg.redisAddr)
	if err != nil {
		log.Fatalf("Failed to connect to Redis: %v", err)
	}
	defer rdb.Close()

	lis, err := net.Listen("tcp", ":50052")
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	s := newGRPCServer(rdb, nc)

	log.Println("Presence service listening on :50052")
	if err := s.Serve(lis); err != nil {
		log.Fatalf("Failed to serve: %v", err)
	}
}
