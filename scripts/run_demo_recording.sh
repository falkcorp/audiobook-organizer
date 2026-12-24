#!/bin/bash

# file: scripts/run_demo_recording.sh
# guid: bed4b2f1-6e1b-4870-8fa6-f3e7d3a8ed6c
# Orchestrates the complete demo recording process: builds, starts a throwaway
# server (its own store, state directory and library roots, all under one
# temporary directory that is removed on exit), records, and stops it.

set -e

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m' # No Color

# Configuration
PROJECT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# Not 8484, the server's own default: this starts a second, throwaway server and
# refuses a port something already answers on.
API_PORT="${API_PORT:-18484}"
# Set here so the EXIT trap never acts on values inherited from the environment.
API_PID=""
WORKSPACE=""
API_URL="http://127.0.0.1:${API_PORT}"
OUTPUT_DIR="${OUTPUT_DIR:-${PROJECT_ROOT}/demo_recordings}"
BUILD_DIR="${PROJECT_ROOT}"
DEMO_VIDEO="${OUTPUT_DIR}/audiobook-demo.webm"

# Logging functions
log_info() {
    echo -e "${BLUE}ℹ️  $1${NC}"
}

log_success() {
    echo -e "${GREEN}✅ $1${NC}"
}

log_warn() {
    echo -e "${YELLOW}⚠️  $1${NC}"
}

log_error() {
    echo -e "${RED}❌ $1${NC}"
}

# Cleanup function
cleanup() {
    log_info "Cleaning up..."
    if [ ! -z "$API_PID" ]; then
        log_info "Stopping API server (PID: $API_PID)..."
        kill $API_PID 2>/dev/null || true
        wait $API_PID 2>/dev/null || true
        log_success "API server stopped"
    fi
    # After the server has stopped, so nothing is still writing into it.
    if [ -n "$WORKSPACE" ]; then
        rm -rf "$WORKSPACE"
    fi
}

# Set trap to cleanup on exit
trap cleanup EXIT

# Main script
main() {
    echo "╔════════════════════════════════════════════════════════════╗"
    echo "║   Audiobook Organizer - Automated Demo Recording          ║"
    echo "╚════════════════════════════════════════════════════════════╝"
    echo ""

    # Step 1: Build the project with embedded frontend
    log_info "Building project with embedded frontend..."
    cd "$BUILD_DIR"
    if ! make build > /dev/null 2>&1; then
        log_error "Build failed"
        exit 1
    fi
    log_success "Project built successfully"
    echo ""

    # Step 2: Start API server
    # A server already on the port would take the demo's requests.
    if curl -sf "${API_URL}/health" > /dev/null 2>&1; then
        log_error "Something is already serving on port ${API_PORT}; set API_PORT"
        exit 1
    fi

    # pwd -P: the server resolves symlinks (macOS /var -> /private/var), and the
    # import path has to match the root it is under.
    WORKSPACE="$(mktemp -d "${TMPDIR:-/tmp}/demo-recording.XXXXXX")"
    WORKSPACE="$(cd "$WORKSPACE" && pwd -P)"
    mkdir "$WORKSPACE/library" "$WORKSPACE/import" "$WORKSPACE/playlists" "$WORKSPACE/state"
    chmod 700 "$WORKSPACE/state"
    mkdir -p "$OUTPUT_DIR"
    local server_log="${OUTPUT_DIR}/api_server.log"

    log_info "Starting API server on port ${API_PORT}..."
    # Rate limit: the recorder reloads the whole app several times in seconds,
    # which passes the default 100 requests a minute. This server is loopback
    # only and lives for this run.
    ABO_CORE_HTTP_RATE_LIMIT_PER_MINUTE=1000 \
    ABO_CORE_PATHS_STATE_DIR="$WORKSPACE/state" \
    ABO_CORE_LIBRARY_ROOTS="[{\"id\":\"books-library\",\"path\":\"$WORKSPACE/library\",\"role\":\"library\",\"owner\":\"books\"},{\"id\":\"import-1\",\"path\":\"$WORKSPACE/import\",\"role\":\"import\",\"owner\":\"books\"}]" \
        ./audiobook-organizer \
        --db "$WORKSPACE/audiobooks.pebble" \
        --playlists "$WORKSPACE/playlists" \
        serve --host 127.0.0.1 --port "$API_PORT" --tls-cert '' --tls-key '' \
        > "$server_log" 2>&1 &
    API_PID=$!
    log_success "API server started (PID: $API_PID)"

    # Step 3: Wait for API to be ready
    log_info "Waiting for API server to be ready..."
    max_attempts=30
    attempt=0
    until curl -sf "${API_URL}/health" > /dev/null 2>&1; do
        attempt=$((attempt + 1))
        if [ $attempt -ge $max_attempts ] || ! kill -0 "$API_PID" 2>/dev/null; then
            log_error "API server did not start"
            log_error "Check $server_log for details"
            exit 1
        fi
        sleep 1
    done
    log_success "API server is ready"

    # Sign in to the new server: redeem the one-time token it wrote into its
    # state directory for an admin key. Passed on stdin, not on the command line.
    local api_key
    api_key="$(printf '{"token":"%s"}' "$(tr -d '\n' < "$WORKSPACE/state/.bootstrap-token")" |
        curl -sf -X POST "${API_URL}/api/core/v1/auth/bootstrap" \
            -H 'Content-Type: application/json' -d @- |
        node -e 'process.stdout.write(JSON.parse(require("fs").readFileSync(0, "utf8")).key || "")')"
    if [ -z "$api_key" ]; then
        log_error "Could not sign in to the demo server"
        exit 1
    fi
    echo ""

    # Step 4: Create output directory
    mkdir -p "$OUTPUT_DIR"
    log_success "Output directory: $OUTPUT_DIR"
    echo ""

    # Step 5: Check for Node.js and dependencies
    log_info "Checking dependencies..."
    if ! command -v node &> /dev/null; then
        log_error "Node.js is not installed"
        exit 1
    fi
    log_success "Node.js found: $(node --version)"

    # record_demo.js loads these from web/node_modules, which `make build` fills.
    for pkg in playwright axios; do
        if [ ! -d "$BUILD_DIR/web/node_modules/$pkg" ]; then
            log_error "$pkg is missing from web/node_modules; run 'make web-deps'"
            exit 1
        fi
    done
    log_success "Dependencies ready"
    echo ""

    # Step 6: Run the demo recording script
    log_info "Starting demo recording..."
    log_info "This will record the entire workflow as a video"
    echo ""
    log_warn "A browser window will open - DO NOT CLOSE IT until recording is complete"
    echo ""

    cd "$BUILD_DIR"
    if ! API_URL="$API_URL" OUTPUT_DIR="$OUTPUT_DIR" DEMO_API_KEY="$api_key" \
        DEMO_IMPORT_DIR="$WORKSPACE/import" npx node scripts/record_demo.js; then
        log_error "Demo recording failed"
        exit 1
    fi
    echo ""

    # Step 7: Verify output
    log_info "Verifying recording..."
    if [ -f "$DEMO_VIDEO" ]; then
        VIDEO_SIZE=$(du -h "$DEMO_VIDEO" | cut -f1)
        log_success "Demo video created: $DEMO_VIDEO (${VIDEO_SIZE})"
    else
        log_warn "Demo video not found at expected location"
    fi

    # Step 8: Display summary
    echo ""
    echo "╔════════════════════════════════════════════════════════════╗"
    echo "║                    DEMO RECORDING COMPLETE                 ║"
    echo "╚════════════════════════════════════════════════════════════╝"
    echo ""
    log_success "Demo Recording Summary:"
    echo "  📹 Video: ${DEMO_VIDEO}"
    if [ -d "${OUTPUT_DIR}/screenshots" ]; then
        SCREENSHOT_COUNT=$(ls -1 "${OUTPUT_DIR}/screenshots" 2>/dev/null | wc -l)
        echo "  📸 Screenshots: ${SCREENSHOT_COUNT} captured"
    fi
    echo ""
    log_info "Next Steps:"
    echo "  1. Review the video: ${DEMO_VIDEO}"
    echo "  2. Edit the video if needed (add voiceover, captions, etc.)"
    echo "  3. Upload to YouTube or your presentation platform"
    echo "  4. Share with stakeholders"
    echo ""
    log_success "All done! 🎉"
    echo ""
}

# Run main function
main "$@"
