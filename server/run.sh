#!/bin/bash
# Run the Jarvis server

cd "$(dirname "$0")"

export PATH="$HOME/.local/bin:$PATH"
if [ -f ".env" ]; then
    export $(cat .env | grep -v '^#' | xargs)
fi

echo "🚀 Starting Jarvis Server..."
echo "📡 Port: ${JARVIS_PORT:-:8080}"
echo "🤖 Ollama: ${OLLAMA_ENDPOINT:-http://localhost:11434}"
echo "🧠 Model: ${OLLAMA_MODEL:-muse_512k}"
echo ""

go run .
