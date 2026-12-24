#!/bin/bash
# Quick Start Script for Project Jarvis

set -e

MODE="all"

show_usage() {
    cat <<EOF
Usage: ./setup.sh [--client | --server | --all]

Options:
  --client   Set up only the client machine
  --server   Set up only the server machine
  --all      Set up both client and server (default)
  -h, --help Show this help message
EOF
}

while [ $# -gt 0 ]; do
    case "$1" in
        --client)
            MODE="client"
            ;;
        --server)
            MODE="server"
            ;;
        --all)
            MODE="all"
            ;;
        -h|--help)
            show_usage
            exit 0
            ;;
        *)
            echo "❌ Error: Unknown option '$1'"
            show_usage
            exit 1
            ;;
    esac
    shift
done

echo "🚀 Project Jarvis - Quick Start Script"
echo "========================================"

# Check if we're in the right directory
if [ ! -d "client" ] || [ ! -d "server" ]; then
    echo "❌ Error: Please run this script from the project root directory"
    exit 1
fi

setup_server() {
    echo ""
    echo "📦 Setting up server..."
    cd server

    if [ ! -f ".env" ]; then
        echo "Creating server .env from template..."
        cp .env.example .env
        echo "⚠️  Please edit server/.env with your configuration"
    fi

    echo "Installing Go dependencies..."
    go mod tidy

    echo "✅ Server setup complete"
    cd ..
}

setup_client() {
    echo ""
    echo "📦 Setting up client..."
    cd client

    if [ ! -f ".env" ]; then
        echo "Creating client .env from template..."
        cp .env.example .env
        echo "⚠️  Please edit client/.env with your server IP address"
    fi

    # `python3 -m venv` needs the ensurepip module, which on Debian /
    # Ubuntu ships separately as python3-venv. A brand-new machine
    # usually lacks it, and the failure otherwise aborts the script
    # (set -e) before any venv exists. Install it first when apt is
    # available; otherwise stop with an actionable message.
    if ! python3 -c 'import ensurepip, venv' >/dev/null 2>&1; then
        echo "⚠️  python3-venv is not available (ensurepip missing)."
        if command -v apt-get >/dev/null 2>&1 && command -v sudo >/dev/null 2>&1; then
            echo "Installing python3-venv ..."
            sudo apt-get update -qq && sudo apt-get install -y python3-venv || true
        fi
        if ! python3 -c 'import ensurepip, venv' >/dev/null 2>&1; then
            echo "❌ python3-venv is still not available. Install it first:"
            echo "   Debian/Ubuntu: sudo apt install python3-venv"
            echo "   Fedora:        sudo dnf install python3-venv"
            echo "   macOS:         python3 should bundle venv; reinstall Python if not."
            exit 1
        fi
    fi

    # A leftover venv without a working interpreter (e.g. from a
    # failed run) is useless; rebuild it instead of reusing it.
    if [ ! -x "venv/bin/python" ]; then
        [ -d venv ] && rm -rf venv
        echo "Creating Python virtual environment..."
        python3 -m venv venv || {
            echo "❌ Failed to create venv. Ensure python3-venv is installed (see above)."
            exit 1
        }
    fi

    # PyAudio builds from source on some platforms and needs the
    # PortAudio C library. Best effort only: pip may still have a
    # wheel, and a failure here should not stop the venv setup.
    if command -v apt-get >/dev/null 2>&1 && command -v sudo >/dev/null 2>&1; then
        sudo apt-get install -y -qq portaudio19-dev libasound2-dev mpg123 >/dev/null 2>&1 || \
            echo "⚠️  Could not install PortAudio system packages (sudo apt install portaudio19-dev libasound2-dev mpg123)"
    fi

    echo "Activating virtual environment and installing dependencies..."
    source venv/bin/activate
    pip install --upgrade pip -q
    if ! pip install -r requirements.txt; then
        echo "❌ pip install failed. PyAudio (in requirements.txt) builds from source"
        echo "   and needs the PortAudio C library headers. Install them, then re-run:"
        echo "   Debian/Ubuntu: sudo apt install python3-venv portaudio19-dev libasound2-dev mpg123"
        echo "   Fedora:        sudo dnf install python3-devel portaudio-devel alsa-lib-devel mpg123"
        echo "   macOS:         brew install portaudio mpg123"
        exit 1
    fi

    # Local TTS (Piper): download the voice model once so speech works
    # offline and never hits the edge-tts 503s. Layout:
    #   https://huggingface.co/rhasspy/piper-voices/resolve/main/<lang>/<lang_region>/<voice>/<voice>.onnx
    if [ -z "${PIPER_VOICE:-}" ]; then
        if [ "${LANGUAGE:-en}" = "zh" ]; then
            PIPER_VOICE="zh_CN-huayan-medium"
        else
            PIPER_VOICE="en_US-lessac-medium"
        fi
    fi
    VOICE_DIR="$HOME/.local/share/piper"
    if [ ! -f "$VOICE_DIR/$PIPER_VOICE.onnx" ]; then
        IFS='-' read -ra _PIPER_PARTS <<< "$PIPER_VOICE"
        _LANG_REGION="${_PIPER_PARTS[0]}"; _VOICE_NAME="${_PIPER_PARTS[1]}"; _QUALITY="${_PIPER_PARTS[2]}"
        _LANG="${_LANG_REGION%%_*}"
        echo "Downloading Piper voice $PIPER_VOICE ..."
        mkdir -p "$VOICE_DIR"
        curl -fL -o "$VOICE_DIR/$PIPER_VOICE.onnx" \
            "https://huggingface.co/rhasspy/piper-voices/resolve/main/$_LANG/$_LANG_REGION/$_VOICE_NAME/$_QUALITY/$PIPER_VOICE.onnx"
        curl -fL -o "$VOICE_DIR/$PIPER_VOICE.onnx.json" \
            "https://huggingface.co/rhasspy/piper-voices/resolve/main/$_LANG/$_LANG_REGION/$_VOICE_NAME/$_QUALITY/$PIPER_VOICE.onnx.json"
    fi

    echo "✅ Client setup complete"
    cd ..
}

case "$MODE" in
    client)
        setup_client
        ;;
    server)
        setup_server
        ;;
    all)
        setup_server
        setup_client
        ;;
esac

echo ""
echo "✨ Setup Complete!"
echo ""
echo "Next steps:"

if [ "$MODE" = "server" ]; then
    echo "1. Edit server/.env with your Ollama configuration"
    echo "2. Start the server: cd server && go run ."
elif [ "$MODE" = "client" ]; then
    echo "1. Edit client/.env with your server IP address"
    echo "2. Start the client: cd client && source venv/bin/activate && python main.py"
else
    echo "1. Edit server/.env with your Ollama configuration"
    echo "2. Edit client/.env with your server IP address"
    echo "3. Start the server: cd server && go run ."
    echo "4. Start the client: cd client && source venv/bin/activate && python main.py"
fi

echo ""
echo "For production deployment, see DEPLOYMENT.md"
