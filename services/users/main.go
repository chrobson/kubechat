package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"os"

	"github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc"

	users "kubechat/proto/users"
)

type User struct {
	ID       string
	Username string
	Email    string
	Password string
	Online   bool
}

type server struct {
	users.UnimplementedUsersServiceServer
	users     map[string]*User
	mutex     sync.RWMutex
	jwtSecret []byte
	hashCost  int // bcrypt cost; zero means bcrypt.DefaultCost

	// issueToken overrides token generation; nil means generateJWT.
	issueToken func(userID string) (string, error)
}

const (
	defaultMetricsAddr = ":9091"
	// Must match the api-gateway fallback, otherwise issued tokens never verify.
	defaultJWTSecret = "default_secret_change_me"
)

func newServer(jwtSecret string) *server {
	return &server{
		users:     make(map[string]*User),
		jwtSecret: []byte(jwtSecret),
	}
}

var (
	loginSuccess = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "users_login_success_total",
		Help: "Number of successful logins",
	})
	loginFailure = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "users_login_failure_total",
		Help: "Number of failed logins",
	})
)

func (s *server) CreateUser(ctx context.Context, req *users.CreateUserRequest) (*users.CreateUserResponse, error) {
	// Apply timeout to bound work
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	if strings.TrimSpace(req.Username) == "" || req.Password == "" {
		return &users.CreateUserResponse{
			Success: false,
			Message: "Username and password are required",
		}, nil
	}

	s.mutex.Lock()
	defer s.mutex.Unlock()

	// Check if username already exists
	for _, user := range s.users {
		if user.Username == req.Username {
			return &users.CreateUserResponse{
				Success: false,
				Message: "Username already exists",
			}, nil
		}
	}

	// Generate deterministic user ID from username
	userID := generateUserID(req.Username)

	// Hash password
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), s.bcryptCost())
	if err != nil {
		return &users.CreateUserResponse{
			Success: false,
			Message: "Failed to hash password",
		}, err
	}

	user := &User{
		ID:       userID,
		Username: req.Username,
		Email:    req.Email,
		Password: string(hashedPassword),
		Online:   false,
	}

	s.users[userID] = user

	return &users.CreateUserResponse{
		UserId:  userID,
		Success: true,
		Message: "User created successfully",
	}, nil
}

func (s *server) LoginUser(ctx context.Context, req *users.LoginUserRequest) (*users.LoginUserResponse, error) {
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	s.mutex.Lock()
	defer s.mutex.Unlock()

	var user *User
	for _, u := range s.users {
		if u.Username == req.Username {
			user = u
			break
		}
	}

	if user == nil {
		loginFailure.Inc()
		return &users.LoginUserResponse{
			Success: false,
			Message: "User not found",
		}, nil
	}

	// Check password
	err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(req.Password))
	if err != nil {
		loginFailure.Inc()
		return &users.LoginUserResponse{
			Success: false,
			Message: "Invalid password",
		}, nil
	}

	// Generate JWT token
	token, err := s.newToken(user.ID)
	if err != nil {
		return &users.LoginUserResponse{
			Success: false,
			Message: "Failed to generate token",
		}, err
	}

	user.Online = true
	loginSuccess.Inc()

	return &users.LoginUserResponse{
		UserId:  user.ID,
		Token:   token,
		Success: true,
		Message: "Login successful",
	}, nil
}

func (s *server) GetUser(ctx context.Context, req *users.GetUserRequest) (*users.GetUserResponse, error) {
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	s.mutex.RLock()
	defer s.mutex.RUnlock()

	user, exists := s.users[req.UserId]
	if !exists {
		return nil, fmt.Errorf("user not found")
	}

	return &users.GetUserResponse{
		UserId:   user.ID,
		Username: user.Username,
		Email:    user.Email,
		Online:   user.Online,
	}, nil
}

func (s *server) bcryptCost() int {
	if s.hashCost == 0 {
		return bcrypt.DefaultCost
	}
	return s.hashCost
}

func generateID() string {
	bytes := make([]byte, 16)
	rand.Read(bytes)
	return hex.EncodeToString(bytes)
}

func generateUserID(username string) string {
	hash := sha256.Sum256([]byte(username))
	return hex.EncodeToString(hash[:16]) // Use first 16 bytes
}

func (s *server) newToken(userID string) (string, error) {
	if s.issueToken != nil {
		return s.issueToken(userID)
	}
	return s.generateJWT(userID)
}

func (s *server) generateJWT(userID string) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"user_id": userID,
		"exp":     time.Now().Add(time.Hour * 24).Unix(),
	})

	tokenString, err := token.SignedString(s.jwtSecret)
	return tokenString, err
}

func metricsAddrFromEnv(getenv func(string) string) string {
	if addr := getenv("METRICS_ADDR_USERS"); addr != "" {
		return addr
	}
	return defaultMetricsAddr
}

func jwtSecretFromEnv(getenv func(string) string) string {
	secret := getenv("JWT_SECRET")
	if secret == "" {
		log.Println("WARNING: JWT_SECRET not set; using default for demo")
		secret = defaultJWTSecret
	}
	return secret
}

func registerMetrics(reg prometheus.Registerer) {
	reg.MustRegister(loginSuccess, loginFailure)
}

// metricsMux registers h at /metrics on mux and returns mux. main passes
// http.DefaultServeMux so handlers registered there by imported packages
// (expvar, x/net/trace) stay reachable on the metrics port.
func metricsMux(mux *http.ServeMux, h http.Handler) *http.ServeMux {
	mux.Handle("/metrics", h)
	return mux
}

func serveMetrics(addr string, h http.Handler) error {
	log.Printf("Users metrics on %s", addr)
	return http.ListenAndServe(addr, h)
}

// serve runs the gRPC server on lis until Serve fails or ctx is canceled,
// in which case it stops gracefully and returns nil.
func serve(ctx context.Context, lis net.Listener, srv *server) error {
	gs := grpc.NewServer()
	users.RegisterUsersServiceServer(gs, srv)

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			gs.GracefulStop()
		case <-done:
		}
	}()

	// Serve reports ErrServerStopped when ctx was canceled before it started.
	if err := gs.Serve(lis); !errors.Is(err, grpc.ErrServerStopped) {
		return err
	}
	return nil
}

func main() {
	// Metrics registry and endpoint
	registerMetrics(prometheus.DefaultRegisterer)
	metricsAddr := metricsAddrFromEnv(os.Getenv)
	go func() {
		_ = serveMetrics(metricsAddr, metricsMux(http.DefaultServeMux, promhttp.Handler()))
	}()

	secret := jwtSecretFromEnv(os.Getenv)

	lis, err := net.Listen("tcp", ":50051")
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	log.Println("Users service listening on :50051")
	if err := serve(context.Background(), lis, newServer(secret)); err != nil {
		log.Fatalf("Failed to serve: %v", err)
	}
}
