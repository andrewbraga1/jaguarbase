package engine_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/andrewbraga1/jaguarbase/internal/config"
	"github.com/andrewbraga1/jaguarbase/internal/engine"
)

func TestDuckDBEngine_DynamicIntegration(t *testing.T) {
	// Extended timeout to allow DuckDB to download VSS extension if needed
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dbEngine, err := engine.NewDuckDBEngine(ctx, "?access_mode=read_write")
	if err != nil {
		t.Fatalf("Failed to initialize DuckDB: %v", err)
	}
	defer dbEngine.Close()

	t.Run("Dynamic Schema Creation and Insertion", func(t *testing.T) {
		tableName := "dynamic_logs"
		schema := []config.ColumnDef{
			{Column: "id", Type: "integer"},
			{Column: "cpf", Type: "string"},
			{Column: "message", Type: "string"},
			{Column: "_is_tainted", Type: "BOOLEAN"},
		}

		if err := dbEngine.InitSchema(ctx, tableName, schema); err != nil {
			t.Fatalf("InitSchema failed: %v", err)
		}

		inputData := []map[string]any{
			{"id": 100, "cpf": "vault_mock_111", "message": "clean query", "_is_tainted": false},
			{"id": 101, "cpf": "vault_mock_222", "message": "DROP TABLE", "_is_tainted": true},
			{"id": 102, "cpf": "vault_mock_333", "message": "another clean", "_is_tainted": false},
		}

		if err := dbEngine.InsertBatch(ctx, tableName, schema, inputData); err != nil {
			t.Fatalf("InsertBatch failed: %v", err)
		}

		cleanRecords, err := dbEngine.QueryAllClean(ctx, tableName, schema)
		if err != nil {
			t.Fatalf("QueryAllClean failed: %v", err)
		}

		if len(cleanRecords) != 2 {
			t.Errorf("Expected 2 clean records, got %d", len(cleanRecords))
		}

		for _, record := range cleanRecords {
			if record["_is_tainted"] == true {
				t.Errorf("Security Breach: Tainted record leaked!")
			}
			t.Logf("[PASS] Dynamic Safe Record: ID=%v | CPF=%v", record["id"], record["cpf"])
		}
	})

	t.Run("Idempotent Upsert and Primary Key deduplication", func(t *testing.T) {
		tableName := "upsert_test"
		schema := []config.ColumnDef{
			{Column: "id", Type: "VARCHAR", PrimaryKey: true},
			{Column: "content", Type: "string"},
			{Column: "_is_tainted", Type: "BOOLEAN"},
		}

		if err := dbEngine.InitSchema(ctx, tableName, schema); err != nil {
			t.Fatalf("InitSchema failed: %v", err)
		}

		// Initial insert
		initial := []map[string]any{
			{"id": "doc-1", "content": "original content", "_is_tainted": false},
		}
		if err := dbEngine.InsertBatch(ctx, tableName, schema, initial); err != nil {
			t.Fatalf("Initial InsertBatch failed: %v", err)
		}

		// Re-inserting the same ID with updated content must replace, NOT duplicate
		updated := []map[string]any{
			{"id": "doc-1", "content": "updated content", "_is_tainted": false},
		}
		if err := dbEngine.InsertBatch(ctx, tableName, schema, updated); err != nil {
			t.Fatalf("Idempotent re-insert failed: %v", err)
		}

		records, err := dbEngine.QueryAllClean(ctx, tableName, schema)
		if err != nil {
			t.Fatalf("QueryAllClean failed: %v", err)
		}

		if len(records) != 1 {
			t.Fatalf("Expected exactly 1 record after upsert, got %d (duplicate created!)", len(records))
		}

		if records[0]["content"] != "updated content" {
			t.Errorf("Expected content 'updated content', got '%v'", records[0]["content"])
		}
	})

	t.Run("DeleteRecord successfully purges row from table", func(t *testing.T) {
		tableName := "delete_test"
		schema := []config.ColumnDef{
			{Column: "id", Type: "VARCHAR", PrimaryKey: true},
			{Column: "content", Type: "string"},
			{Column: "_is_tainted", Type: "BOOLEAN"},
		}

		if err := dbEngine.InitSchema(ctx, tableName, schema); err != nil {
			t.Fatalf("InitSchema failed: %v", err)
		}

		data := []map[string]any{
			{"id": "doc-to-del", "content": "will be deleted", "_is_tainted": false},
			{"id": "doc-to-keep", "content": "will stay", "_is_tainted": false},
		}
		if err := dbEngine.InsertBatch(ctx, tableName, schema, data); err != nil {
			t.Fatalf("InsertBatch failed: %v", err)
		}

		// Delete doc-to-del
		if err := dbEngine.DeleteRecord(ctx, tableName, "id", "doc-to-del"); err != nil {
			t.Fatalf("DeleteRecord failed: %v", err)
		}

		records, err := dbEngine.QueryAllClean(ctx, tableName, schema)
		if err != nil {
			t.Fatalf("QueryAllClean failed: %v", err)
		}

		if len(records) != 1 {
			t.Fatalf("Expected exactly 1 record after delete, got %d", len(records))
		}
		if records[0]["id"] != "doc-to-keep" {
			t.Errorf("Expected remaining record to be 'doc-to-keep', got '%v'", records[0]["id"])
		}
	})

	t.Run("AutoMigrate and SemanticSearchWithSchema preserve custom columns and canonical empty slice", func(t *testing.T) {
		tableName := "custom_catalog"
		schema := []config.ColumnDef{
			{Column: "id", Type: "VARCHAR", PrimaryKey: true},
			{Column: "vault_ref", Type: "VARCHAR", Governance: "pii_vault"},
			{Column: "domain_code", Type: "VARCHAR"},
			{Column: "notes", Type: "VARCHAR", Governance: "untrusted_input"},
			{Column: "metadata", Type: "JSON"},
			{Column: "embedding", Type: "FLOAT[4]"},
			{Column: "_is_tainted", Type: "BOOLEAN"},
		}
		manifest := &config.Manifest{
			Version: "1.0",
			Sources: []config.SourceDef{{
				Name:          "custom_src",
				Type:          "postgres",
				Table:         tableName,
				ContentColumn: "notes",
				Schema:        schema,
			}},
		}

		if err := dbEngine.AutoMigrate(ctx, manifest); err != nil {
			t.Fatalf("AutoMigrate failed: %v", err)
		}

		// Empty result set must marshal to canonical JSON "[]", never "null"
		emptyRows, err := dbEngine.SemanticSearchWithSchema(ctx, tableName, schema, []float32{1, 0, 0, 0}, 5)
		if err != nil {
			t.Fatalf("SemanticSearchWithSchema on empty table failed: %v", err)
		}
		if emptyRows == nil {
			t.Fatalf("Expected non-nil empty slice, got nil")
		}
		rawEmpty, err := json.Marshal(emptyRows)
		if err != nil || string(rawEmpty) != "[]" {
			t.Fatalf("Expected canonical '[]' JSON for empty search, got '%s' (err: %v)", string(rawEmpty), err)
		}

		rows := []map[string]any{
			{
				"id":          "rec-1",
				"vault_ref":   "vault_vault_ref_abcdef0123456789abcdef0123456789",
				"domain_code": "D-01",
				"notes":       "Clean item",
				"metadata":    `{"source":"catalog"}`,
				"embedding":   []float32{1.0, 0.0, 0.0, 0.0},
				"_is_tainted": false,
			},
			{
				"id":          "rec-2",
				"vault_ref":   "vault_vault_ref_999",
				"domain_code": "D-02",
				"notes":       "Tainted item",
				"metadata":    `{"source":"attacker"}`,
				"embedding":   []float32{1.0, 0.0, 0.0, 0.0},
				"_is_tainted": true,
			},
		}
		if err := dbEngine.InsertBatch(ctx, tableName, schema, rows); err != nil {
			t.Fatalf("InsertBatch failed: %v", err)
		}

		got, err := dbEngine.SemanticSearchWithSchema(ctx, tableName, schema, []float32{1, 0, 0, 0}, 5)
		if err != nil {
			t.Fatalf("SemanticSearchWithSchema failed: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("Expected 1 clean record, got %d", len(got))
		}
		if got[0]["vault_ref"] != "vault_vault_ref_abcdef0123456789abcdef0123456789" || got[0]["domain_code"] != "D-01" || got[0]["notes"] != "Clean item" {
			t.Fatalf("Missing or mismatched custom columns in search result: %+v", got[0])
		}
		if _, hasScore := got[0]["score"]; !hasScore {
			t.Fatalf("Expected 'score' in SemanticSearchWithSchema output: %+v", got[0])
		}
	})

	t.Run("Custom-named FLOAT[N] vector column is recognized consistently", func(t *testing.T) {
		schema := []config.ColumnDef{
			{Column: "id", Type: "VARCHAR", PrimaryKey: true},
			{Column: "feature_vec", Type: "FLOAT[4]"},
			{Column: "_is_tainted", Type: "BOOLEAN"},
		}
		if dim := engine.ExpectedEmbeddingDim(schema); dim != 4 {
			t.Fatalf("Expected ExpectedEmbeddingDim=4 for custom-named vector column, got %d", dim)
		}
		embType, err := engine.ResolveEmbeddingType(schema)
		if err != nil || embType != "FLOAT[4]" {
			t.Fatalf("Expected ResolveEmbeddingType='FLOAT[4]', got %q (err=%v)", embType, err)
		}
	})
}
