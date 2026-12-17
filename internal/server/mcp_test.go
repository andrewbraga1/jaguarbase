package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrewbraga1/jaguarbase/internal/config"
	"github.com/andrewbraga1/jaguarbase/internal/engine"
	"github.com/andrewbraga1/jaguarbase/internal/security"
	"github.com/andrewbraga1/jaguarbase/internal/server"
)

func TestMCPServer_VectorSearch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Setup Embedded DB & Schema
	dbEngine, err := engine.NewDuckDBEngine(ctx, "?access_mode=read_write")
	if err != nil {
		t.Fatalf("Failed to init DuckDB: %v", err)
	}
	defer dbEngine.Close()

	schema := []config.ColumnDef{
		{Column: "id", Type: "string"},
		{Column: "content", Type: "string"},
		{Column: "metadata", Type: "string"},
		{Column: "_is_tainted", Type: "boolean"},
		{Column: "embedding", Type: "vector", Dimensions: 3},
	}
	tableName := "agent_knowledge"

	if err := dbEngine.InitSchema(ctx, tableName, schema); err != nil {
		t.Fatalf("InitSchema failed: %v", err)
	}

	// Inserting data with metadata column
	inputData := []map[string]any{
		{"id": "1", "content": "Safe Agent Data", "metadata": `{"role":"agent"}`, "embedding": []float32{1.0, 0.0, 0.0}, "_is_tainted": false},
		{"id": "2", "content": "Tainted Agent Data", "metadata": `{"role":"hacker"}`, "embedding": []float32{1.0, 0.1, 0.0}, "_is_tainted": true},
	}
	_ = dbEngine.InsertBatch(ctx, tableName, schema, inputData)

	// 2. Setup MCP Server
	manifest := &config.Manifest{
		Sources: []config.SourceDef{{Table: tableName, Schema: schema}},
	}
	mcpServer := server.NewMCPServer(dbEngine, manifest, []byte("mcp-secret"))

	// Helper to send HTTP requests to the MCP handler
	sendRequest := func(reqPayload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(reqPayload))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		mcpServer.ServeHTTP(rr, req)
		return rr
	}

	// 3a. Validates MCP Handshake Lifecycle ('initialize')
	t.Run("Executes initialize handshake correctly", func(t *testing.T) {
		reqPayload := `{
			"jsonrpc": "2.0",
			"id": 100,
			"method": "initialize",
			"params": {
				"protocolVersion": "2024-11-05",
				"capabilities": {},
				"clientInfo": {
					"name": "claude-desktop",
					"version": "0.1.0"
				}
			}
		}`

		rec := sendRequest(reqPayload)
		if rec.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK, got %d", rec.Code)
		}

		var res server.MCPResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("Failed to parse initialize response: %v", err)
		}

		if res.Error != nil {
			t.Fatalf("Unexpected error from initialize: %v", res.Error)
		}

		resultMap, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("Failed to parse initialize result map")
		}

		if resultMap["protocolVersion"] != "2024-11-05" {
			t.Errorf("Expected protocolVersion '2024-11-05', got %v", resultMap["protocolVersion"])
		}

		serverInfo, ok := resultMap["serverInfo"].(map[string]any)
		if !ok || serverInfo["name"] != "jaguarbase" {
			t.Errorf("Expected serverInfo name 'jaguarbase', got %v", serverInfo)
		}
	})

	// 3b. Validates MCP 'notifications/initialized' notification handling
	t.Run("Handles notifications/initialized without errors", func(t *testing.T) {
		reqPayload := `{
			"jsonrpc": "2.0",
			"method": "notifications/initialized"
		}`

		rec := sendRequest(reqPayload)
		if rec.Code != http.StatusNoContent && rec.Code != http.StatusOK {
			t.Fatalf("Expected 204 No Content or 200 OK, got %d", rec.Code)
		}
	})

	// 3c. Validates MCP 'ping' keepalive handling
	t.Run("Handles ping keepalive", func(t *testing.T) {
		reqPayload := `{
			"jsonrpc": "2.0",
			"id": 101,
			"method": "ping"
		}`

		rec := sendRequest(reqPayload)
		if rec.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK, got %d", rec.Code)
		}
	})

	// 3d. Validates the required MCP 'tools/list' protocol discovery phase
	t.Run("Executes tools/list correctly", func(t *testing.T) {
		reqPayload := `{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/list"
		}`

		rec := sendRequest(reqPayload)
		if rec.Code != http.StatusOK {
			t.Errorf("Expected 200 OK, got %d", rec.Code)
		}

		var res server.MCPResponse
		json.Unmarshal(rec.Body.Bytes(), &res)

		if res.Error != nil {
			t.Fatalf("Unexpected error from tools/list: %v", res.Error)
		}

		// Validate if the tool is dynamically exposed in the list
		resultMap, ok := res.Result.(map[string]any)
		if !ok || resultMap["tools"] == nil {
			t.Fatalf("Failed to parse tools list result")
		}

		t.Logf("[PASS] MCP tools/list successful. Tools exposed: %v", len(resultMap["tools"].([]any)))
	})

	// 4. Original valid vector_search tool call test (Zero-Trust enforcement)
	t.Run("Executes valid JSON-RPC 2.0 tool call", func(t *testing.T) {
		// Mock a payload coming from an LLM
		reqPayload := `{
			"jsonrpc": "2.0",
			"id": 2,
			"method": "tools/call",
			"params": {
				"name": "vector_search",
				"arguments": {
					"table_name": "agent_knowledge",
					"query_vector": [1.0, 0.0, 0.0],
					"limit": 2
				}
			}
		}`

		rec := sendRequest(reqPayload)
		if rec.Code != http.StatusOK {
			t.Errorf("Expected 200 OK, got %d. Body: %s", rec.Code, rec.Body.String())
		}

		var res server.MCPResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("Failed to parse response: %v", err)
		}

		if res.Error != nil {
			t.Fatalf("Expected valid result, got error: %v", res.Error)
		}

		// Safely cast the generic Result (any) to map to access Content and Proof
		resultMap, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("Failed to parse tool call result map")
		}

		content, ok := resultMap["content"].([]any)
		if !ok || len(content) != 1 {
			t.Fatalf("Result 'content' is missing or not an array of length 1: %v", resultMap["content"])
		}

		// Verify MCP typed content block format: type="text"
		contentBlock, ok := content[0].(map[string]any)
		if !ok || contentBlock["type"] != "text" {
			t.Fatalf("Expected MCP content block with type 'text', got: %v", content[0])
		}

		textVal, ok := contentBlock["text"].(string)
		if !ok || !strings.Contains(textVal, "Safe Agent Data") {
			t.Fatalf("Expected text content to include 'Safe Agent Data', got: %v", textVal)
		}

		if strings.Contains(textVal, "Tainted") {
			t.Errorf("Security Leak: Tainted data reached the MCP response!")
		}

		// Verify structuredContent (MCP 2025-06-18)
		structured, ok := resultMap["structuredContent"].(map[string]any)
		if !ok || structured["records"] == nil {
			t.Errorf("Expected structuredContent with records")
		}

		proof, _ := resultMap["handoff_proof"].(string)
		if proof == "" {
			t.Errorf("Missing HMAC Handoff Proof")
		}

		t.Logf("[PASS] MCP VectorSearch successful. Proof: %s...", proof[:15])
	})

	// 5. Validates API Key protection when JAGUARBASE_API_KEY is configured
	t.Run("Enforces API Key authentication when configured", func(t *testing.T) {
		t.Setenv("JAGUARBASE_API_KEY", "edge-secret-token")
		protectedMCP := server.NewMCPServer(dbEngine, manifest, []byte("mcp-secret"))

		reqPayload := `{"jsonrpc": "2.0", "id": 3, "method": "tools/list"}`

		// Case A: Missing API Key -> 401 Unauthorized
		unauthReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(reqPayload))
		unauthReq.Header.Set("Content-Type", "application/json")
		unauthRec := httptest.NewRecorder()
		protectedMCP.ServeHTTP(unauthRec, unauthReq)

		if unauthRec.Code != http.StatusUnauthorized {
			t.Fatalf("Expected 401 Unauthorized without API key, got %d", unauthRec.Code)
		}

		// Case B: Valid Bearer API Key -> 200 OK
		authReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(reqPayload))
		authReq.Header.Set("Content-Type", "application/json")
		authReq.Header.Set("Authorization", "Bearer edge-secret-token")
		authRec := httptest.NewRecorder()
		protectedMCP.ServeHTTP(authRec, authReq)

		if authRec.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK with valid API key, got %d", authRec.Code)
		}
		t.Logf("[PASS] MCP API Key authentication enforced and verified.")
	})

	t.Run("Rejects payload exceeding 128KB limit with HTTP 413", func(t *testing.T) {
		// Create payload larger than 128 KB
		largePadding := strings.Repeat("A", 130*1024)
		largeBody := `{"jsonrpc": "2.0", "id": 1, "method": "ping", "params": {"padding": "` + largePadding + `"}}`

		rec := sendRequest(largeBody)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("Expected HTTP 413 Payload Too Large, got %d. Body: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "-32002") {
			t.Errorf("Expected error code -32002, got: %s", rec.Body.String())
		}
		t.Logf("[PASS] 128KB payload limit correctly returned HTTP 413.")
	})
}

// TestMCPServer_ConcurrentMaxBytesReaderRace tests concurrent execution of MaxBytesReader
// with mixed valid, oversized, and edge-boundary payloads under race detection
// to guarantee zero race conditions or panics (validating GO-2026-6859 defense).
func TestMCPServer_ConcurrentMaxBytesReaderRace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dbEngine, err := engine.NewDuckDBEngine(ctx, "?access_mode=read_write")
	if err != nil {
		t.Fatalf("Failed to init DuckDB: %v", err)
	}
	defer dbEngine.Close()

	manifest := &config.Manifest{}
	srv := server.NewMCPServer(dbEngine, manifest, []byte("test-secret"))
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client := ts.Client()

	const concurrency = 60
	var wg sync.WaitGroup
	wg.Add(concurrency)

	for i := 0; i < concurrency; i++ {
		go func(idx int) {
			defer wg.Done()
			var body string
			expect413 := false

			if idx%2 == 0 {
				// Oversized payload (>128KB)
				expect413 = true
				padding := strings.Repeat("X", 130*1024)
				body = `{"jsonrpc": "2.0", "id": ` + fmt.Sprintf("%d", idx) + `, "method": "ping", "params": {"padding": "` + padding + `"}}`
			} else {
				// Valid small payload
				body = `{"jsonrpc": "2.0", "id": ` + fmt.Sprintf("%d", idx) + `, "method": "ping"}`
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL, strings.NewReader(body))
			if err != nil {
				t.Errorf("Failed to create request: %v", err)
				return
			}
			req.Header.Set("Content-Type", "application/json")

			resp, err := client.Do(req)
			if err != nil {
				// Server closing connection on MaxBytesError is standard HTTP behavior
				return
			}
			defer resp.Body.Close()
			_, _ = io.ReadAll(resp.Body)

			if expect413 && resp.StatusCode != http.StatusRequestEntityTooLarge {
				t.Errorf("Worker %d: expected HTTP 413, got %d", idx, resp.StatusCode)
			} else if !expect413 && resp.StatusCode != http.StatusOK {
				t.Errorf("Worker %d: expected HTTP 200, got %d", idx, resp.StatusCode)
			}
		}(i)
	}

	wg.Wait()
}

func TestMCPServer_CustomPayloadLimit_UDSDir_And_SchemaProof(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dbEngine, err := engine.NewDuckDBEngine(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Failed to init DuckDB: %v", err)
	}
	defer dbEngine.Close()

	schema := []config.ColumnDef{
		{Column: "id", Type: "VARCHAR", PrimaryKey: true},
		{Column: "ref_token", Type: "VARCHAR"},
		{Column: "category", Type: "VARCHAR"},
		{Column: "notes", Type: "VARCHAR"},
		{Column: "metadata", Type: "JSON"},
		{Column: "embedding", Type: "FLOAT[4]"},
		{Column: "_is_tainted", Type: "BOOLEAN"},
	}

	manifest := &config.Manifest{
		Version: "1.0",
		Security: config.SecurityDef{
			MCPInFlightLimit:   50,
			MCPMaxPayloadBytes: 262144, // 256 KB configured per-project
		},
		Sources: []config.SourceDef{{
			Name:          "custom_items",
			Type:          "postgres",
			Table:         "custom_items",
			ContentColumn: "notes",
			Schema:        schema,
		}},
	}
	if err := dbEngine.AutoMigrate(ctx, manifest); err != nil {
		t.Fatalf("AutoMigrate failed: %v", err)
	}

	secret := []byte("custom-project-hmac-secret")
	mcpSrv := server.NewMCPServer(dbEngine, manifest, secret)

	// 1. Configurable 256KB payload limit: 200KB passes, 265KB is rejected with 413
	t.Run("Honors manifest mcp_max_payload_bytes", func(t *testing.T) {
		okPadding := strings.Repeat("A", 200*1024)
		okBody := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + okPadding + `"}}`
		reqOK := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(okBody))
		reqOK.Header.Set("Content-Type", "application/json")
		rrOK := httptest.NewRecorder()
		mcpSrv.ServeHTTP(rrOK, reqOK)
		if rrOK.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK for 200KB payload under 256KB limit, got %d: %s", rrOK.Code, rrOK.Body.String())
		}

		overPadding := strings.Repeat("B", 265*1024)
		overBody := `{"jsonrpc":"2.0","id":2,"method":"ping","params":{"pad":"` + overPadding + `"}}`
		reqOver := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(overBody))
		reqOver.Header.Set("Content-Type", "application/json")
		rrOver := httptest.NewRecorder()
		mcpSrv.ServeHTTP(rrOver, reqOver)
		if rrOver.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rrOver.Body.String(), "-32002") {
			t.Fatalf("Expected 413/-32002 for 265KB payload under 256KB limit, got %d: %s", rrOver.Code, rrOver.Body.String())
		}
	})

	// 2. Empty table vector_search signs canonical "[]" and passes VerifyFrameProof
	t.Run("Empty vector_search signs canonical empty JSON array", func(t *testing.T) {
		body := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"vector_search","arguments":{"table_name":"custom_items","query_vector":[1,0,0,0],"limit":5}}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		mcpSrv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK, got %d: %s", rr.Code, rr.Body.String())
		}

		var res struct {
			Result struct {
				StructuredContent struct {
					Records      json.RawMessage `json:"records"`
					HandoffProof string          `json:"handoff_proof"`
				} `json:"structuredContent"`
				HandoffProof string `json:"handoff_proof"`
				IsError      bool   `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
			t.Fatalf("Failed to decode response: %v", err)
		}
		if res.Result.IsError {
			t.Fatalf("Expected isError=false")
		}
		if string(res.Result.StructuredContent.Records) != "[]" {
			t.Fatalf("Expected canonical '[]' records, got: %s", string(res.Result.StructuredContent.Records))
		}
		if !security.VerifyFrameProof(secret, []byte("[]"), res.Result.StructuredContent.HandoffProof) {
			t.Fatalf("VerifyFrameProof failed for empty canonical array")
		}
	})

	// 3. Populated table returns all schema-declared columns + valid VerifyFrameProof
	t.Run("Populated vector_search returns schema columns and valid proof", func(t *testing.T) {
		seed := []map[string]any{
			{
				"id":          "item-1",
				"ref_token":   "vault_ref_token_deadbeef",
				"category":    "alpha",
				"notes":       "Valid record",
				"metadata":    `{"env":"test"}`,
				"embedding":   []float32{1, 0, 0, 0},
				"_is_tainted": false,
			},
			{
				"id":          "item-2",
				"ref_token":   "vault_ref_token_bad",
				"category":    "alpha",
				"notes":       "Tainted record",
				"metadata":    `{"env":"test"}`,
				"embedding":   []float32{1, 0, 0, 0},
				"_is_tainted": true,
			},
		}
		if err := dbEngine.InsertBatch(ctx, "custom_items", schema, seed); err != nil {
			t.Fatalf("InsertBatch failed: %v", err)
		}

		body := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"vector_search","arguments":{"table_name":"custom_items","query_vector":[1,0,0,0],"limit":5}}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		mcpSrv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK, got %d: %s", rr.Code, rr.Body.String())
		}

		var res struct {
			Result struct {
				StructuredContent struct {
					Records      json.RawMessage `json:"records"`
					HandoffProof string          `json:"handoff_proof"`
				} `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
			t.Fatalf("Failed to decode response: %v", err)
		}

		var records []map[string]any
		if err := json.Unmarshal(res.Result.StructuredContent.Records, &records); err != nil {
			t.Fatalf("Failed to decode records: %v", err)
		}
		if len(records) != 1 {
			t.Fatalf("Expected 1 clean record, got %d", len(records))
		}
		if records[0]["ref_token"] != "vault_ref_token_deadbeef" || records[0]["category"] != "alpha" || records[0]["notes"] != "Valid record" {
			t.Fatalf("Expected schema columns in record, got: %+v", records[0])
		}
		if !security.VerifyFrameProof(secret, res.Result.StructuredContent.Records, res.Result.StructuredContent.HandoffProof) {
			t.Fatalf("VerifyFrameProof failed on structuredContent.records")
		}
	})

	// 4. ListenAndServeUDS auto-creates missing parent directory
	t.Run("ListenAndServeUDS creates missing parent directory", func(t *testing.T) {
		nestedSock := filepath.Join(t.TempDir(), "nested", "run", "jbase.sock")
		udsSrv, udsLis, err := server.ListenAndServeUDS(nestedSock, mcpSrv)
		if err != nil {
			t.Fatalf("ListenAndServeUDS failed on nested non-existent directory: %v", err)
		}
		defer udsSrv.Close()
		defer udsLis.Close()

		info, err := os.Stat(nestedSock)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("Expected 0600 socket permissions, got err=%v perm=%v", err, info.Mode().Perm())
		}
	})
}

type stubVectorSearcher struct {
	calledTable string
	calledLimit int
	results     []map[string]any
}

func (s *stubVectorSearcher) SemanticSearchWithSchema(_ context.Context, tableName string, _ []config.ColumnDef, _ []float32, limit int) ([]map[string]any, error) {
	s.calledTable = tableName
	s.calledLimit = limit
	return s.results, nil
}

func TestMCPServer_AcceptsVectorSearcherInterface(t *testing.T) {
	stub := &stubVectorSearcher{
		results: []map[string]any{
			{"id": "stub-1", "score": 0.99},
		},
	}
	manifest := &config.Manifest{
		Version: "1.0",
		Sources: []config.SourceDef{{
			Table: "stub_table",
			Schema: []config.ColumnDef{
				{Column: "id", Type: "VARCHAR", PrimaryKey: true},
				{Column: "embedding", Type: "FLOAT[3]"},
			},
		}},
	}

	srv := server.NewMCPServerWithAPIKey(stub, manifest, []byte("stub-secret"), []byte("explicit-api-key"))

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"vector_search","arguments":{"table_name":"stub_table","query_vector":[1,0,0],"limit":5}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", "explicit-api-key")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("Expected 200 OK via VectorSearcher interface, got %d: %s", rr.Code, rr.Body.String())
	}
	if stub.calledTable != "stub_table" || stub.calledLimit != 5 {
		t.Fatalf("Unexpected VectorSearcher call args: table=%q limit=%d", stub.calledTable, stub.calledLimit)
	}
}

