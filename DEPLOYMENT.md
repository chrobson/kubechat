# KubeChat Deployment Guide

## Prerequisites

- Go 1.27
- Docker and Docker Compose
- Kubernetes cluster (local or cloud)
- kubectl configured
- NATS server
- PostgreSQL (for production)
- Redis (presence-service)
- S3-compatible object store (media-service, RustFS in the provided setups)

## Local Development

### Using Docker Compose (Recommended)

1. Build and start all services:
```bash
cd docker
docker-compose up --build
```

2. Services will be available at:
- API Gateway: http://localhost:8080
- Users Service: localhost:50051
- Presence Service: localhost:50052
- Chat Service: localhost:50053
- Message Store Service: localhost:50054
- Media Service: http://localhost:8081 (upload), localhost:50055 (gRPC)
- Object store (RustFS): S3 API http://localhost:9000, web console http://localhost:9001/rustfs/console/
- NATS: localhost:4222
- PostgreSQL: localhost:5432
- Redis: localhost:6379

On the first start with an empty Postgres volume, message-store-service waits
for Postgres to become healthy, so `docker-compose up` takes 10 to 15 seconds
longer. `docker compose` (v2) works the same as `docker-compose`.

Only `docker/docker-compose.yml` includes the object store and media-service.
`docker-compose.simple.yml` (used by `demo/start-demo.sh`) and
`docker-compose.demo.yml` do not, so `/upload` does not work with them.

### Manual Setup

1. Start NATS:
```bash
docker run -p 4222:4222 -p 6222:6222 -p 8222:8222 nats:latest
```

2. Start PostgreSQL:
```bash
docker run -e POSTGRES_DB=kubechat -e POSTGRES_USER=user -e POSTGRES_PASSWORD=password -p 5432:5432 postgres:13
```

3. Start Redis (used by presence-service):
```bash
docker run -p 6379:6379 redis:alpine
```

4. Start an S3-compatible object store (used by media-service):
```bash
docker run -p 9000:9000 -p 9001:9001 \
  -e RUSTFS_ACCESS_KEY=rustfsdev -e RUSTFS_SECRET_KEY=rustfsdevsecret \
  -e RUSTFS_ADDRESS=:9000 -e RUSTFS_CONSOLE_ENABLE=true -e RUSTFS_CONSOLE_ADDRESS=:9001 \
  -v rustfs_data:/data rustfs/rustfs:1.0.7 /data
```

5. Generate protobuf files (optional: the generated `.pb.go` files are
   committed; this needs `protoc` and the `protoc-gen-go` and
   `protoc-gen-go-grpc` plugins on the `PATH`):
```bash
make proto
```

6. Download dependencies:
```bash
go mod download
```

7. Start services in separate terminals. The defaults point at `localhost`,
   except for message-store-service, which defaults to the Docker host name
   `postgres`, and media-service, which has no default credentials:
```bash
make run-users
make run-presence
make run-chat
DB_HOST=localhost make run-messagestore
S3_ACCESS_KEY=rustfsdev S3_SECRET_KEY=rustfsdevsecret make run-media
make run-gateway
```

The gateway serves the web client from the fixed path `/app/demo/index.html`,
which exists only in its Docker image. Started with `make run-gateway`, the
REST API and `/ws` work, but http://localhost:8080/ answers 404.

Run `make test` for the unit tests; they need none of the above (see
[TESTING.md](TESTING.md)).

## Kubernetes Deployment

### Deploy to Kubernetes

1. Create namespace:
```bash
kubectl apply -f k8s/namespace.yaml
```

2. Deploy infrastructure (NATS, PostgreSQL, object store):
```bash
kubectl apply -f k8s/nats.yaml
kubectl apply -f k8s/postgres.yaml
kubectl apply -f k8s/rustfs.yaml
```

3. Wait for infrastructure to be ready:
```bash
kubectl wait --for=condition=ready pod -l app=nats -n kubechat --timeout=60s
kubectl wait --for=condition=ready pod -l app=postgres -n kubechat --timeout=60s
kubectl wait --for=condition=ready pod -l app=rustfs -n kubechat --timeout=60s
```

4. Build Docker images:

### Option A: Local Development (Recommended)
For local development without external registry:
```bash
docker build -f docker/Dockerfile.users -t kubechat/users-service:latest .
docker build -f docker/Dockerfile.presence -t kubechat/presence-service:latest .
docker build -f docker/Dockerfile.chat -t kubechat/chat-service:latest .
docker build -f docker/Dockerfile.messagestore -t kubechat/message-store-service:latest .
docker build -f docker/Dockerfile.media -t kubechat/media-service:latest .
docker build -f docker/Dockerfile.gateway -t kubechat/api-gateway:latest .
```

**Note:** The Dockerfiles build with `golang:1.27-alpine`. The six application manifests set `imagePullPolicy: IfNotPresent`, so locally built images are used without an external registry, provided the cluster shares the local Docker image store (otherwise load the images into the cluster first, for example with `kind load docker-image` or `minikube image load`).

### Option B: External Registry (Production)
For production deployment with external registry:
```bash
# Build and tag with your registry
docker build -f docker/Dockerfile.users -t your-registry/kubechat/users-service:latest .
docker build -f docker/Dockerfile.presence -t your-registry/kubechat/presence-service:latest .
docker build -f docker/Dockerfile.chat -t your-registry/kubechat/chat-service:latest .
docker build -f docker/Dockerfile.messagestore -t your-registry/kubechat/message-store-service:latest .
docker build -f docker/Dockerfile.media -t your-registry/kubechat/media-service:latest .
docker build -f docker/Dockerfile.gateway -t your-registry/kubechat/api-gateway:latest .

# Push to your registry
docker push your-registry/kubechat/users-service:latest
docker push your-registry/kubechat/presence-service:latest
docker push your-registry/kubechat/chat-service:latest
docker push your-registry/kubechat/message-store-service:latest
docker push your-registry/kubechat/media-service:latest
docker push your-registry/kubechat/api-gateway:latest
```

Then update the image names in the deployment files and change `imagePullPolicy: IfNotPresent` to `imagePullPolicy: Always` if needed.

5. Deploy services:
```bash
kubectl apply -f k8s/users-service.yaml
kubectl apply -f k8s/presence-service.yaml
kubectl apply -f k8s/message-store-service.yaml
kubectl apply -f k8s/chat-service.yaml
kubectl apply -f k8s/media-service.yaml
kubectl apply -f k8s/api-gateway.yaml
```

The order is not a hard requirement, it only reduces restarts: a service that
cannot reach NATS exits and is restarted by Kubernetes, media-service exits
after about 30 seconds without the object store and is restarted as well, and
the gateway, which proxies uploads to `http://media-service:8081`, answers
`/upload` with 502 until media-service is up. The message-store-service pod has
an init container that waits until Postgres accepts connections.

`k8s/` contains no Redis manifest and `presence-service.yaml` sets no
`REDIS_ADDR`, so presence-service (default `localhost:6379`) cannot reach a
Redis and exits at startup until you deploy one and set `REDIS_ADDR`
(see [ROADMAP.md](ROADMAP.md)).

6. Check deployment status:
```bash
kubectl get pods -n kubechat
kubectl get services -n kubechat
```

7. Access the application:
```bash
kubectl port-forward service/api-gateway 8080:80 -n kubechat
```

Media links returned by uploads point at `PUBLIC_MEDIA_URL`, which is
`http://localhost:9000` in `k8s/media-service.yaml`. To download media from a
browser, forward the object store too (or set `PUBLIC_MEDIA_URL` to an Ingress
or LoadBalancer address):
```bash
kubectl port-forward service/rustfs 9000:9000 -n kubechat
kubectl port-forward service/rustfs 9001:9001 -n kubechat   # web console
```

## Service Ports

- users-service: 50051
- presence-service: 50052
- chat-service: 50053
- message-store-service: 50054
- media-service: 50055 (gRPC), 8081 (HTTP upload)
- api-gateway: 8080
- object store (RustFS): 9000 (S3 API), 9001 (web console)
- NATS: 4222
- PostgreSQL: 5432
- Redis: 6379

Prometheus metrics (`/metrics`): api-gateway 9090, users-service 9091,
chat-service 9092, message-store-service 9093. Compose does not publish these
ports.

## Environment Variables

`JWT_SECRET` must be identical for users-service and api-gateway. If unset,
both fall back to a demo default, which must not be used in production. The
compose files pass `JWT_SECRET` from the shell with the same demo default as
fallback, and the manifests in `k8s/` do not set it at all.

Listen ports are fixed in the code. The `PORT` variable set in five of the
manifests is not read by any service.

### users-service
- `JWT_SECRET`: HMAC secret for signing tokens
- `METRICS_ADDR_USERS`: metrics listen address (default: :9091)

### chat-service
- `NATS_URL`: NATS connection URL (default: nats://127.0.0.1:4222)
- `MESSAGE_STORE_URL`: Message store service URL (default: localhost:50054)
- `METRICS_ADDR_CHAT`: metrics listen address (default: :9092)

### presence-service
- `NATS_URL`: NATS connection URL (default: nats://127.0.0.1:4222)
- `REDIS_ADDR`: Redis address (default: localhost:6379)

### message-store-service
- `NATS_URL`: NATS connection URL (default: nats://127.0.0.1:4222)
- `DB_HOST`, `DB_PORT`, `DB_USER`, `DB_PASSWORD`, `DB_NAME`: PostgreSQL
  connection (defaults: postgres, 5432, user, password, kubechat). The
  `DATABASE_URL` set in the compose files and the manifest is not read.
- `METRICS_ADDR_STORE`: metrics listen address (default: :9093)

### media-service
- `S3_ENDPOINT`: object store `host:port` without a scheme (default: localhost:9000)
- `S3_ACCESS_KEY`, `S3_SECRET_KEY`: credentials (default: empty)
- `S3_USE_SSL`: only the exact value `true` enables TLS (default: off)
- `S3_BUCKET`: bucket name (default: kubechat-media)
- `PUBLIC_MEDIA_URL`: base URL used in returned media links, which have the form
  `<PUBLIC_MEDIA_URL>/<bucket>/<media_id>` (default: http://localhost:9000)

The previous `MINIO_ENDPOINT`, `MINIO_ACCESS_KEY`, `MINIO_SECRET_KEY`,
`MINIO_USE_SSL` and `MINIO_BUCKET` are still read as deprecated fallbacks when
the matching `S3_*` variable is unset or empty. Each one used logs
`WARNING: MINIO_X is deprecated, use S3_X instead`.

### api-gateway
- `NATS_URL`: NATS connection URL (default: nats://127.0.0.1:4222)
- `USERS_SERVICE_URL`: Users service URL (default: localhost:50051)
- `CHAT_SERVICE_URL`: Chat service URL (default: localhost:50053)
- `PRESENCE_SERVICE_URL`: Presence service URL (default: localhost:50052)
- `MEDIA_SERVICE_URL`: Media HTTP endpoint (default: http://localhost:8081)
- `JWT_SECRET`: HMAC secret for verifying tokens
- `METRICS_ADDR_GATEWAY`: metrics listen address (default: :9090)

## Object Storage

media-service stores uploads in an S3-compatible object store. The provided
setups run [RustFS](https://github.com/rustfs/rustfs) (`rustfs/rustfs:1.0.7`,
Apache-2.0); the service talks to it through the generic S3 API, so any
S3-compatible server works that supports path-style requests and bucket
policies with anonymous `s3:GetObject`. SeaweedFS is the documented
alternative: point the `S3_*` variables at its S3 endpoint. Only RustFS is
exercised by the Compose and Kubernetes manifests in this repository.

The setup used to run MinIO. The MinIO server was replaced because its
upstream repository is archived, the server is licensed under AGPL-3.0 and the
official image is no longer published. The Go client library `minio-go` is
still used, but only inside the S3 adapter of media-service.

### Docker Compose

- Service `rustfs`, image `rustfs/rustfs:1.0.7`, data in the named volume
  `rustfs_data`. media-service starts only after it reports healthy.
- S3 API on http://localhost:9000, web console on
  http://localhost:9001/rustfs/console/.
- Development credentials: access key `rustfsdev`, secret key
  `rustfsdevsecret`. Export `S3_ACCESS_KEY` and `S3_SECRET_KEY` before
  `docker-compose up` to change them for both services. Do not use the
  defaults anywhere shared.
- Volumes of the former `minio` service (`minio_data`) are not migrated.

### Kubernetes

- `k8s/rustfs.yaml`: Secret `rustfs-credentials` (keys `access-key` and
  `secret-key`, development values), a 5Gi PersistentVolumeClaim `rustfs-data`,
  a single-replica Deployment (`Recreate` strategy) and a Service on ports
  9000 and 9001.
- `k8s/media-service.yaml`: Deployment (2 replicas) and Service on ports 8081
  and 50055. It reads the credentials from the same Secret. Change the Secret
  before any shared deployment.

### Startup behaviour

On start, media-service checks the bucket for up to about 30 seconds with
exponential backoff (0.5 s doubling to 5 s) and exits with `Failed to prepare
bucket ...` if the store never answers, wrong credentials included. A missing
bucket is created (two replicas racing to create it is not an error). On every
start the service then applies a public-read policy that allows anonymous
`s3:GetObject` on `<bucket>/*` and nothing else, replacing any policy the
bucket had. Anonymous upload, delete, listing and policy reads stay refused. If
the policy cannot be applied the service logs
`WARNING: failed to apply the public-read bucket policy, uploaded media may not
be downloadable` and keeps running. A malformed `S3_BUCKET` is rejected
immediately without retrying.

## Troubleshooting

### Check service logs
```bash
kubectl logs -f deployment/users-service -n kubechat
kubectl logs -f deployment/presence-service -n kubechat
kubectl logs -f deployment/chat-service -n kubechat
kubectl logs -f deployment/message-store-service -n kubechat
kubectl logs -f deployment/media-service -n kubechat
kubectl logs -f deployment/api-gateway -n kubechat
```

RustFS writes its server log to `/logs/rustfs.log` inside the container, so
`docker logs` and `kubectl logs` show only its start-up lines:
```bash
docker-compose -f docker/docker-compose.yml exec rustfs cat /logs/rustfs.log
kubectl exec deployment/rustfs -n kubechat -- cat /logs/rustfs.log
```

### Check NATS connectivity
The `nats` image contains only the server binary (no shell and no `nats`
CLI), so check it through its monitoring port:
```bash
kubectl port-forward service/nats 8222:8222 -n kubechat
curl http://localhost:8222/healthz
curl http://localhost:8222/connz     # connected clients
```
To publish a test message, forward port 4222 instead and use the NATS CLI from
your machine (see [TESTING.md](TESTING.md#nats-testing)).

### Check database connectivity
```bash
kubectl exec -it deployment/postgres -n kubechat -- psql -U user -d kubechat
```