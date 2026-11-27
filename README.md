# KubeChat - Microservices Chat Application

[![CI](https://github.com/chrobson/kubechat/actions/workflows/ci.yml/badge.svg)](https://github.com/chrobson/kubechat/actions/workflows/ci.yml)

A real-time chat application built with Go microservices, Kubernetes, gRPC, and NATS.

## Features

### Core Services
- **users-service**: User registration and login with JWT tokens (accounts are kept in memory).
- **chat-service**: Real-time messaging with NATS integration.
- **presence-service**: User online/offline status tracking in Redis.
- **message-store-service**: PostgreSQL message persistence.
- **media-service**: File upload and storage management on an S3-compatible object store (RustFS).
- **api-gateway**: REST API, WebSocket gateway, media upload proxy, and the web client.

### Real-time Features
- **Authenticated WebSockets**: a JWT is required to open a real-time connection.
- **Typing Indicators**: Real-time "is typing..." status via NATS.
- **Read Receipts**: Visual confirmation when messages are read.
- **Multimedia Support**: Image sharing with automatic preview in the web client.
- **Presence Updates**: Live updates of user online/offline status.

### Infrastructure & Security
- **JWT Authentication**: `/upload`, `/user/{id}`, `/chat/history` and `/ws` require a token issued by `/login`.
- **Rate Limiting**: each WebSocket connection is limited to 5 messages per second in the API gateway (the REST endpoints are not rate limited).
- **S3 Storage**: Any S3-compatible object store (RustFS in Compose and Kubernetes) for persistent multimedia storage.
- **gRPC APIs**: used between the gateway and the backend services.
- **Docker & Kubernetes**: Dockerfiles, Compose files and Kubernetes manifests for every service.

## Architecture

```
Browser
  |  REST and WebSocket
  v
api-gateway :8080
  |-- gRPC --> users-service :50051      (accounts in memory)
  |-- gRPC --> presence-service :50052 --> Redis :6379
  |-- gRPC --> chat-service :50053 -- gRPC --> message-store-service :50054 --> PostgreSQL :5432
  |-- HTTP --> media-service :8081 --> RustFS :9000 <-- Browser (media downloads)
  `-- NATS :4222
```

NATS subjects:

- `chat.messages.<user>`: published by chat-service, delivered to WebSocket
  clients by api-gateway; message-store-service also subscribes to
  `chat.messages.*`.
- `chat.events.<user>`: typing events and read receipts, published and
  consumed by api-gateway.
- `users.status`: published by presence-service, broadcast to WebSocket
  clients by api-gateway.

## Technologies

- **Go 1.27** with gRPC for microservices
- **NATS** for real-time messaging and ephemeral events
- **Redis** for presence state
- **RustFS** (or any S3-compatible server) for object storage
- **WebSocket** for real-time client communication
- **PostgreSQL** for persistent message storage
- **Docker** and **Docker Compose** for containerization
- **Kubernetes** for orchestration
- **JWT** (HS256) for authentication
- **Prometheus** client metrics in api-gateway, users, chat and message-store

## Quick Start

### Demo
```bash
./demo/start-demo.sh
```
Then open http://localhost:8080 in your browser. The demo stack
(`docker-compose.simple.yml`) has no object store, so media uploads are only
available in the full stack below.

### Using Docker Compose
```bash
cd docker
docker-compose up --build
```
This starts the full stack, including RustFS (S3 API on http://localhost:9000,
web console on http://localhost:9001). `docker compose` (v2) works the same as
`docker-compose`.

### Using Kubernetes
```bash
kubectl apply -f k8s/namespace.yaml
kubectl apply -f k8s/
```
The namespace has to exist before the rest is applied. The images must be
built first, and the manifests do not include Redis yet, so presence-service
does not start in the cluster. See [DEPLOYMENT.md](DEPLOYMENT.md) for the image
builds, a step-by-step apply order and the open points.

## API Endpoints

- **POST /register** - User registration (a rejected registration is HTTP 200 with a `message` and no `success` field)
- **POST /login** - User authentication (returns a JWT, valid for 24 hours)
- **POST /upload** - Upload media, multipart field `file`, up to 10 MB (requires JWT)
- **GET /user/{id}** - User profile (requires JWT)
- **GET /chat/history?user1=&user2=** - Conversation history, newest first; supports `limit` and a `before`/`before_id` cursor (requires JWT)
- **GET /ws?token=JWT** - WebSocket connection, authenticated by the token in the query string

## Development

```bash
make build   # build all services into bin/
make test    # unit tests with the race detector
make cover   # coverage profile (coverage.out) and total
make vet     # go vet
make fmt     # gofmt -l -w services
```

Unit tests run without any external services (NATS, Redis, Postgres and the
S3 object store are faked or emulated in-process). See [TESTING.md](TESTING.md) for details and
manual API checks.

## License

This project is licensed under the **MIT License** - see the [LICENSE](LICENSE) file for details.

## Documentation

- [Demo Guide](DEMO.md) - Quick demo setup
- [Deployment Guide](DEPLOYMENT.md) - Local and K8s deployment
- [Testing Guide](TESTING.md) - Unit tests and manual API checks
- [Roadmap](ROADMAP.md) - Open work, prioritised
- [Makefile](Makefile) - Build commands
