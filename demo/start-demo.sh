#!/bin/bash

echo "🚀 Starting KubeChat Demo..."
echo ""

# Check if Docker is running
if ! docker info >/dev/null 2>&1; then
    echo "❌ Docker is not running. Please start Docker first."
    exit 1
fi

# Use Docker Compose v2 ("docker compose") or the standalone v1 binary
if docker compose version >/dev/null 2>&1; then
    COMPOSE="docker compose"
elif command -v docker-compose >/dev/null 2>&1; then
    COMPOSE="docker-compose"
else
    echo "❌ Docker Compose is not installed. Please install Docker Compose first."
    exit 1
fi

# Navigate to project directory
cd "$(dirname "$0")/.." || exit 1

echo "📦 Building and starting all services..."
$COMPOSE -f docker/docker-compose.simple.yml up --build -d

echo ""
echo "⏳ Waiting for services to start..."

# Wait for API Gateway to be ready
for i in {1..30}; do
    if curl -s http://localhost:8080 >/dev/null 2>&1; then
        break
    fi
    echo -n "."
    sleep 2
done

echo ""
echo ""

# Check if services are running
if curl -s http://localhost:8080 >/dev/null 2>&1; then
    echo "✅ KubeChat Demo is ready!"
    echo ""
    echo "🌐 Open your browser and go to:"
    echo "   http://localhost:8080"
    echo ""
    echo "👥 Demo users (password: password123):"
    echo "   - alice"
    echo "   - bob"
    echo "   - charlie"
    echo ""
    echo "📊 Monitoring:"
    echo "   - NATS Dashboard: http://localhost:8222"
    echo ""
    echo "🛑 To stop the demo:"
    echo "   $COMPOSE -f docker/docker-compose.simple.yml down"
    echo ""
else
    echo "❌ Failed to start the demo. Check the logs:"
    echo "   $COMPOSE -f docker/docker-compose.simple.yml logs"
    exit 1
fi
