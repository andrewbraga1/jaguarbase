#!/usr/bin/env bash
# JaguarBase Gate 5 Independent Community Reproduction Script
set -e

PORT="${1:-8080}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

echo "=========================================================="
echo " JaguarBase Gate 5 Community Audit Verifier"
echo " Target port: $PORT"
echo "=========================================================="

# Check if target is running on port
if ! (exec 3<>"/dev/tcp/127.0.0.1/$PORT") 2>/dev/null; then
    echo "[!] JaguarBase is not running on 127.0.0.1:$PORT."
    echo "[i] To verify via native Go race-detector test suite (standalone):"
    echo "    go test -v -race ./tests/integration -run TestGate5_Cognitive30Rounds_ThreeFronts"
    echo ""
    echo "[i] To verify live HTTP/UDS endpoint, start JaguarBase in another terminal:"
    echo "    ./bin/jaguarbase"
    exit 1
fi

python3 "$SCRIPT_DIR/reproduce_audit.py" "http://127.0.0.1:$PORT"
