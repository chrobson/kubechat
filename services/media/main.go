package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/s3utils"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	media "kubechat/proto/media"
)

// metaOriginalName is the user metadata key holding the uploaded file name.
const metaOriginalName = "originalname"

// objectInfo describes an object kept in the object store.
type objectInfo struct {
	ContentType  string
	Size         int64
	LastModified time.Time
	// Metadata holds user metadata. Keys are case-insensitive and always
	// reported in lower case.
	Metadata map[string]string
}

// objectStore is the object storage API used by the media service. All
// operations act on the single bucket the store was configured with.
type objectStore interface {
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string, metadata map[string]string) error
	Stat(ctx context.Context, key string) (objectInfo, error)
}

// bucketAdmin is what the startup bucket bootstrap needs from the object
// store.
type bucketAdmin interface {
	BucketExists(ctx context.Context) (bool, error)
	CreateBucket(ctx context.Context) error
	SetPublicRead(ctx context.Context) error
}

// s3Store implements objectStore and bucketAdmin on top of any S3-compatible
// server. It is the only place that knows about the S3 client library.
type s3Store struct {
	client *minio.Client
	bucket string
}

func newS3Store(cfg config) (*s3Store, error) {
	// A malformed bucket name is rejected by the client library before any
	// request is sent, so report it here instead of retrying the bucket check
	// as if the store was not ready.
	if err := s3utils.CheckValidBucketName(cfg.Bucket); err != nil {
		return nil, fmt.Errorf("bucket name %q: %w", cfg.Bucket, err)
	}
	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: cfg.UseSSL,
	})
	if err != nil {
		return nil, err
	}
	return &s3Store{client: client, bucket: cfg.Bucket}, nil
}

func (s *s3Store) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string, metadata map[string]string) error {
	_, err := s.client.PutObject(ctx, s.bucket, key, r, size, minio.PutObjectOptions{
		ContentType:  contentType,
		UserMetadata: metadata,
	})
	return err
}

func (s *s3Store) Stat(ctx context.Context, key string) (objectInfo, error) {
	info, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return objectInfo{}, err
	}
	return objectInfo{
		ContentType:  info.ContentType,
		Size:         info.Size,
		LastModified: info.LastModified,
		Metadata:     lowerKeys(info.UserMetadata),
	}, nil
}

func (s *s3Store) BucketExists(ctx context.Context) (bool, error) {
	return s.client.BucketExists(ctx, s.bucket)
}

// CreateBucket creates the bucket. A bucket that another instance created in
// the meantime is not an error.
func (s *s3Store) CreateBucket(ctx context.Context) error {
	err := s.client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{})
	if err != nil && minio.ToErrorResponse(err).Code == minio.BucketAlreadyOwnedByYou {
		return nil
	}
	return err
}

func (s *s3Store) SetPublicRead(ctx context.Context) error {
	return s.client.SetBucketPolicy(ctx, s.bucket, publicReadPolicy(s.bucket))
}

// publicReadPolicy returns the bucket policy letting anyone download objects
// from the bucket, and nothing else.
func publicReadPolicy(bucket string) string {
	return fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":["*"]},"Action":["s3:GetObject"],"Resource":["arn:aws:s3:::%s/*"]}]}`, bucket)
}

// lowerKeys returns a copy of m with all keys lower-cased. S3 clients report
// user metadata keys in the casing of the HTTP header that carried them.
func lowerKeys(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[strings.ToLower(k)] = v
	}
	return out
}

// config is the media service configuration.
type config struct {
	Endpoint  string
	AccessKey string
	SecretKey string
	UseSSL    bool
	Bucket    string
	PublicURL string
}

// loadConfig reads the configuration from the environment. The S3_* variables
// take precedence over their deprecated MINIO_* predecessors; every deprecated
// variable that was actually used is reported in the returned warnings.
func loadConfig(getenv func(string) string) (config, []string) {
	var warnings []string
	lookup := func(name, deprecated, def string) string {
		if v := getenv(name); v != "" {
			return v
		}
		if v := getenv(deprecated); v != "" {
			warnings = append(warnings, fmt.Sprintf("%s is deprecated, use %s instead", deprecated, name))
			return v
		}
		return def
	}

	cfg := config{
		Endpoint:  lookup("S3_ENDPOINT", "MINIO_ENDPOINT", "localhost:9000"),
		AccessKey: lookup("S3_ACCESS_KEY", "MINIO_ACCESS_KEY", ""),
		SecretKey: lookup("S3_SECRET_KEY", "MINIO_SECRET_KEY", ""),
		UseSSL:    lookup("S3_USE_SSL", "MINIO_USE_SSL", "") == "true",
		Bucket:    lookup("S3_BUCKET", "MINIO_BUCKET", "kubechat-media"),
		PublicURL: getenv("PUBLIC_MEDIA_URL"),
	}
	if cfg.PublicURL == "" {
		cfg.PublicURL = "http://localhost:9000"
	}
	return cfg, warnings
}

// retryPolicy bounds how long the service waits at startup for an object
// store that is not accepting requests yet.
type retryPolicy struct {
	budget       time.Duration // total time to keep retrying
	delay        time.Duration // pause after the first failure, doubled after each next one
	maxDelay     time.Duration // upper bound for a single pause
	checkTimeout time.Duration // upper bound for a single bucket check
	now          func() time.Time
	sleep        func(ctx context.Context, d time.Duration) error
}

func defaultRetryPolicy() retryPolicy {
	return retryPolicy{
		budget:       30 * time.Second,
		delay:        500 * time.Millisecond,
		maxDelay:     5 * time.Second,
		checkTimeout: 5 * time.Second,
		now:          time.Now,
		sleep:        sleepContext,
	}
}

// sleepContext waits for d or until ctx is done, whichever comes first.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ensureBucket makes sure the media bucket exists and is publicly readable.
// The public-read policy is applied on every start, so a bucket created by
// someone else ends up readable too. Failing to apply it is not fatal: the
// service still accepts uploads, only anonymous downloads may be denied.
func ensureBucket(ctx context.Context, store bucketAdmin, retry retryPolicy) error {
	exists, err := waitForBucketCheck(ctx, store, retry)
	if err != nil {
		return fmt.Errorf("check bucket: %w", err)
	}
	if !exists {
		if err := store.CreateBucket(ctx); err != nil {
			return fmt.Errorf("create bucket: %w", err)
		}
	}
	if err := store.SetPublicRead(ctx); err != nil {
		log.Printf("WARNING: failed to apply the public-read bucket policy, uploaded media may not be downloadable: %v", err)
	}
	return nil
}

// waitForBucketCheck reports whether the bucket exists, retrying with an
// exponential backoff until the check succeeds, the retry budget is used up or
// ctx is done.
func waitForBucketCheck(ctx context.Context, store bucketAdmin, retry retryPolicy) (bool, error) {
	start := retry.now()
	delay := retry.delay
	for {
		exists, err := checkBucket(ctx, store, retry.checkTimeout)
		if err == nil {
			return exists, nil
		}
		if ctx.Err() != nil {
			return false, err
		}
		remaining := retry.budget - retry.now().Sub(start)
		if remaining <= 0 {
			return false, err
		}
		pause := min(delay, remaining)
		log.Printf("Object store is not ready, retrying in %s: %v", pause, err)
		if err := retry.sleep(ctx, pause); err != nil {
			return false, err
		}
		delay = min(delay*2, retry.maxDelay)
	}
}

// checkBucket runs a single bucket check that gives up after timeout, so a
// store that accepts connections but never answers cannot stall the startup
// far beyond the retry budget.
func checkBucket(ctx context.Context, store bucketAdmin, timeout time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return store.BucketExists(ctx)
}

type server struct {
	media.UnimplementedMediaServiceServer
	store      objectStore
	bucketName string
	publicURL  string
}

func newServer(store objectStore, cfg config) *server {
	return &server{store: store, bucketName: cfg.Bucket, publicURL: cfg.PublicURL}
}

func (s *server) GetMetadata(ctx context.Context, req *media.GetMetadataRequest) (*media.MediaMetadata, error) {
	objInfo, err := s.store.Stat(ctx, req.MediaId)
	if err != nil {
		return nil, err
	}

	return &media.MediaMetadata{
		MediaId:      req.MediaId,
		OriginalName: objInfo.Metadata[metaOriginalName],
		MimeType:     objInfo.ContentType,
		Size:         objInfo.Size,
		Url:          fmt.Sprintf("%s/%s/%s", s.publicURL, s.bucketName, req.MediaId),
		UploadedAt:   timestamppb.New(objInfo.LastModified),
	}, nil
}

const maxUploadSize = 10 << 20 // 10MB

func (s *server) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// ParseMultipartForm's argument only bounds memory use (the rest spills to
	// disk), so the request body itself has to be capped.
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadSize)
	if err := r.ParseMultipartForm(maxUploadSize); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "File too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Invalid multipart form", http.StatusBadRequest)
		return
	}

	file, handler, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "Failed to get file", http.StatusBadRequest)
		return
	}
	defer file.Close()

	mediaID := uuid.New().String() + filepath.Ext(handler.Filename)

	err = s.store.Put(r.Context(), mediaID, file, handler.Size, handler.Header.Get("Content-Type"),
		map[string]string{metaOriginalName: handler.Filename})
	if err != nil {
		log.Printf("Failed to upload to object store: %v", err)
		http.Error(w, "Upload failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"media_id": mediaID,
		"url":      fmt.Sprintf("%s/%s/%s", s.publicURL, s.bucketName, mediaID),
	})
}

func newHTTPHandler(s *server) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/upload", s.handleUpload)
	return mux
}

func newGRPCServer(s *server) *grpc.Server {
	srv := grpc.NewServer()
	media.RegisterMediaServiceServer(srv, s)
	return srv
}

// setupServer builds the media server from the environment: it reports the
// deprecated variables in use, connects to the object store and prepares the
// bucket.
func setupServer(ctx context.Context, getenv func(string) string, retry retryPolicy) (*server, error) {
	cfg, warnings := loadConfig(getenv)
	for _, warning := range warnings {
		log.Printf("WARNING: %s", warning)
	}

	store, err := newS3Store(cfg)
	if err != nil {
		return nil, fmt.Errorf("initialize object store client: %w", err)
	}

	if err := ensureBucket(ctx, store, retry); err != nil {
		return nil, fmt.Errorf("prepare bucket %q in object store %s: %w", cfg.Bucket, cfg.Endpoint, err)
	}

	return newServer(store, cfg), nil
}

func main() {
	mediaServer, err := setupServer(context.Background(), os.Getenv, defaultRetryPolicy())
	if err != nil {
		// The error starts with the step that failed, e.g. "prepare bucket".
		log.Fatalf("Failed to %v", err)
	}

	// HTTP Server for Uploads
	go func() {
		// Served through the default mux, as it always was, so whatever
		// dependencies register there stays reachable on this port.
		http.Handle("/upload", newHTTPHandler(mediaServer))
		log.Println("Media HTTP server listening on :8081")
		_ = http.ListenAndServe(":8081", nil)
	}()

	// gRPC Server for Metadata
	lis, err := net.Listen("tcp", ":50055")
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	s := newGRPCServer(mediaServer)

	log.Println("Media gRPC service listening on :50055")
	if err := s.Serve(lis); err != nil {
		log.Fatalf("Failed to serve: %v", err)
	}
}
