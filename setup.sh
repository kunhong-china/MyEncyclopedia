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
    if ! command -v go >/dev/null 2>&1; then
        echo "❌ Go is not installed. server/go.mod requires Go 1.26.1 or newer:"
        echo "   https://go.dev/dl/  (then re-run ./setup.sh --server)"
        exit 1
    fi
    if ! command -v ollama >/dev/null 2>&1; then
        echo "⚠️  Ollama not found -- the server will start, but answers need it:"
        echo "   curl -fsSL https://ollama.com/install.sh | sh && ollama pull muse_512k"
    fi
    if ! command -v moli >/dev/null 2>&1; then
        echo "⚠️  moli not found -- web_search (news pre-warm / live search) will be unavailable."
    fi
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


# Install the OS-level dependencies the pip packages cannot provide:
# PyAudio is a C extension that needs Python.h (python3-dev), a C
# compiler (build-essential), and the PortAudio headers
# (portaudio19-dev). Without them `pip install` dies with a wheel
# build error. Runs once, before any venv/pip work.
install_system_dependencies() {
    echo "📦 Installing system dependencies ..."
    if command -v apt-get >/dev/null 2>&1; then
        # Debian / Ubuntu / Linux Mint
        sudo apt-get update -qq || { echo "❌ apt-get update failed (check network / sudo)."; exit 1; }
        sudo apt-get install -y python3 python3-venv python3-dev build-essential pkg-config \
            portaudio19-dev libasound2-dev ffmpeg mpg123 espeak-ng curl git || {
            echo "❌ System package install failed. Install manually, then re-run:"
            echo "   sudo apt install -y python3 python3-venv python3-dev build-essential pkg-config portaudio19-dev libasound2-dev ffmpeg mpg123 espeak-ng curl git"
            exit 1
        }
    elif command -v dnf >/dev/null 2>&1; then
        sudo dnf install -y python3 python3-devel gcc make pkgconf-pkg-config \
            portaudio-devel alsa-lib-devel ffmpeg mpg123 espeak-ng curl git || {
            echo "❌ dnf install failed. Install the packages above manually, then re-run."
            exit 1
        }
    elif command -v pacman >/dev/null 2>&1; then
        sudo pacman -Sy --noconfirm python base-devel portaudio alsa-lib ffmpeg mpg123 espeak-ng curl git || {
            echo "❌ pacman install failed. Install the packages above manually, then re-run."
            exit 1
        }
    elif command -v brew >/dev/null 2>&1; then
        brew install portaudio mpg123 espeak-ng ffmpeg || {
            echo "❌ brew install failed. Install portaudio/mpg123/espeak-ng/ffmpeg manually, then re-run."
            exit 1
        }
    else
        echo "❌ No supported package manager (apt/dnf/pacman/brew) found."
        echo "   Install Python 3 + venv, a C compiler, PortAudio, FFmpeg, mpg123 and espeak-ng manually, then re-run."
        exit 1
    fi
}

setup_client() {
    echo ""
    echo "📦 Setting up client..."
    install_system_dependencies
    cd client

    if [ ! -f ".env" ]; then
        echo "Creating client .env from template..."
        cp .env.example .env
        echo "⚠️  Please edit client/.env with your server IP address"
    fi

    # The default python3 may be too new for some wheels
    # (onnxruntime, via openwakeword, has no Python 3.15 wheel).
    # Prefer a known-good interpreter when one is installed.
    PYTHON_BIN="python3"
    for candidate in python3.12 python3.13; do
        if command -v "$candidate" >/dev/null 2>&1; then
            PYTHON_BIN="$candidate"
            break
        fi
    done

    # A leftover venv without a working interpreter (e.g. from a
    # failed run) is useless; rebuild it instead of reusing it.
    if ! "$PYTHON_BIN" -c 'import ensurepip, venv' >/dev/null 2>&1; then
        echo "❌ python3-venv is still not available after the system install."
        echo "   Debian/Ubuntu: sudo apt install python3-venv"
        exit 1
    fi
    if [ ! -x "venv/bin/python" ]; then
        [ -d venv ] && rm -rf venv
        echo "Creating Python virtual environment..."
        "$PYTHON_BIN" -m venv venv || {
            echo "❌ Failed to create venv. Ensure python3-venv is installed (see above)."
            exit 1
        }
    fi

    echo "Activating virtual environment and installing dependencies..."
    source venv/bin/activate
    pip install --upgrade pip -q
    if ! pip install -r requirements.txt; then
        echo "❌ pip install failed. PyAudio (in requirements.txt) builds from source"
        echo "   and needs the PortAudio C library headers. Install them, then re-run:"
        echo "   Debian/Ubuntu: sudo apt install python3 python3-venv python3-dev build-essential portaudio19-dev libasound2-dev ffmpeg mpg123 espeak-ng"
        echo "   Fedora:        sudo dnf install python3 python3-devel gcc make portaudio-devel alsa-lib-devel ffmpeg mpg123 espeak-ng"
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
