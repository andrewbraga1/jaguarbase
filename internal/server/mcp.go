package server

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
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
	"sync/atomic"
	"time"

	"github.com/andrewbraga1/jaguarbase/internal/config"
	"github.com/andrewbraga1/jaguarbase/internal/security"
	"github.com/andrewbraga1/jaguarbase/internal/telemetry"
)

const (
	udsDirPerm    os.FileMode = 0750
	udsSocketPerm os.FileMode = 0600
)

// MCPRequest represents a generic JSON-RPC 2.0 request.
// Params is raw so we can parse it dynamically based on the Method.
type MCPRequest struct {
	Jsonrpc string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// MCPResponse represents a JSON-RPC 2.0 success or error response.
// Result is 'any' to support both Tool Lists and Tool Call results.
type MCPResponse struct {
	Jsonrpc string    `json:"jsonrpc"`
	ID      any       `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *RPCError `json:"error,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// CallToolParams is the specific payload for 'tools/call'
type CallToolParams struct {
	Name      string `json:"name"`
	Arguments struct {
		TableName   string    `json:"table_name"`
		QueryVector []float32 `json:"query_vector"`
		Limit       int       `json:"limit"`
	} `json:"arguments"`
}

type MCPServer struct {
	db              VectorSearcher
	manifest        *config.Manifest
	hmacSecret      []byte
	apiKey          []byte
	inFlightCounter atomic.Int32
	inFlightLimit   int32
	maxPayloadBytes int64
}

// NewMCPServer initializes an MCPServer, reading JAGUARBASE_API_KEY from the environment when unset explicitly.
func NewMCPServer(db VectorSearcher, manifest *config.Manifest, secret []byte) *MCPServer {
	return NewMCPServerWithAPIKey(db, manifest, secret, []byte(os.Getenv("JAGUARBASE_API_KEY")))
}

// NewMCPServerWithAPIKey initializes an MCPServer with an explicitly injected API key (12-Factor friendly).
func NewMCPServerWithAPIKey(db VectorSearcher, manifest *config.Manifest, secret, apiKey []byte) *MCPServer {
	limit := config.DefaultMCPInFlightLimit
	maxPayload := int64(config.DefaultMCPMaxPayloadBytes)
	if manifest != nil {
		if manifest.Security.MCPInFlightLimit > 0 {
			limit = manifest.Security.MCPInFlightLimit
		}
		if manifest.Security.MCPMaxPayloadBytes > 0 {
			if manifest.Security.MCPMaxPayloadBytes <= config.MaxAllowedMCPPayloadBytes {
				maxPayload = manifest.Security.MCPMaxPayloadBytes
			} else {
				log.Printf("⚠️ [Security] Clamping mcp_max_payload_bytes (%d) to hard ceiling (%d bytes)", manifest.Security.MCPMaxPayloadBytes, config.MaxAllowedMCPPayloadBytes)
				maxPayload = config.MaxAllowedMCPPayloadBytes
			}
		}
	}

	return &MCPServer{
		db:              db,
		manifest:        manifest,
		hmacSecret:      secret,
		apiKey:          apiKey,
		inFlightLimit:   limit,
		maxPayloadBytes: maxPayload,
	}
}

// ListenAndServeUDS binds an MCP HTTP/JSON-RPC server over a hardened Unix Domain Socket (0600).
func ListenAndServeUDS(socketPath string, handler http.Handler) (*http.Server, net.Listener, error) {
	if strings.TrimSpace(socketPath) == "" {
		return nil, nil, fmt.Errorf("empty UDS socket path")
	}
	if strings.Contains(socketPath, "..") {
		return nil, nil, fmt.Errorf("invalid UDS socket path: path traversal detected")
	}
	cleanSock := filepath.Clean(socketPath)
	parentDir := filepath.Dir(cleanSock)
	if parentDir != "" && parentDir != "." {
		if err := os.MkdirAll(parentDir, udsDirPerm); err != nil {
			return nil, nil, fmt.Errorf("failed to create UDS parent directory %s: %w", parentDir, err)
		}
	}
	_ = os.Remove(cleanSock)

	listener, err := net.Listen("unix", cleanSock)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to bind unix socket %s: %w", cleanSock, err)
	}
	if err := os.Chmod(cleanSock, udsSocketPerm); err != nil {
		_ = listener.Close()
		return nil, nil, fmt.Errorf("failed to enforce 0600 permissions on unix socket %s: %w", cleanSock, err)
	}

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return srv, listener, nil
}

// ServeHTTP implements the standard Go http.Handler interface.
func (s *MCPServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Only POST is allowed", http.StatusMethodNotAllowed)
		return
	}

	// 🔐 Optional Edge API Key Validation (active when JAGUARBASE_API_KEY is configured)
	if len(s.apiKey) > 0 {
		candidate := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
		if len(candidate) == 0 {
			candidate = strings.TrimSpace(r.Header.Get("X-API-Key"))
		}
		expectedDigest := sha256.Sum256(s.apiKey)
		candidateDigest := sha256.Sum256([]byte(candidate))
		if len(candidate) == 0 || subtle.ConstantTimeCompare(candidateDigest[:], expectedDigest[:]) != 1 {
			http.Error(w, `{"jsonrpc": "2.0", "error": {"code": -32001, "message": "Unauthorized: Invalid API Key"}}`, http.StatusUnauthorized)
			return
		}
	}

	// 🛡️ O(1) Load Shedding / Chaos Engineering Resilience
	current := s.inFlightCounter.Add(1)
	defer s.inFlightCounter.Add(-1)

	if current > s.inFlightLimit {
		http.Error(w, `{"jsonrpc": "2.0", "error": {"code": -32000, "message": "Server overloaded (Runaway Loop Protected)"}}`, http.StatusTooManyRequests)
		return
	}

	// Enforce configurable max payload (default 128 KB) to protect JSON decoder memory under load
	maxPayload := s.maxPayloadBytes
	if maxPayload <= 0 {
		maxPayload = config.DefaultMCPMaxPayloadBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPayload)

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			errBody, marshalErr := json.Marshal(MCPResponse{
				Jsonrpc: "2.0",
				Error: &RPCError{
					Code:    -32002,
					Message: fmt.Sprintf("Payload limit exceeded (%d bytes max)", maxPayload),
				},
			})
			if marshalErr != nil {
				errBody = []byte(`{"jsonrpc":"2.0","error":{"code":-32002,"message":"Payload limit exceeded"}}`)
			}
			_, _ = w.Write(errBody)
			return
		}
		s.sendError(w, nil, -32700, "Parse error")
		return
	}

	trimmedBody := bytes.TrimSpace(bodyBytes)
	if len(trimmedBody) == 0 {
		s.sendError(w, nil, -32700, "Parse error: empty body")
		return
	}
	if trimmedBody[0] == '[' {
		s.sendError(w, nil, -32600, "Invalid Request: batch arrays are disabled for DoS protection")
		return
	}

	var req MCPRequest
	if err := json.Unmarshal(trimmedBody, &req); err != nil {
		s.sendError(w, req.ID, -32700, "Parse error")
		return
	}

	if req.Jsonrpc != "2.0" || strings.TrimSpace(req.Method) == "" {
		s.sendError(w, req.ID, -32600, "Invalid Request: jsonrpc version must be '2.0' and method is required")
		return
	}

	// 🚦 MCP Protocol Router
	switch req.Method {
	case "initialize":
		s.handleInitialize(w, req)
	case "notifications/initialized":
		s.handleInitializedNotification(w, req)
	case "ping":
		s.handlePing(w, req)
	case "tools/list":
		s.handleToolsList(w, req)
	case "tools/call":
		s.handleToolsCall(w, r, req)
	default:
		s.sendError(w, req.ID, -32601, "Method not found")
	}
}

// SupportedMCPProtocolVersion is the canonical MCP specification version implemented by JaguarBase.
const SupportedMCPProtocolVersion = "2024-11-05"

var supportedMCPVersions = map[string]bool{
	"2024-11-05": true,
	"2025-06-18": true,
}

// handleInitialize implements the standard MCP handshake initialization
func (s *MCPServer) handleInitialize(w http.ResponseWriter, req MCPRequest) {
	protoVer := SupportedMCPProtocolVersion
	if len(req.Params) > 0 {
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(req.Params, &initParams); err == nil && initParams.ProtocolVersion != "" {
			if supportedMCPVersions[initParams.ProtocolVersion] {
				protoVer = initParams.ProtocolVersion
			}
		}
	}

	res := MCPResponse{
		Jsonrpc: "2.0",
		ID:      req.ID,
		Result: map[string]any{
			"protocolVersion": protoVer,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    "jaguarbase",
				"version": "1.0.0",
			},
		},
	}
	s.writeJSON(w, res)
}

// handleInitializedNotification acknowledges client readiness
func (s *MCPServer) handleInitializedNotification(w http.ResponseWriter, req MCPRequest) {
	if req.ID == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	res := MCPResponse{
		Jsonrpc: "2.0",
		ID:      req.ID,
		Result:  map[string]any{},
	}
	s.writeJSON(w, res)
}

// handlePing handles MCP keepalive/ping
func (s *MCPServer) handlePing(w http.ResponseWriter, req MCPRequest) {
	res := MCPResponse{
		Jsonrpc: "2.0",
		ID:      req.ID,
		Result:  map[string]any{},
	}
	s.writeJSON(w, res)
}

// Answer the AI Agent which tools are available in JaguarBase
func (s *MCPServer) handleToolsList(w http.ResponseWriter, req MCPRequest) {
	tools := []map[string]any{
		{
			"name":        "vector_search",
			"description": "Executes a semantic vector search securely across the database.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"table_name":   map[string]any{"type": "string"},
					"query_vector": map[string]any{"type": "array", "items": map[string]any{"type": "number"}},
					"limit":        map[string]any{"type": "integer"},
				},
				"required": []string{"table_name", "query_vector"},
			},
		},
	}

	res := MCPResponse{
		Jsonrpc: "2.0",
		ID:      req.ID,
		Result:  map[string]any{"tools": tools},
	}
	s.writeJSON(w, res)
}

// Execute the requested tool
func (s *MCPServer) handleToolsCall(w http.ResponseWriter, r *http.Request, req MCPRequest) {
	var params CallToolParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		s.sendError(w, req.ID, -32602, "Invalid params")
		return
	}

	if params.Name != "vector_search" {
		s.sendError(w, req.ID, -32601, "Unsupported tool")
		return
	}

	telemetry.IncQueries()

	records, err := executeVectorSearch(
		r.Context(),
		s.db,
		s.manifest,
		params.Arguments.TableName,
		params.Arguments.QueryVector,
		params.Arguments.Limit,
	)
	if err != nil {
		if errors.Is(err, ErrInvalidQueryParam) || errors.Is(err, ErrTableNotFound) {
			s.sendError(w, req.ID, -32602, fmt.Sprintf("Invalid params: %v", err))
			return
		}
		s.sendError(w, req.ID, -32000, fmt.Sprintf("Internal error: %v", err))
		return
	}

	// 3. Generate HMAC Proof (Zero-Trust) over canonical JSON records array ([] when empty)
	payloadBytes, err := json.Marshal(records)
	if err != nil {
		s.sendError(w, req.ID, -32000, fmt.Sprintf("Internal error: failed to serialize records: %v", err))
		return
	}
	proof := security.GenerateFrameProof(s.hmacSecret, payloadBytes)

	// 4. Send successful MCP Response compliant with official Content Block specification
	contentBlocks := []map[string]any{
		{
			"type": "text",
			"text": string(payloadBytes),
		},
	}

	res := MCPResponse{
		Jsonrpc: "2.0",
		ID:      req.ID,
		Result: map[string]any{
			"content":           contentBlocks,
			"structuredContent": map[string]any{"records": records, "handoff_proof": proof},
			"handoff_proof":     proof,
			"isError":           false,
		},
	}
	s.writeJSON(w, res)
}

func (s *MCPServer) sendError(w http.ResponseWriter, id any, code int, message string) {
	res := MCPResponse{
		Jsonrpc: "2.0",
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: message,
		},
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	if err := json.NewEncoder(w).Encode(res); err != nil {
		http.Error(w, `{"error":"failed to encode response"}`, http.StatusInternalServerError)
	}
}

func (s *MCPServer) writeJSON(w http.ResponseWriter, res MCPResponse) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(res); err != nil {
		http.Error(w, `{"error":"failed to encode response"}`, http.StatusInternalServerError)
	}
}
