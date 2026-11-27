package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ctx42/testing/pkg/assert"
	"github.com/ctx42/testing/pkg/check"
	"github.com/ctx42/testing/pkg/mock"
	"github.com/ctx42/testing/pkg/must"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	media "kubechat/proto/media"
)

// mediaIDPattern matches the object key generated for an upload: a UUID
// followed by the extension given in the first capture group.
const mediaIDPattern = `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}%s$`

type ctxKey struct{}

type putCall struct {
	ctx         context.Context
	key         string
	body        []byte
	size        int64
	contentType string
	metadata    map[string]string
}

// fakeStore is a recording objectStore.
type fakeStore struct {
	puts     []putCall
	putErr   error
	stat     objectInfo
	statErr  error
	statKeys []string
}

func (f *fakeStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string, metadata map[string]string) error {
	body, _ := io.ReadAll(r)
	f.puts = append(f.puts, putCall{ctx, key, body, size, contentType, metadata})
	return f.putErr
}

func (f *fakeStore) Stat(_ context.Context, key string) (objectInfo, error) {
	f.statKeys = append(f.statKeys, key)
	return f.stat, f.statErr
}

type bucketAdminMock struct{ *mock.Mock }

var _ bucketAdmin = (*bucketAdminMock)(nil)

func newBucketAdminMock(t *testing.T) *bucketAdminMock {
	t.Helper()
	return &bucketAdminMock{mock.NewMock(t)}
}

func (m *bucketAdminMock) BucketExists(ctx context.Context) (bool, error) {
	rets := m.Called(ctx)
	return rets.Bool(0), rets.Error(1)
}

func (m *bucketAdminMock) CreateBucket(ctx context.Context) error {
	return m.Called(ctx).Error(0)
}

func (m *bucketAdminMock) SetPublicRead(ctx context.Context) error {
	return m.Called(ctx).Error(0)
}

// fakeClock is a manually advanced clock: sleeping moves it forward instantly.
type fakeClock struct {
	now      time.Time
	sleeps   []time.Duration
	sleepErr error
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return c.sleepErr
}

// retryPolicy returns the production retry policy running on the fake clock.
func (c *fakeClock) retryPolicy() retryPolicy {
	retry := defaultRetryPolicy()
	retry.now = c.Now
	retry.sleep = c.Sleep
	return retry
}

// captureLog redirects the standard logger to the returned buffer for the
// duration of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	out, flags := log.Writer(), log.Flags()
	log.SetOutput(buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	return buf
}

// safetyNet returns a context that ends long after the timeouts used in the
// tests, so a check that is never given up fails its test instead of hanging
// it.
func safetyNet(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func newTestServer(store objectStore) *server {
	return newServer(store, config{Bucket: "media", PublicURL: "http://cdn.test"})
}

const testBoundary = "kubechat-test-boundary"

// multipartParts builds a multipart body out of parts given as alternating
// header and content pairs.
func multipartParts(t *testing.T, parts ...any) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	must.Nil(w.SetBoundary(testBoundary))
	for i := 0; i < len(parts); i += 2 {
		part := must.Value(w.CreatePart(parts[i].(textproto.MIMEHeader)))
		must.Value(part.Write(parts[i+1].([]byte)))
	}
	must.Nil(w.Close())
	return &buf, w.FormDataContentType()
}

// fileHeader returns the header of a multipart file part. An empty content
// type leaves the Content-Type header out.
func fileHeader(field, filename, contentType string) textproto.MIMEHeader {
	h := textproto.MIMEHeader{}
	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace
	h.Set("Content-Disposition", `form-data; name="`+field+`"; filename="`+escape(filename)+`"`)
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	return h
}

func multipartBody(t *testing.T, field, filename, contentType string, content []byte) (*bytes.Buffer, string) {
	t.Helper()
	return multipartParts(t, fileHeader(field, filename, contentType), content)
}

// upload sends a multipart upload straight to the upload handler.
func upload(s *server, method string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/upload", body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	s.handleUpload(rec, req)
	return rec
}

type uploadResponse struct {
	MediaID string `json:"media_id"`
	URL     string `json:"url"`
}

type fakeS3Object struct {
	body        []byte
	contentType string
	meta        http.Header
}

type fakeS3State struct {
	buckets  map[string]bool
	policies map[string]string
	objects  map[string]fakeS3Object
}

// fakeS3AccessKey is the only access key the fake S3 server knows.
const fakeS3AccessKey = "access"

// mediaPolicy is the bucket policy expected on the "media" bucket.
const mediaPolicy = `{
	"Version": "2012-10-17",
	"Statement": [{
		"Effect": "Allow",
		"Principal": {"AWS": ["*"]},
		"Action": ["s3:GetObject"],
		"Resource": ["arn:aws:s3:::media/*"]
	}]
}`

// fakeS3 speaks just enough of the S3 REST protocol (path-style) for the
// calls made by s3Store. Requests have to be signed with fakeS3AccessKey,
// except for downloads from a bucket that has a policy.
type fakeS3 struct {
	mx       sync.Mutex
	modTime  time.Time
	buckets  map[string]bool
	policies map[string]string
	objects  map[string]fakeS3Object
	deny     map[string]bool // operations answered with 403 AccessDenied
}

// newFakeS3 starts a fake S3 server holding an empty "media" bucket. The
// setup functions adjust its state before it starts serving.
func newFakeS3(t *testing.T, setup ...func(*fakeS3)) (*fakeS3, *httptest.Server) {
	t.Helper()
	fake := &fakeS3{
		modTime:  time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC),
		buckets:  map[string]bool{"media": true},
		policies: map[string]string{},
		objects:  map[string]fakeS3Object{},
		deny:     map[string]bool{},
	}
	for _, fn := range setup {
		fn(fake)
	}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return fake, srv
}

func withoutBucket(f *fakeS3) { delete(f.buckets, "media") }

func withDenied(ops ...string) func(*fakeS3) {
	return func(f *fakeS3) {
		for _, op := range ops {
			f.deny[op] = true
		}
	}
}

func withObject(name string, obj fakeS3Object) func(*fakeS3) {
	return func(f *fakeS3) { f.objects[name] = obj }
}

// state returns a snapshot of what the server currently stores.
func (f *fakeS3) state() fakeS3State {
	f.mx.Lock()
	defer f.mx.Unlock()
	return fakeS3State{
		buckets:  maps.Clone(f.buckets),
		policies: maps.Clone(f.policies),
		objects:  maps.Clone(f.objects),
	}
}

func (f *fakeS3) fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mx.Lock()
	defer f.mx.Unlock()

	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	query := r.URL.Query()

	var op string
	switch {
	case key == "" && query.Has("location"):
		op = "GetBucketLocation"
	case key == "" && query.Has("policy") && r.Method == http.MethodPut:
		op = "PutBucketPolicy"
	case key == "" && r.Method == http.MethodHead:
		op = "HeadBucket"
	case key == "" && r.Method == http.MethodPut:
		op = "CreateBucket"
	case key != "" && r.Method == http.MethodPut:
		op = "PutObject"
	case key != "" && (r.Method == http.MethodHead || r.Method == http.MethodGet):
		op = "GetObject"
	default:
		f.fail(w, http.StatusNotImplemented, "NotImplemented")
		return
	}
	signed := strings.Contains(r.Header.Get("Authorization"), "Credential="+fakeS3AccessKey+"/")
	public := op == "GetObject" && f.policies[bucket] != ""
	if f.deny[op] || !signed && !public {
		f.fail(w, http.StatusForbidden, "AccessDenied")
		return
	}
	if op == "CreateBucket" {
		if f.buckets[bucket] {
			f.fail(w, http.StatusConflict, "BucketAlreadyOwnedByYou")
			return
		}
		f.buckets[bucket] = true
		return
	}
	if !f.buckets[bucket] {
		f.fail(w, http.StatusNotFound, "NoSuchBucket")
		return
	}

	switch op {
	case "GetBucketLocation":
		fmt.Fprint(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></LocationConstraint>`)

	case "PutBucketPolicy":
		body, _ := io.ReadAll(r.Body)
		f.policies[bucket] = string(body)
		w.WriteHeader(http.StatusNoContent)

	case "PutObject":
		body, err := readS3Payload(r)
		if err != nil {
			f.fail(w, http.StatusBadRequest, "IncompleteBody")
			return
		}
		obj := fakeS3Object{body: body, contentType: r.Header.Get("Content-Type"), meta: http.Header{}}
		for name, values := range r.Header {
			if strings.HasPrefix(name, "X-Amz-Meta-") {
				obj.meta[name] = values
			}
		}
		f.objects[bucket+"/"+key] = obj
		w.Header().Set("ETag", `"fake-etag"`)

	case "GetObject":
		obj, ok := f.objects[bucket+"/"+key]
		if !ok {
			f.fail(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		for name, values := range obj.meta {
			w.Header()[name] = values
		}
		w.Header().Set("Content-Type", obj.contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.body)))
		w.Header().Set("Last-Modified", f.modTime.Format(http.TimeFormat))
		w.Header().Set("ETag", `"fake-etag"`)
		if r.Method == http.MethodGet {
			w.Write(obj.body)
		}
	}
}

// readS3Payload returns the object bytes of a PutObject request, decoding the
// aws-chunked framing used by signed streaming uploads.
func readS3Payload(r *http.Request) ([]byte, error) {
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return io.ReadAll(r.Body)
	}
	var payload []byte
	br := bufio.NewReader(r.Body)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		sizeHex, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		size, err := strconv.ParseInt(sizeHex, 16, 64)
		if err != nil {
			return nil, err
		}
		if size == 0 {
			return payload, nil
		}
		chunk := make([]byte, size)
		if _, err := io.ReadFull(br, chunk); err != nil {
			return nil, err
		}
		payload = append(payload, chunk...)
		if _, err := br.Discard(len("\r\n")); err != nil {
			return nil, err
		}
	}
}

// newTestS3Store returns an s3Store for the "media" bucket of a fake S3
// server.
func newTestS3Store(t *testing.T, setup ...func(*fakeS3)) (*s3Store, *fakeS3, *httptest.Server) {
	t.Helper()
	fake, srv := newFakeS3(t, setup...)
	store := must.Value(newS3Store(config{
		Endpoint:  strings.TrimPrefix(srv.URL, "http://"),
		AccessKey: fakeS3AccessKey,
		SecretKey: "secret",
		Bucket:    "media",
	}))
	return store, fake, srv
}

// dialGRPC serves s over an in-memory connection and returns a client for it.
func dialGRPC(t *testing.T, s *server) media.MediaServiceClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := newGRPCServer(s)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	conn := must.Value(grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	))
	t.Cleanup(func() { conn.Close() })
	return media.NewMediaServiceClient(conn)
}

func Test_loadConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		// --- When ---
		cfg, warnings := loadConfig(func(string) string { return "" })

		// --- Then ---
		want := config{
			Endpoint:  "localhost:9000",
			Bucket:    "kubechat-media",
			PublicURL: "http://localhost:9000",
		}
		assert.Equal(t, want, cfg)
		assert.Empty(t, warnings)
	})

	t.Run("reads only the documented variables", func(t *testing.T) {
		// --- Given ---
		var asked []string
		getenv := func(name string) string {
			asked = append(asked, name)
			return ""
		}

		// --- When ---
		loadConfig(getenv)

		// --- Then ---
		want := []string{
			"S3_ENDPOINT", "MINIO_ENDPOINT",
			"S3_ACCESS_KEY", "MINIO_ACCESS_KEY",
			"S3_SECRET_KEY", "MINIO_SECRET_KEY",
			"S3_USE_SSL", "MINIO_USE_SSL",
			"S3_BUCKET", "MINIO_BUCKET",
			"PUBLIC_MEDIA_URL",
		}
		assert.Equal(t, want, asked)
	})

	t.Run("deprecated variables are not read when the new ones are set", func(t *testing.T) {
		// --- Given ---
		var asked []string
		getenv := func(name string) string {
			asked = append(asked, name)
			return "true"
		}

		// --- When ---
		loadConfig(getenv)

		// --- Then ---
		assert.Len(t, 6, asked)
		for _, name := range asked {
			assert.NotContain(t, "MINIO_", name)
		}
	})
}

func Test_loadConfig_tabular(t *testing.T) {
	tt := []struct {
		testN string

		env          map[string]string
		wantCfg      config
		wantWarnings []string
	}{
		{
			testN: "all S3 variables",
			env: map[string]string{
				"S3_ENDPOINT":      "rustfs:9000",
				"S3_ACCESS_KEY":    "key",
				"S3_SECRET_KEY":    "secret",
				"S3_USE_SSL":       "true",
				"S3_BUCKET":        "bucket",
				"PUBLIC_MEDIA_URL": "https://cdn.example.com",
			},
			wantCfg: config{
				Endpoint:  "rustfs:9000",
				AccessKey: "key",
				SecretKey: "secret",
				UseSSL:    true,
				Bucket:    "bucket",
				PublicURL: "https://cdn.example.com",
			},
		},
		{
			testN: "all deprecated variables",
			env: map[string]string{
				"MINIO_ENDPOINT":   "minio:9000",
				"MINIO_ACCESS_KEY": "old-key",
				"MINIO_SECRET_KEY": "old-secret",
				"MINIO_USE_SSL":    "true",
				"MINIO_BUCKET":     "old-bucket",
			},
			wantCfg: config{
				Endpoint:  "minio:9000",
				AccessKey: "old-key",
				SecretKey: "old-secret",
				UseSSL:    true,
				Bucket:    "old-bucket",
				PublicURL: "http://localhost:9000",
			},
			wantWarnings: []string{
				"MINIO_ENDPOINT is deprecated, use S3_ENDPOINT instead",
				"MINIO_ACCESS_KEY is deprecated, use S3_ACCESS_KEY instead",
				"MINIO_SECRET_KEY is deprecated, use S3_SECRET_KEY instead",
				"MINIO_USE_SSL is deprecated, use S3_USE_SSL instead",
				"MINIO_BUCKET is deprecated, use S3_BUCKET instead",
			},
		},
		{
			testN: "S3 variables win over deprecated ones",
			env: map[string]string{
				"S3_ENDPOINT":      "rustfs:9000",
				"MINIO_ENDPOINT":   "minio:9000",
				"S3_ACCESS_KEY":    "key",
				"MINIO_ACCESS_KEY": "old-key",
				"S3_SECRET_KEY":    "secret",
				"MINIO_SECRET_KEY": "old-secret",
				"S3_USE_SSL":       "false",
				"MINIO_USE_SSL":    "true",
				"S3_BUCKET":        "bucket",
				"MINIO_BUCKET":     "old-bucket",
			},
			wantCfg: config{
				Endpoint:  "rustfs:9000",
				AccessKey: "key",
				SecretKey: "secret",
				UseSSL:    false,
				Bucket:    "bucket",
				PublicURL: "http://localhost:9000",
			},
		},
		{
			testN: "only the deprecated variables in use are reported",
			env: map[string]string{
				"S3_ENDPOINT":      "rustfs:9000",
				"S3_ACCESS_KEY":    "key",
				"MINIO_SECRET_KEY": "old-secret",
				"MINIO_BUCKET":     "old-bucket",
			},
			wantCfg: config{
				Endpoint:  "rustfs:9000",
				AccessKey: "key",
				SecretKey: "old-secret",
				Bucket:    "old-bucket",
				PublicURL: "http://localhost:9000",
			},
			wantWarnings: []string{
				"MINIO_SECRET_KEY is deprecated, use S3_SECRET_KEY instead",
				"MINIO_BUCKET is deprecated, use S3_BUCKET instead",
			},
		},
		{
			testN: "SSL is enabled only by the exact value true",
			env:   map[string]string{"S3_USE_SSL": "TRUE"},
			wantCfg: config{
				Endpoint:  "localhost:9000",
				Bucket:    "kubechat-media",
				PublicURL: "http://localhost:9000",
			},
		},
		{
			testN: "numeric SSL flag is not enabled",
			env:   map[string]string{"S3_USE_SSL": "1"},
			wantCfg: config{
				Endpoint:  "localhost:9000",
				Bucket:    "kubechat-media",
				PublicURL: "http://localhost:9000",
			},
		},
		{
			testN: "deprecated SSL flag set to false",
			env:   map[string]string{"MINIO_USE_SSL": "false"},
			wantCfg: config{
				Endpoint:  "localhost:9000",
				Bucket:    "kubechat-media",
				PublicURL: "http://localhost:9000",
			},
			wantWarnings: []string{
				"MINIO_USE_SSL is deprecated, use S3_USE_SSL instead",
			},
		},
		{
			testN: "public URL only",
			env:   map[string]string{"PUBLIC_MEDIA_URL": "http://media.local:9000"},
			wantCfg: config{
				Endpoint:  "localhost:9000",
				Bucket:    "kubechat-media",
				PublicURL: "http://media.local:9000",
			},
		},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- When ---
			cfg, warnings := loadConfig(func(name string) string { return tc.env[name] })

			// --- Then ---
			assert.Equal(t, tc.wantCfg, cfg)
			assert.Equal(t, tc.wantWarnings, warnings)
		})
	}
}

func Test_publicReadPolicy(t *testing.T) {
	// --- When ---
	have := publicReadPolicy("kubechat-media")

	// --- Then ---
	want := `{
		"Version": "2012-10-17",
		"Statement": [{
			"Effect": "Allow",
			"Principal": {"AWS": ["*"]},
			"Action": ["s3:GetObject"],
			"Resource": ["arn:aws:s3:::kubechat-media/*"]
		}]
	}`
	assert.JSON(t, want, have)
}

func Test_lowerKeys_tabular(t *testing.T) {
	tt := []struct {
		testN string

		have map[string]string
		want map[string]string
	}{
		{"nil", nil, map[string]string{}},
		{"empty", map[string]string{}, map[string]string{}},
		{
			"header casing",
			map[string]string{"Originalname": "cat.png"},
			map[string]string{"originalname": "cat.png"},
		},
		{
			"mixed casing keeps values untouched",
			map[string]string{"UPPER": "Value A", "lower": "value b", "Mixed-Key": "C"},
			map[string]string{"upper": "Value A", "lower": "value b", "mixed-key": "C"},
		},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- When ---
			have := lowerKeys(tc.have)

			// --- Then ---
			assert.Equal(t, tc.want, have)
		})
	}
}

func Test_lowerKeys(t *testing.T) {
	t.Run("does not modify the argument", func(t *testing.T) {
		// --- Given ---
		m := map[string]string{"Originalname": "cat.png"}

		// --- When ---
		lowerKeys(m)

		// --- Then ---
		assert.Equal(t, map[string]string{"Originalname": "cat.png"}, m)
	})
}

func Test_defaultRetryPolicy(t *testing.T) {
	// --- When ---
	retry := defaultRetryPolicy()

	// --- Then ---
	assert.Equal(t, 30*time.Second, retry.budget)
	assert.Equal(t, 500*time.Millisecond, retry.delay)
	assert.Equal(t, 5*time.Second, retry.maxDelay)
	assert.Equal(t, 5*time.Second, retry.checkTimeout)
	assert.NotNil(t, retry.now)
	assert.NotNil(t, retry.sleep)
	assert.Recent(t, retry.now())

	// The sleep really waits and can be interrupted.
	start := time.Now()
	assert.NoError(t, retry.sleep(t.Context(), 20*time.Millisecond))
	assert.GreaterOrEqual(t, 20*time.Millisecond, time.Since(start))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, context.Canceled, retry.sleep(ctx, time.Hour))
}

func Test_sleepContext(t *testing.T) {
	t.Run("returns after the duration", func(t *testing.T) {
		// --- Given ---
		start := time.Now()

		// --- When ---
		err := sleepContext(t.Context(), 20*time.Millisecond)

		// --- Then ---
		assert.NoError(t, err)
		assert.GreaterOrEqual(t, 20*time.Millisecond, time.Since(start))
	})

	t.Run("returns early when the context is done", func(t *testing.T) {
		// --- Given ---
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		// --- When ---
		err := sleepContext(ctx, time.Hour)

		// --- Then ---
		assert.ErrorIs(t, context.Canceled, err)
	})

	t.Run("returns early when the deadline passes", func(t *testing.T) {
		// --- Given ---
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()

		// --- When ---
		err := sleepContext(ctx, time.Hour)

		// --- Then ---
		assert.ErrorIs(t, context.DeadlineExceeded, err)
	})
}

func Test_ensureBucket(t *testing.T) {
	t.Run("existing bucket gets the policy applied", func(t *testing.T) {
		// --- Given ---
		clock := newFakeClock()
		mck := newBucketAdminMock(t)
		exists := mck.On("BucketExists", mock.AnyCtx).Return(true, nil).Once()
		mck.On("SetPublicRead", mock.AnyCtx).Return(nil).Once().Requires(exists)

		// --- When ---
		err := ensureBucket(t.Context(), mck, clock.retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
		assert.Empty(t, clock.sleeps)
		mck.AssertCallCount("CreateBucket", 0)
	})

	t.Run("missing bucket is created and gets the policy applied", func(t *testing.T) {
		// --- Given ---
		clock := newFakeClock()
		mck := newBucketAdminMock(t)
		exists := mck.On("BucketExists", mock.AnyCtx).Return(false, nil).Once()
		create := mck.On("CreateBucket", mock.AnyCtx).Return(nil).Once().Requires(exists)
		mck.On("SetPublicRead", mock.AnyCtx).Return(nil).Once().Requires(create)

		// --- When ---
		err := ensureBucket(t.Context(), mck, clock.retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
		assert.Empty(t, clock.sleeps)
	})

	t.Run("passes the context to the store", func(t *testing.T) {
		// --- Given ---
		ctx := context.WithValue(t.Context(), ctxKey{}, "bootstrap")
		same := mock.MatchBy(func(have context.Context) bool { return have == ctx })
		// The bucket check runs on a context derived from ctx.
		derived := mock.MatchBy(func(have context.Context) bool {
			return have != ctx && have.Value(ctxKey{}) == "bootstrap"
		})
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", derived).Return(false, nil).Once()
		mck.On("CreateBucket", same).Return(nil).Once()
		mck.On("SetPublicRead", same).Return(nil).Once()

		// --- When ---
		err := ensureBucket(ctx, mck, newFakeClock().retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
	})

	t.Run("error - create fails", func(t *testing.T) {
		// --- Given ---
		errCreate := errors.New("quota exceeded")
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, nil).Once()
		mck.On("CreateBucket", mock.AnyCtx).Return(errCreate).Once()

		// --- When ---
		err := ensureBucket(t.Context(), mck, newFakeClock().retryPolicy())

		// --- Then ---
		assert.ErrorIs(t, errCreate, err)
		assert.ErrorEqual(t, "create bucket: quota exceeded", err)
		mck.AssertCallCount("SetPublicRead", 0)
	})

	t.Run("policy failure on an existing bucket is only a warning", func(t *testing.T) {
		// --- Given ---
		logs := captureLog(t)
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(true, nil).Once()
		mck.On("SetPublicRead", mock.AnyCtx).Return(errors.New("policy rejected")).Once()

		// --- When ---
		err := ensureBucket(t.Context(), mck, newFakeClock().retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
		assert.Contain(t, "WARNING: failed to apply the public-read bucket policy", logs.String())
		assert.Contain(t, "policy rejected", logs.String())
	})

	t.Run("policy failure on a new bucket is only a warning", func(t *testing.T) {
		// --- Given ---
		logs := captureLog(t)
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, nil).Once()
		mck.On("CreateBucket", mock.AnyCtx).Return(nil).Once()
		mck.On("SetPublicRead", mock.AnyCtx).Return(errors.New("policy rejected")).Once()

		// --- When ---
		err := ensureBucket(t.Context(), mck, newFakeClock().retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
		assert.Count(t, 1, "WARNING", logs.String())
		assert.Contain(t, "policy rejected", logs.String())
	})

	t.Run("no warning is logged on success", func(t *testing.T) {
		// --- Given ---
		logs := captureLog(t)
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(true, nil).Once()
		mck.On("SetPublicRead", mock.AnyCtx).Return(nil).Once()

		// --- When ---
		err := ensureBucket(t.Context(), mck, newFakeClock().retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
		assert.Empty(t, logs.String())
	})

	t.Run("retries the bucket check then bootstraps", func(t *testing.T) {
		// --- Given ---
		logs := captureLog(t)
		clock := newFakeClock()
		errDown := errors.New("connection refused")
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, errDown).Times(2)
		mck.On("BucketExists", mock.AnyCtx).Return(false, nil).Once()
		mck.On("CreateBucket", mock.AnyCtx).Return(nil).Once()
		mck.On("SetPublicRead", mock.AnyCtx).Return(nil).Once()

		// --- When ---
		err := ensureBucket(t.Context(), mck, clock.retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, []time.Duration{500 * time.Millisecond, time.Second}, clock.sleeps)
		assert.Count(t, 2, "Object store is not ready", logs.String())
		assert.Contain(t, "retrying in 500ms: connection refused", logs.String())
		assert.NotContain(t, "WARNING", logs.String())
	})

	t.Run("error - retries exhausted", func(t *testing.T) {
		// --- Given ---
		captureLog(t)
		clock := newFakeClock()
		start := clock.now
		errDown := errors.New("connection refused")
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, errDown).Times(10)

		// --- When ---
		err := ensureBucket(t.Context(), mck, clock.retryPolicy())

		// --- Then ---
		assert.ErrorIs(t, errDown, err)
		assert.ErrorEqual(t, "check bucket: connection refused", err)
		assert.Equal(t, 30*time.Second, clock.now.Sub(start))
		mck.AssertCallCount("CreateBucket", 0)
		mck.AssertCallCount("SetPublicRead", 0)
	})

	t.Run("error - context cancelled", func(t *testing.T) {
		// --- Given ---
		captureLog(t)
		clock := newFakeClock()
		clock.sleepErr = context.Canceled
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, errors.New("connection refused")).Once()

		// --- When ---
		err := ensureBucket(t.Context(), mck, clock.retryPolicy())

		// --- Then ---
		assert.ErrorIs(t, context.Canceled, err)
		assert.ErrorEqual(t, "check bucket: context canceled", err)
		mck.AssertCallCount("CreateBucket", 0)
		mck.AssertCallCount("SetPublicRead", 0)
	})
}

func Test_waitForBucketCheck(t *testing.T) {
	errDown := errors.New("connection refused")

	t.Run("first check succeeds", func(t *testing.T) {
		// --- Given ---
		clock := newFakeClock()
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(true, nil).Once()

		// --- When ---
		exists, err := waitForBucketCheck(t.Context(), mck, clock.retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, exists)
		assert.Empty(t, clock.sleeps)
	})

	t.Run("retry then success reports a missing bucket", func(t *testing.T) {
		// --- Given ---
		captureLog(t)
		clock := newFakeClock()
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, errDown).Times(3)
		mck.On("BucketExists", mock.AnyCtx).Return(false, nil).Once()

		// --- When ---
		exists, err := waitForBucketCheck(t.Context(), mck, clock.retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
		assert.False(t, exists)
		want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
		assert.Equal(t, want, clock.sleeps)
	})

	t.Run("retry then success reports an existing bucket", func(t *testing.T) {
		// --- Given ---
		captureLog(t)
		clock := newFakeClock()
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, errDown).Once()
		mck.On("BucketExists", mock.AnyCtx).Return(true, nil).Once()

		// --- When ---
		exists, err := waitForBucketCheck(t.Context(), mck, clock.retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, exists)
		assert.Equal(t, []time.Duration{500 * time.Millisecond}, clock.sleeps)
	})

	t.Run("error - backoff is capped and bounded by the budget", func(t *testing.T) {
		// --- Given ---
		logs := captureLog(t)
		clock := newFakeClock()
		start := clock.now
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, errDown).Times(10)

		// --- When ---
		exists, err := waitForBucketCheck(t.Context(), mck, clock.retryPolicy())

		// --- Then ---
		assert.ErrorIs(t, errDown, err)
		assert.False(t, exists)
		want := []time.Duration{
			500 * time.Millisecond,
			time.Second,
			2 * time.Second,
			4 * time.Second,
			5 * time.Second,
			5 * time.Second,
			5 * time.Second,
			5 * time.Second,
			2500 * time.Millisecond, // What is left of the 30s budget.
		}
		assert.Equal(t, want, clock.sleeps)
		assert.Equal(t, 30*time.Second, clock.now.Sub(start))
		assert.Count(t, 9, "Object store is not ready", logs.String())
	})

	t.Run("error - slow checks use up the budget", func(t *testing.T) {
		// --- Given ---
		captureLog(t)
		clock := newFakeClock()
		slow := func(mock.Arguments) { clock.now = clock.now.Add(20 * time.Second) }
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, errDown).Alter(slow).Times(2)

		// --- When ---
		_, err := waitForBucketCheck(t.Context(), mck, clock.retryPolicy())

		// --- Then ---
		assert.ErrorIs(t, errDown, err)
		assert.Equal(t, []time.Duration{500 * time.Millisecond}, clock.sleeps)
	})

	t.Run("error - context cancelled during a check", func(t *testing.T) {
		// --- Given ---
		logs := captureLog(t)
		clock := newFakeClock()
		ctx, cancel := context.WithCancel(t.Context())
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).
			Return(false, context.Canceled).
			Alter(func(mock.Arguments) { cancel() }).
			Once()

		// --- When ---
		exists, err := waitForBucketCheck(ctx, mck, clock.retryPolicy())

		// --- Then ---
		assert.ErrorIs(t, context.Canceled, err)
		assert.False(t, exists)
		assert.Empty(t, clock.sleeps)
		assert.Empty(t, logs.String())
	})

	t.Run("error - context cancelled while waiting", func(t *testing.T) {
		// --- Given ---
		captureLog(t)
		ctx, cancel := context.WithCancel(t.Context())
		retry := defaultRetryPolicy()
		retry.sleep = func(ctx context.Context, _ time.Duration) error {
			cancel()
			return sleepContext(ctx, time.Hour)
		}
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, errDown).Once()

		// --- When ---
		exists, err := waitForBucketCheck(ctx, mck, retry)

		// --- Then ---
		assert.ErrorIs(t, context.Canceled, err)
		assert.False(t, exists)
	})

	t.Run("error - cancelled sleep stops the retries", func(t *testing.T) {
		// --- Given ---
		captureLog(t)
		clock := newFakeClock()
		clock.sleepErr = context.DeadlineExceeded
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, errDown).Once()

		// --- When ---
		exists, err := waitForBucketCheck(t.Context(), mck, clock.retryPolicy())

		// --- Then ---
		assert.ErrorIs(t, context.DeadlineExceeded, err)
		assert.False(t, exists)
		assert.Equal(t, []time.Duration{500 * time.Millisecond}, clock.sleeps)
	})
}

func Test_waitForBucketCheck_hungStore(t *testing.T) {
	// hang blocks the bucket check until its context is done.
	hang := func(args mock.Arguments) { <-args.Get(0).(context.Context).Done() }

	t.Run("a hung check is given up and retried", func(t *testing.T) {
		// --- Given ---
		logs := captureLog(t)
		ctx := safetyNet(t)
		clock := newFakeClock()
		retry := clock.retryPolicy()
		retry.checkTimeout = 10 * time.Millisecond
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, context.DeadlineExceeded).Alter(hang).Once()
		mck.On("BucketExists", mock.AnyCtx).Return(true, nil).Once()

		// --- When ---
		exists, err := waitForBucketCheck(ctx, mck, retry)

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, exists)
		assert.Equal(t, []time.Duration{500 * time.Millisecond}, clock.sleeps)
		assert.Count(t, 1, "Object store is not ready", logs.String())
	})

	t.Run("error - every check hangs", func(t *testing.T) {
		// --- Given ---
		captureLog(t)
		ctx := safetyNet(t)
		clock := newFakeClock()
		retry := clock.retryPolicy()
		retry.checkTimeout = time.Millisecond
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, context.DeadlineExceeded).Alter(hang).Times(10)

		// --- When ---
		exists, err := waitForBucketCheck(ctx, mck, retry)

		// --- Then ---
		assert.ErrorIs(t, context.DeadlineExceeded, err)
		assert.False(t, exists)
		assert.Len(t, 9, clock.sleeps)
		assert.NoError(t, ctx.Err(), "the checks must time out on their own")
	})
}

func Test_checkBucket(t *testing.T) {
	t.Run("runs the check on a context limited by the timeout", func(t *testing.T) {
		// --- Given ---
		ctx := context.WithValue(t.Context(), ctxKey{}, "bootstrap")
		var have context.Context
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).
			Return(true, nil).
			Alter(func(args mock.Arguments) { have = args.Get(0).(context.Context) }).
			Once()

		// --- When ---
		exists, err := checkBucket(ctx, mck, time.Minute)

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, exists)
		assert.NotNil(t, have)
		assert.Equal(t, "bootstrap", have.Value(ctxKey{}))
		deadline, ok := have.Deadline()
		assert.True(t, ok)
		assert.Within(t, time.Now().Add(time.Minute), "10s", deadline)
		assert.ErrorIs(t, context.Canceled, have.Err(), "the check context must be released")
	})

	t.Run("missing bucket", func(t *testing.T) {
		// --- Given ---
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, nil).Once()

		// --- When ---
		exists, err := checkBucket(t.Context(), mck, time.Minute)

		// --- Then ---
		assert.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("error - store failure", func(t *testing.T) {
		// --- Given ---
		errDown := errors.New("connection refused")
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).Return(false, errDown).Once()

		// --- When ---
		exists, err := checkBucket(t.Context(), mck, time.Minute)

		// --- Then ---
		assert.ErrorIs(t, errDown, err)
		assert.False(t, exists)
	})

	t.Run("error - check outlasts the timeout", func(t *testing.T) {
		// --- Given ---
		ctx := safetyNet(t)
		var have error
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).
			Return(false, context.DeadlineExceeded).
			Alter(func(args mock.Arguments) {
				checkCtx := args.Get(0).(context.Context)
				<-checkCtx.Done()
				have = checkCtx.Err()
			}).
			Once()

		// --- When ---
		exists, err := checkBucket(ctx, mck, 10*time.Millisecond)

		// --- Then ---
		assert.ErrorIs(t, context.DeadlineExceeded, err)
		assert.False(t, exists)
		assert.ErrorIs(t, context.DeadlineExceeded, have)
		assert.NoError(t, ctx.Err(), "the check must time out on its own")
	})

	t.Run("error - parent context cancelled", func(t *testing.T) {
		// --- Given ---
		ctx, cancel := context.WithCancel(t.Context())
		var have error
		mck := newBucketAdminMock(t)
		mck.On("BucketExists", mock.AnyCtx).
			Return(false, context.Canceled).
			Alter(func(args mock.Arguments) {
				cancel()
				checkCtx := args.Get(0).(context.Context)
				<-checkCtx.Done()
				have = checkCtx.Err()
			}).
			Once()

		// --- When ---
		exists, err := checkBucket(ctx, mck, time.Hour)

		// --- Then ---
		assert.ErrorIs(t, context.Canceled, err)
		assert.False(t, exists)
		assert.ErrorIs(t, context.Canceled, have)
	})
}

func Test_newS3Store(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		// --- Given ---
		cfg := config{Endpoint: "localhost:9000", AccessKey: "key", SecretKey: "secret", Bucket: "media"}

		// --- When ---
		store, err := newS3Store(cfg)

		// --- Then ---
		assert.NoError(t, err)
		assert.NotNil(t, store)
		assert.NotNil(t, store.client)
		assert.Equal(t, "media", store.bucket)
		assert.Equal(t, "http://localhost:9000", store.client.EndpointURL().String())
	})

	t.Run("SSL endpoint", func(t *testing.T) {
		// --- Given ---
		cfg := config{Endpoint: "s3.example.com", UseSSL: true, Bucket: "media"}

		// --- When ---
		store, err := newS3Store(cfg)

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "https://s3.example.com", store.client.EndpointURL().String())
	})

	t.Run("signs requests with the access key", func(t *testing.T) {
		// --- Given ---
		_, srv := newFakeS3(t)
		cfg := config{
			Endpoint:  strings.TrimPrefix(srv.URL, "http://"),
			AccessKey: fakeS3AccessKey,
			SecretKey: "secret",
			Bucket:    "media",
		}
		store := must.Value(newS3Store(cfg))

		// --- When ---
		exists, err := store.BucketExists(t.Context())

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("error - requests signed with an unknown access key", func(t *testing.T) {
		// --- Given ---
		_, srv := newFakeS3(t)
		cfg := config{
			Endpoint:  strings.TrimPrefix(srv.URL, "http://"),
			AccessKey: "intruder",
			SecretKey: "secret",
			Bucket:    "media",
		}
		store := must.Value(newS3Store(cfg))

		// --- When ---
		exists, err := store.BucketExists(t.Context())

		// --- Then ---
		assert.Error(t, err)
		assert.False(t, exists)
	})

	t.Run("error - invalid endpoint", func(t *testing.T) {
		// --- Given ---
		cfg := config{Endpoint: "http://localhost:9000/path", Bucket: "media"}

		// --- When ---
		store, err := newS3Store(cfg)

		// --- Then ---
		assert.Error(t, err)
		assert.Nil(t, store)
	})

	t.Run("error - invalid bucket name", func(t *testing.T) {
		// --- Given ---
		cfg := config{Endpoint: "localhost:9000", Bucket: "ab"}

		// --- When ---
		store, err := newS3Store(cfg)

		// --- Then ---
		assert.ErrorContain(t, `bucket name "ab": `, err)
		assert.Nil(t, store)
	})
}

func Test_s3Store_BucketExists(t *testing.T) {
	t.Run("existing bucket", func(t *testing.T) {
		// --- Given ---
		store, _, _ := newTestS3Store(t)

		// --- When ---
		exists, err := store.BucketExists(t.Context())

		// --- Then ---
		assert.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("missing bucket", func(t *testing.T) {
		// --- Given ---
		store, _, _ := newTestS3Store(t, withoutBucket)

		// --- When ---
		exists, err := store.BucketExists(t.Context())

		// --- Then ---
		assert.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("error - access denied", func(t *testing.T) {
		// --- Given ---
		store, _, _ := newTestS3Store(t, withDenied("GetBucketLocation", "HeadBucket"))

		// --- When ---
		exists, err := store.BucketExists(t.Context())

		// --- Then ---
		assert.Error(t, err)
		assert.False(t, exists)
	})

	t.Run("error - cancelled context", func(t *testing.T) {
		// --- Given ---
		store, _, _ := newTestS3Store(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		// --- When ---
		exists, err := store.BucketExists(ctx)

		// --- Then ---
		assert.ErrorIs(t, context.Canceled, err)
		assert.False(t, exists)
	})
}

func Test_s3Store_CreateBucket(t *testing.T) {
	t.Run("creates the configured bucket", func(t *testing.T) {
		// --- Given ---
		store, fake, _ := newTestS3Store(t, withoutBucket)

		// --- When ---
		err := store.CreateBucket(t.Context())

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, map[string]bool{"media": true}, fake.state().buckets)
	})

	t.Run("bucket created concurrently is not an error", func(t *testing.T) {
		// --- Given ---
		store, _, _ := newTestS3Store(t)

		// --- When ---
		err := store.CreateBucket(t.Context())

		// --- Then ---
		assert.NoError(t, err)
	})

	t.Run("error - access denied", func(t *testing.T) {
		// --- Given ---
		store, fake, _ := newTestS3Store(t, withoutBucket, withDenied("CreateBucket"))

		// --- When ---
		err := store.CreateBucket(t.Context())

		// --- Then ---
		assert.Error(t, err)
		assert.Empty(t, fake.state().buckets)
	})
}

func Test_s3Store_SetPublicRead(t *testing.T) {
	t.Run("applies the public-read policy", func(t *testing.T) {
		// --- Given ---
		store, fake, _ := newTestS3Store(t)

		// --- When ---
		err := store.SetPublicRead(t.Context())

		// --- Then ---
		assert.NoError(t, err)
		policy, _ := assert.HasKey(t, "media", fake.state().policies)
		assert.JSON(t, mediaPolicy, policy)
	})

	t.Run("is idempotent", func(t *testing.T) {
		// --- Given ---
		store, fake, _ := newTestS3Store(t)
		must.Nil(store.SetPublicRead(t.Context()))

		// --- When ---
		err := store.SetPublicRead(t.Context())

		// --- Then ---
		assert.NoError(t, err)
		assert.Len(t, 1, fake.state().policies)
	})

	t.Run("error - access denied", func(t *testing.T) {
		// --- Given ---
		store, fake, _ := newTestS3Store(t, withDenied("PutBucketPolicy"))

		// --- When ---
		err := store.SetPublicRead(t.Context())

		// --- Then ---
		assert.ErrorContain(t, "AccessDenied", err)
		assert.Empty(t, fake.state().policies)
	})

	t.Run("error - missing bucket", func(t *testing.T) {
		// --- Given ---
		store, _, _ := newTestS3Store(t, withoutBucket)

		// --- When ---
		err := store.SetPublicRead(t.Context())

		// --- Then ---
		assert.ErrorContain(t, "NoSuchBucket", err)
	})
}

func Test_s3Store_Put(t *testing.T) {
	t.Run("stores the object in the configured bucket", func(t *testing.T) {
		// --- Given ---
		store, fake, _ := newTestS3Store(t)
		meta := map[string]string{metaOriginalName: "cat.png"}

		// --- When ---
		err := store.Put(t.Context(), "abc.png", strings.NewReader("PNGDATA"), 7, "image/png", meta)

		// --- Then ---
		assert.NoError(t, err)
		objects := fake.state().objects
		assert.Len(t, 1, objects)
		obj, _ := assert.HasKey(t, "media/abc.png", objects)
		assert.Equal(t, "PNGDATA", string(obj.body))
		assert.Equal(t, "image/png", obj.contentType)
		assert.Equal(t, http.Header{"X-Amz-Meta-Originalname": {"cat.png"}}, obj.meta)
	})

	t.Run("empty object without metadata", func(t *testing.T) {
		// --- Given ---
		store, fake, _ := newTestS3Store(t)

		// --- When ---
		err := store.Put(t.Context(), "empty", strings.NewReader(""), 0, "text/plain", nil)

		// --- Then ---
		assert.NoError(t, err)
		obj, _ := assert.HasKey(t, "media/empty", fake.state().objects)
		assert.Empty(t, obj.body)
		assert.Equal(t, "text/plain", obj.contentType)
		assert.Empty(t, obj.meta)
	})

	t.Run("missing content type defaults to a binary stream", func(t *testing.T) {
		// --- Given ---
		store, fake, _ := newTestS3Store(t)

		// --- When ---
		err := store.Put(t.Context(), "blob", strings.NewReader("x"), 1, "", nil)

		// --- Then ---
		assert.NoError(t, err)
		obj, _ := assert.HasKey(t, "media/blob", fake.state().objects)
		assert.Equal(t, "application/octet-stream", obj.contentType)
	})

	t.Run("error - access denied", func(t *testing.T) {
		// --- Given ---
		store, fake, _ := newTestS3Store(t, withDenied("PutObject"))

		// --- When ---
		err := store.Put(t.Context(), "abc.png", strings.NewReader("PNGDATA"), 7, "image/png", nil)

		// --- Then ---
		assert.ErrorContain(t, "AccessDenied", err)
		assert.Empty(t, fake.state().objects)
	})

	t.Run("error - missing bucket", func(t *testing.T) {
		// --- Given ---
		store, _, _ := newTestS3Store(t, withoutBucket)

		// --- When ---
		err := store.Put(t.Context(), "abc.png", strings.NewReader("PNGDATA"), 7, "image/png", nil)

		// --- Then ---
		assert.ErrorContain(t, "NoSuchBucket", err)
	})

	t.Run("error - empty key", func(t *testing.T) {
		// --- Given ---
		store, fake, _ := newTestS3Store(t)

		// --- When ---
		err := store.Put(t.Context(), "", strings.NewReader("x"), 1, "text/plain", nil)

		// --- Then ---
		assert.Error(t, err)
		assert.Empty(t, fake.state().objects)
	})
}

func Test_s3Store_Stat(t *testing.T) {
	t.Run("maps the object description", func(t *testing.T) {
		// --- Given ---
		store, fake, _ := newTestS3Store(t, withObject("media/abc.png", fakeS3Object{
			body:        []byte("PNGDATA"),
			contentType: "image/png",
			meta: http.Header{
				"X-Amz-Meta-Originalname": {"cat.png"},
				"X-Amz-Meta-Uploaded-By":  {"alice"},
			},
		}))

		// --- When ---
		info, err := store.Stat(t.Context(), "abc.png")

		// --- Then ---
		assert.NoError(t, err)
		want := objectInfo{
			ContentType:  "image/png",
			Size:         7,
			LastModified: fake.modTime,
			Metadata:     map[string]string{"originalname": "cat.png", "uploaded-by": "alice"},
		}
		assert.Equal(t, want, info)
	})

	t.Run("object without metadata", func(t *testing.T) {
		// --- Given ---
		store, _, _ := newTestS3Store(t, withObject("media/plain", fakeS3Object{contentType: "text/plain"}))

		// --- When ---
		info, err := store.Stat(t.Context(), "plain")

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, int64(0), info.Size)
		assert.Empty(t, info.Metadata)
	})

	t.Run("reads back what Put stored", func(t *testing.T) {
		// --- Given ---
		store, _, _ := newTestS3Store(t)
		meta := map[string]string{metaOriginalName: "holiday photo.jpeg"}
		must.Nil(store.Put(t.Context(), "abc.jpeg", strings.NewReader("JPEGDATA"), 8, "image/jpeg", meta))

		// --- When ---
		info, err := store.Stat(t.Context(), "abc.jpeg")

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "image/jpeg", info.ContentType)
		assert.Equal(t, int64(8), info.Size)
		assert.Equal(t, meta, info.Metadata)
	})

	t.Run("error - missing object", func(t *testing.T) {
		// --- Given ---
		store, _, _ := newTestS3Store(t)

		// --- When ---
		info, err := store.Stat(t.Context(), "missing.png")

		// --- Then ---
		assert.Error(t, err)
		assert.Zero(t, info)
	})

	t.Run("error - empty key", func(t *testing.T) {
		// --- Given ---
		store, _, _ := newTestS3Store(t)

		// --- When ---
		info, err := store.Stat(t.Context(), "")

		// --- Then ---
		assert.Error(t, err)
		assert.Zero(t, info)
	})
}

func Test_newServer(t *testing.T) {
	// --- Given ---
	store := &fakeStore{}
	cfg := config{Endpoint: "rustfs:9000", Bucket: "bucket", PublicURL: "https://cdn.example.com"}

	// --- When ---
	s := newServer(store, cfg)

	// --- Then ---
	assert.Same(t, store, s.store)
	assert.Equal(t, "bucket", s.bucketName)
	assert.Equal(t, "https://cdn.example.com", s.publicURL)
}

func Test_server_handleUpload(t *testing.T) {
	t.Run("stores the file and returns its location", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{}
		s := newTestServer(store)
		body, ct := multipartBody(t, "file", "cat.png", "image/png", []byte("PNGDATA"))

		// --- When ---
		rec := upload(s, http.MethodPost, body, ct)

		// --- Then ---
		assert.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		assert.Len(t, 1, store.puts)
		put := store.puts[0]
		assert.Regexp(t, fmt.Sprintf(mediaIDPattern, `\.png`), put.key)
		assert.Equal(t, "PNGDATA", string(put.body))
		assert.Equal(t, int64(len("PNGDATA")), put.size)
		assert.Equal(t, "image/png", put.contentType)
		assert.Equal(t, map[string]string{"originalname": "cat.png"}, put.metadata)

		var resp uploadResponse
		must.Nil(json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, put.key, resp.MediaID)
		assert.Equal(t, "http://cdn.test/media/"+put.key, resp.URL)
		want := fmt.Sprintf(`{"media_id": %q, "url": %q}`, put.key, "http://cdn.test/media/"+put.key)
		assert.JSON(t, want, rec.Body.Bytes())
	})

	t.Run("response is valid JSON for a hostile extension", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{}
		s := newTestServer(store)
		// The file extension is user controlled and ends up in the object name.
		body, ct := multipartBody(t, "file", `evil.x"y`, "text/plain", []byte("x"))

		// --- When ---
		rec := upload(s, http.MethodPost, body, ct)

		// --- Then ---
		assert.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body)
		var resp map[string]string
		assert.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp), "body %s", rec.Body)
		assert.Len(t, 1, store.puts)
		assert.HasKeyValue(t, "media_id", store.puts[0].key, resp)
		assert.Regexp(t, fmt.Sprintf(mediaIDPattern, `\.x"y`), store.puts[0].key)
	})

	t.Run("every upload gets its own media ID", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{}
		s := newTestServer(store)

		// --- When ---
		for range 2 {
			body, ct := multipartBody(t, "file", "cat.png", "image/png", []byte("PNGDATA"))
			rec := upload(s, http.MethodPost, body, ct)
			assert.Equal(t, http.StatusOK, rec.Code)
		}

		// --- Then ---
		assert.Len(t, 2, store.puts)
		assert.NotEqual(t, store.puts[0].key, store.puts[1].key)
	})

	t.Run("empty file", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{}
		s := newTestServer(store)
		body, ct := multipartBody(t, "file", "empty.txt", "text/plain", nil)

		// --- When ---
		rec := upload(s, http.MethodPost, body, ct)

		// --- Then ---
		assert.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body)
		assert.Len(t, 1, store.puts)
		assert.Empty(t, store.puts[0].body)
		assert.Equal(t, int64(0), store.puts[0].size)
	})

	t.Run("first file wins when the field is repeated", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{}
		s := newTestServer(store)
		body, ct := multipartParts(t,
			fileHeader("file", "first.png", "image/png"), []byte("FIRST"),
			fileHeader("file", "second.gif", "image/gif"), []byte("SECOND"),
		)

		// --- When ---
		rec := upload(s, http.MethodPost, body, ct)

		// --- Then ---
		assert.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body)
		assert.Len(t, 1, store.puts)
		assert.Equal(t, "FIRST", string(store.puts[0].body))
		assert.Equal(t, "image/png", store.puts[0].contentType)
		assert.HasKeyValue(t, "originalname", "first.png", store.puts[0].metadata)
	})

	t.Run("other form fields are ignored", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{}
		s := newTestServer(store)
		comment := textproto.MIMEHeader{}
		comment.Set("Content-Disposition", `form-data; name="comment"`)
		body, ct := multipartParts(t,
			comment, []byte("holiday"),
			fileHeader("avatar", "other.gif", "image/gif"), []byte("OTHER"),
			fileHeader("file", "cat.png", "image/png"), []byte("PNGDATA"),
		)

		// --- When ---
		rec := upload(s, http.MethodPost, body, ct)

		// --- Then ---
		assert.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body)
		assert.Len(t, 1, store.puts)
		assert.Equal(t, "PNGDATA", string(store.puts[0].body))
	})

	t.Run("passes the request context to the store", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{}
		s := newTestServer(store)
		body, ct := multipartBody(t, "file", "cat.png", "image/png", []byte("PNGDATA"))
		req := httptest.NewRequest(http.MethodPost, "/upload", body)
		req.Header.Set("Content-Type", ct)
		req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, "request"))

		// --- When ---
		s.handleUpload(httptest.NewRecorder(), req)

		// --- Then ---
		assert.Len(t, 1, store.puts)
		assert.Equal(t, "request", store.puts[0].ctx.Value(ctxKey{}))
	})

	t.Run("error - storage failure is logged without leaking details", func(t *testing.T) {
		// --- Given ---
		logs := captureLog(t)
		s := newTestServer(&fakeStore{putErr: errors.New("disk on fire")})
		body, ct := multipartBody(t, "file", "a.txt", "text/plain", []byte("x"))

		// --- When ---
		rec := upload(s, http.MethodPost, body, ct)

		// --- Then ---
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Equal(t, "Upload failed\n", rec.Body.String())
		assert.Equal(t, "Failed to upload to object store: disk on fire\n", logs.String())
	})

	t.Run("error - too large", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{}
		s := newTestServer(store)
		content := bytes.Repeat([]byte("x"), maxUploadSize+1)
		body, ct := multipartBody(t, "file", "big.bin", "application/octet-stream", content)

		// --- When ---
		rec := upload(s, http.MethodPost, body, ct)

		// --- Then ---
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.Equal(t, "File too large\n", rec.Body.String())
		assert.Empty(t, store.puts, "oversized file was stored")
	})
}

func Test_server_handleUpload_errors_tabular(t *testing.T) {
	tt := []struct {
		testN string

		method     string
		field      string
		putErr     error
		wantStatus int
		wantBody   string
		wantPuts   int
	}{
		{"wrong method", http.MethodGet, "file", nil, http.StatusMethodNotAllowed, "Method not allowed\n", 0},
		{"put method", http.MethodPut, "file", nil, http.StatusMethodNotAllowed, "Method not allowed\n", 0},
		{"delete method", http.MethodDelete, "file", nil, http.StatusMethodNotAllowed, "Method not allowed\n", 0},
		{"head method", http.MethodHead, "file", nil, http.StatusMethodNotAllowed, "Method not allowed\n", 0},
		{"missing file field", http.MethodPost, "other", nil, http.StatusBadRequest, "Failed to get file\n", 0},
		{"storage failure", http.MethodPost, "file", errors.New("store down"), http.StatusInternalServerError, "Upload failed\n", 1},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			captureLog(t)
			store := &fakeStore{putErr: tc.putErr}
			s := newTestServer(store)
			body, ct := multipartBody(t, tc.field, "a.txt", "text/plain", []byte("x"))

			// --- When ---
			rec := upload(s, tc.method, body, ct)

			// --- Then ---
			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantBody, rec.Body.String())
			assert.Len(t, tc.wantPuts, store.puts)
		})
	}
}

func Test_server_handleUpload_malformed_tabular(t *testing.T) {
	valid, validCT := multipartBody(t, "file", "a.txt", "text/plain", []byte("x"))
	noFilename := textproto.MIMEHeader{}
	noFilename.Set("Content-Disposition", `form-data; name="file"`)
	noFilename.Set("Content-Type", "text/plain")
	plainField, _ := multipartParts(t, noFilename, []byte("x"))
	emptyFilename, _ := multipartBody(t, "file", "", "text/plain", []byte("x"))
	noParts, _ := multipartParts(t)
	unterminated := strings.TrimSuffix(valid.String(), "\r\n--"+testBoundary+"--\r\n")

	tt := []struct {
		testN string

		body        string
		contentType string
		wantBody    string
	}{
		{"no content type", valid.String(), "", "Invalid multipart form\n"},
		{"JSON body", `{"file": "x"}`, "application/json", "Invalid multipart form\n"},
		{"URL encoded form", "file=x", "application/x-www-form-urlencoded", "Invalid multipart form\n"},
		{"multipart without boundary", valid.String(), "multipart/form-data", "Invalid multipart form\n"},
		{"wrong boundary", valid.String(), "multipart/form-data; boundary=other", "Invalid multipart form\n"},
		{"missing closing boundary", unterminated, validCT, "Invalid multipart form\n"},
		{"empty body", "", validCT, "Invalid multipart form\n"},
		{"form without parts", noParts.String(), validCT, "Failed to get file\n"},
		{"file field without a filename", plainField.String(), validCT, "Failed to get file\n"},
		{"file field with an empty filename", emptyFilename.String(), validCT, "Failed to get file\n"},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			store := &fakeStore{}
			s := newTestServer(store)

			// --- When ---
			rec := upload(s, http.MethodPost, strings.NewReader(tc.body), tc.contentType)

			// --- Then ---
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, tc.wantBody, rec.Body.String())
			assert.Empty(t, store.puts)
		})
	}
}

func Test_server_handleUpload_filenames_tabular(t *testing.T) {
	tt := []struct {
		testN string

		filename string
		wantName string
		wantExt  string
	}{
		{"simple extension", "cat.png", "cat.png", `\.png`},
		{"extension case is kept", "CAT.PNG", "CAT.PNG", `\.PNG`},
		{"only the last extension is kept", "archive.tar.gz", "archive.tar.gz", `\.gz`},
		{"no extension", "README", "README", ``},
		{"dot file", ".bashrc", ".bashrc", `\.bashrc`},
		{"trailing dot", "notes.", "notes.", `\.`},
		{"spaces in the name", "holiday photo.jpeg", "holiday photo.jpeg", `\.jpeg`},
		{"non ASCII name", "zdjęcie.png", "zdjęcie.png", `\.png`},
		{"directories are stripped", "../../etc/passwd.txt", "passwd.txt", `\.txt`},
		{"long extension", "data." + strings.Repeat("x", 200), "data." + strings.Repeat("x", 200), `\.x{200}`},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			store := &fakeStore{}
			s := newTestServer(store)
			body, ct := multipartBody(t, "file", tc.filename, "application/octet-stream", []byte("x"))

			// --- When ---
			rec := upload(s, http.MethodPost, body, ct)

			// --- Then ---
			assert.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body)
			assert.Len(t, 1, store.puts)
			put := store.puts[0]
			assert.Regexp(t, fmt.Sprintf(mediaIDPattern, tc.wantExt), put.key)
			assert.Equal(t, map[string]string{"originalname": tc.wantName}, put.metadata)

			var resp uploadResponse
			must.Nil(json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, put.key, resp.MediaID)
			assert.Equal(t, "http://cdn.test/media/"+put.key, resp.URL)
		})
	}
}

func Test_server_handleUpload_contentType_tabular(t *testing.T) {
	tt := []struct {
		testN string

		contentType string
	}{
		{"image", "image/png"},
		{"binary", "application/octet-stream"},
		{"with parameters", "text/plain; charset=utf-8"},
		{"not a registered type", "x-custom/thing"},
		{"missing", ""},
	}

	for _, tc := range tt {
		t.Run(tc.testN, func(t *testing.T) {
			// --- Given ---
			store := &fakeStore{}
			s := newTestServer(store)
			body, ct := multipartBody(t, "file", "a.bin", tc.contentType, []byte("x"))

			// --- When ---
			rec := upload(s, http.MethodPost, body, ct)

			// --- Then ---
			assert.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body)
			assert.Len(t, 1, store.puts)
			assert.Equal(t, tc.contentType, store.puts[0].contentType)
		})
	}
}

func Test_server_handleUpload_sizeLimit(t *testing.T) {
	// The limit applies to the whole request body, so the largest accepted
	// file is maxUploadSize minus the multipart framing.
	empty, _ := multipartBody(t, "file", "big.bin", "application/octet-stream", nil)
	largest := maxUploadSize - empty.Len()

	t.Run("body of exactly the limit is accepted", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{}
		s := newTestServer(store)
		content := bytes.Repeat([]byte("x"), largest)
		body, ct := multipartBody(t, "file", "big.bin", "application/octet-stream", content)
		assert.Equal(t, maxUploadSize, body.Len())

		// --- When ---
		rec := upload(s, http.MethodPost, body, ct)

		// --- Then ---
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Len(t, 1, store.puts)
		assert.Equal(t, int64(largest), store.puts[0].size)
		assert.Len(t, largest, store.puts[0].body)
	})

	t.Run("error - body one byte over the limit is rejected", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{}
		s := newTestServer(store)
		content := bytes.Repeat([]byte("x"), largest+1)
		body, ct := multipartBody(t, "file", "big.bin", "application/octet-stream", content)
		assert.Equal(t, maxUploadSize+1, body.Len())

		// --- When ---
		rec := upload(s, http.MethodPost, body, ct)

		// --- Then ---
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.Equal(t, "File too large\n", rec.Body.String())
		assert.Empty(t, store.puts)
	})
}

func Test_server_GetMetadata(t *testing.T) {
	uploaded := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)

	t.Run("returns the object description", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{stat: objectInfo{
			ContentType:  "image/png",
			Size:         42,
			LastModified: uploaded,
			Metadata:     map[string]string{"originalname": "cat.png"},
		}}
		s := newTestServer(store)

		// --- When ---
		meta, err := s.GetMetadata(t.Context(), &media.GetMetadataRequest{MediaId: "abc.png"})

		// --- Then ---
		assert.NoError(t, err)
		assert.Equal(t, "abc.png", meta.GetMediaId())
		assert.Equal(t, "cat.png", meta.GetOriginalName())
		assert.Equal(t, "image/png", meta.GetMimeType())
		assert.Equal(t, int64(42), meta.GetSize())
		assert.Equal(t, "http://cdn.test/media/abc.png", meta.GetUrl())
		assert.Exact(t, uploaded, meta.GetUploadedAt().AsTime())
		assert.Equal(t, []string{"abc.png"}, store.statKeys)
	})

	t.Run("object without an original name", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{stat: objectInfo{ContentType: "text/plain", LastModified: uploaded}}
		s := newTestServer(store)

		// --- When ---
		meta, err := s.GetMetadata(t.Context(), &media.GetMetadataRequest{MediaId: "abc"})

		// --- Then ---
		assert.NoError(t, err)
		want := &media.MediaMetadata{
			MediaId:    "abc",
			MimeType:   "text/plain",
			Url:        "http://cdn.test/media/abc",
			UploadedAt: timestamppb.New(uploaded),
		}
		assert.Equal(t, want, meta, check.WithSkipUnexported())
		assert.Exact(t, uploaded, meta.GetUploadedAt().AsTime())
	})

	t.Run("error - object store failure", func(t *testing.T) {
		// --- Given ---
		errStat := errors.New("not found")
		store := &fakeStore{statErr: errStat}
		s := newTestServer(store)

		// --- When ---
		meta, err := s.GetMetadata(t.Context(), &media.GetMetadataRequest{MediaId: "missing"})

		// --- Then ---
		assert.ErrorIs(t, errStat, err)
		assert.Nil(t, meta)
		assert.Equal(t, []string{"missing"}, store.statKeys)
	})
}

func Test_setupServer(t *testing.T) {
	// fakeEnv returns the environment pointing the service at the fake S3
	// server.
	fakeEnv := func(srv *httptest.Server) map[string]string {
		return map[string]string{
			"S3_ENDPOINT":      strings.TrimPrefix(srv.URL, "http://"),
			"S3_ACCESS_KEY":    fakeS3AccessKey,
			"S3_SECRET_KEY":    "secret",
			"S3_BUCKET":        "media",
			"PUBLIC_MEDIA_URL": "http://cdn.test",
		}
	}

	t.Run("prepares the bucket and returns a working server", func(t *testing.T) {
		// --- Given ---
		logs := captureLog(t)
		fake, srv := newFakeS3(t, withoutBucket)
		env := fakeEnv(srv)
		getenv := func(name string) string { return env[name] }

		// --- When ---
		s, err := setupServer(t.Context(), getenv, newFakeClock().retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.Equal(t, "media", s.bucketName)
		assert.Equal(t, "http://cdn.test", s.publicURL)
		assert.Empty(t, logs.String())

		state := fake.state()
		assert.Equal(t, map[string]bool{"media": true}, state.buckets)
		policy, _ := assert.HasKey(t, "media", state.policies)
		assert.JSON(t, mediaPolicy, policy)

		body, ct := multipartBody(t, "file", "cat.png", "image/png", []byte("PNGDATA"))
		rec := upload(s, http.MethodPost, body, ct)
		assert.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body)
		var resp uploadResponse
		must.Nil(json.Unmarshal(rec.Body.Bytes(), &resp))
		obj, _ := assert.HasKey(t, "media/"+resp.MediaID, fake.state().objects)
		assert.Equal(t, "PNGDATA", string(obj.body))
	})

	t.Run("logs a warning for every deprecated variable in use", func(t *testing.T) {
		// --- Given ---
		logs := captureLog(t)
		fake, srv := newFakeS3(t)
		env := map[string]string{
			"MINIO_ENDPOINT":   strings.TrimPrefix(srv.URL, "http://"),
			"S3_ACCESS_KEY":    fakeS3AccessKey,
			"MINIO_SECRET_KEY": "secret",
			"MINIO_BUCKET":     "media",
		}
		getenv := func(name string) string { return env[name] }

		// --- When ---
		s, err := setupServer(t.Context(), getenv, newFakeClock().retryPolicy())

		// --- Then ---
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.Equal(t, "media", s.bucketName)
		assert.Equal(t, "http://localhost:9000", s.publicURL)
		assert.HasKey(t, "media", fake.state().policies)
		want := "WARNING: MINIO_ENDPOINT is deprecated, use S3_ENDPOINT instead\n" +
			"WARNING: MINIO_SECRET_KEY is deprecated, use S3_SECRET_KEY instead\n" +
			"WARNING: MINIO_BUCKET is deprecated, use S3_BUCKET instead\n"
		assert.Equal(t, want, logs.String())
	})

	t.Run("error - invalid endpoint", func(t *testing.T) {
		// --- Given ---
		env := map[string]string{"S3_ENDPOINT": "http://localhost:9000/path"}
		getenv := func(name string) string { return env[name] }

		// --- When ---
		s, err := setupServer(t.Context(), getenv, newFakeClock().retryPolicy())

		// --- Then ---
		assert.ErrorContain(t, "initialize object store client: ", err)
		assert.Nil(t, s)
	})

	t.Run("error - invalid bucket name fails without retrying", func(t *testing.T) {
		// --- Given ---
		logs := captureLog(t)
		clock := newFakeClock()
		_, srv := newFakeS3(t)
		env := fakeEnv(srv)
		env["S3_BUCKET"] = "ab"
		getenv := func(name string) string { return env[name] }

		// --- When ---
		s, err := setupServer(t.Context(), getenv, clock.retryPolicy())

		// --- Then ---
		assert.ErrorContain(t, `initialize object store client: bucket name "ab": `, err)
		assert.Nil(t, s)
		assert.Empty(t, clock.sleeps)
		assert.Empty(t, logs.String())
	})

	t.Run("error - bucket cannot be prepared", func(t *testing.T) {
		// --- Given ---
		captureLog(t)
		clock := newFakeClock()
		start := clock.now
		fake, srv := newFakeS3(t, withoutBucket, withDenied("GetBucketLocation", "HeadBucket"))
		env := fakeEnv(srv)
		getenv := func(name string) string { return env[name] }

		// --- When ---
		s, err := setupServer(t.Context(), getenv, clock.retryPolicy())

		// --- Then ---
		prefix := fmt.Sprintf("prepare bucket %q in object store %s: check bucket: ", "media", env["S3_ENDPOINT"])
		assert.ErrorContain(t, prefix, err)
		assert.Nil(t, s)
		assert.Equal(t, 30*time.Second, clock.now.Sub(start))
		assert.Empty(t, fake.state().buckets)
	})

	t.Run("error - context cancelled", func(t *testing.T) {
		// --- Given ---
		_, srv := newFakeS3(t)
		env := fakeEnv(srv)
		getenv := func(name string) string { return env[name] }
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		// --- When ---
		s, err := setupServer(ctx, getenv, newFakeClock().retryPolicy())

		// --- Then ---
		assert.ErrorIs(t, context.Canceled, err)
		assert.Nil(t, s)
	})
}

func Test_newHTTPHandler(t *testing.T) {
	t.Run("routes uploads", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{}
		srv := httptest.NewServer(newHTTPHandler(newTestServer(store)))
		defer srv.Close()
		body, ct := multipartBody(t, "file", "cat.png", "image/png", []byte("PNGDATA"))

		// --- When ---
		resp := must.Value(http.Post(srv.URL+"/upload", ct, body))
		defer resp.Body.Close()

		// --- Then ---
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		var have uploadResponse
		must.Nil(json.NewDecoder(resp.Body).Decode(&have))
		assert.Len(t, 1, store.puts)
		assert.Equal(t, store.puts[0].key, have.MediaID)
		assert.Equal(t, "http://cdn.test/media/"+store.puts[0].key, have.URL)
	})

	t.Run("error - unknown path", func(t *testing.T) {
		// --- Given ---
		handler := newHTTPHandler(newTestServer(&fakeStore{}))
		req := httptest.NewRequest(http.MethodGet, "/other", nil)
		rec := httptest.NewRecorder()

		// --- When ---
		handler.ServeHTTP(rec, req)

		// --- Then ---
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}

func Test_newGRPCServer(t *testing.T) {
	uploaded := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)

	t.Run("serves media metadata", func(t *testing.T) {
		// --- Given ---
		store := &fakeStore{stat: objectInfo{
			ContentType:  "image/png",
			Size:         42,
			LastModified: uploaded,
			Metadata:     map[string]string{"originalname": "cat.png"},
		}}
		client := dialGRPC(t, newTestServer(store))

		// --- When ---
		meta, err := client.GetMetadata(t.Context(), &media.GetMetadataRequest{MediaId: "abc.png"})

		// --- Then ---
		assert.NoError(t, err)
		want := &media.MediaMetadata{
			MediaId:      "abc.png",
			OriginalName: "cat.png",
			MimeType:     "image/png",
			Size:         42,
			Url:          "http://cdn.test/media/abc.png",
			UploadedAt:   timestamppb.New(uploaded),
		}
		assert.Equal(t, want, meta, check.WithSkipUnexported())
		assert.Exact(t, uploaded, meta.GetUploadedAt().AsTime())
	})

	t.Run("error - object store failure", func(t *testing.T) {
		// --- Given ---
		client := dialGRPC(t, newTestServer(&fakeStore{statErr: errors.New("not found")}))

		// --- When ---
		meta, err := client.GetMetadata(t.Context(), &media.GetMetadataRequest{MediaId: "missing"})

		// --- Then ---
		assert.ErrorContain(t, "not found", err)
		assert.Nil(t, meta)
	})
}

// Test_media_roundTrip drives the whole service against an S3 server: bucket
// bootstrap, upload over HTTP, anonymous download from the public URL and the
// metadata lookup over gRPC.
func Test_media_roundTrip(t *testing.T) {
	// --- Given ---
	store, fake, s3srv := newTestS3Store(t, withoutBucket)
	must.Nil(ensureBucket(t.Context(), store, newFakeClock().retryPolicy()))
	// A second start must leave the bucket and its policy as they are.
	must.Nil(ensureBucket(t.Context(), store, newFakeClock().retryPolicy()))

	s := newServer(store, config{Bucket: "media", PublicURL: s3srv.URL})
	httpSrv := httptest.NewServer(newHTTPHandler(s))
	defer httpSrv.Close()
	client := dialGRPC(t, s)

	// --- When ---
	body, ct := multipartBody(t, "file", "Holiday Photo.PNG", "image/png", []byte("PNGDATA"))
	resp := must.Value(http.Post(httpSrv.URL+"/upload", ct, body))
	defer resp.Body.Close()

	// --- Then ---
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var uploaded uploadResponse
	must.Nil(json.NewDecoder(resp.Body).Decode(&uploaded))
	assert.Regexp(t, fmt.Sprintf(mediaIDPattern, `\.PNG`), uploaded.MediaID)
	assert.Equal(t, s3srv.URL+"/media/"+uploaded.MediaID, uploaded.URL)

	state := fake.state()
	assert.Equal(t, map[string]bool{"media": true}, state.buckets)
	policy, _ := assert.HasKey(t, "media", state.policies)
	assert.JSON(t, mediaPolicy, policy)
	obj, _ := assert.HasKey(t, "media/"+uploaded.MediaID, state.objects)
	assert.Equal(t, "PNGDATA", string(obj.body))

	download := must.Value(http.Get(uploaded.URL))
	defer download.Body.Close()
	assert.Equal(t, http.StatusOK, download.StatusCode)
	assert.Equal(t, "image/png", download.Header.Get("Content-Type"))
	assert.Equal(t, "PNGDATA", string(must.Value(io.ReadAll(download.Body))))

	meta, err := client.GetMetadata(t.Context(), &media.GetMetadataRequest{MediaId: uploaded.MediaID})
	assert.NoError(t, err)
	assert.Equal(t, uploaded.MediaID, meta.GetMediaId())
	assert.Equal(t, "Holiday Photo.PNG", meta.GetOriginalName())
	assert.Equal(t, "image/png", meta.GetMimeType())
	assert.Equal(t, int64(len("PNGDATA")), meta.GetSize())
	assert.Equal(t, uploaded.URL, meta.GetUrl())
	assert.Exact(t, fake.modTime, meta.GetUploadedAt().AsTime())
}
