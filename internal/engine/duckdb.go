package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andrewbraga1/jaguarbase/internal/config"
	_ "github.com/marcboeker/go-duckdb"
)

const (
	MaxVectorDimension     = 4096
	DefaultVectorDimension = 3
	DefaultVectorType      = "FLOAT[3]"
)

var (
	sqlIdentifierRegex = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	floatArrayRegex    = regexp.MustCompile(`^FLOAT\[(\d+)\]$`)
	vssInstallOnce     sync.Once
)

func sanitizeEngineLog(val string) string {
	return strings.ReplaceAll(strings.ReplaceAll(val, "\n", ""), "\r", "")
}

// ValidateSQLIdentifier enforces a strict alphanumeric/underscore allowlist on dynamic SQL identifiers.
func ValidateSQLIdentifier(ident string) error {
	if !sqlIdentifierRegex.MatchString(ident) {
		return fmt.Errorf("invalid SQL identifier '%s': must match ^[a-zA-Z_][a-zA-Z0-9_]*$", sanitizeEngineLog(ident))
	}
	return nil
}

// ValidateQueryVector enforces finite float32 bounds and prevents G115 integer overflow / NaN / Inf attacks.
func ValidateQueryVector(vec []float32) error {
	if len(vec) == 0 {
		return fmt.Errorf("query vector cannot be empty")
	}
	if len(vec) > MaxVectorDimension || len(vec) > math.MaxInt32 {
		return fmt.Errorf("query vector dimension %d exceeds maximum allowed (%d)", len(vec), MaxVectorDimension)
	}
	for i, v := range vec {
		f64 := float64(v)
		if math.IsNaN(f64) || math.IsInf(f64, 0) {
			return fmt.Errorf("query vector contains non-finite float (NaN/Inf) at index %d", i)
		}
	}
	return nil
}

// IsVectorColumn reports whether a manifest column represents a float vector embedding.
func IsVectorColumn(col config.ColumnDef) bool {
	upper := strings.ToUpper(strings.TrimSpace(col.Type))
	return col.Column == "embedding" || strings.EqualFold(col.Type, "vector") || floatArrayRegex.MatchString(upper)
}

// IsCoreColumn reports whether columnName is one of the canonical DuckDB governance columns.
func IsCoreColumn(columnName string) bool {
	switch columnName {
	case "id", "content", "metadata", "embedding", "_is_tainted":
		return true
	default:
		return false
	}
}

// CoreColumnDefs returns the canonical governance columns present on every JaguarBase DuckDB table.
func CoreColumnDefs(embeddingType string) []config.ColumnDef {
	if strings.TrimSpace(embeddingType) == "" {
		embeddingType = DefaultVectorType
	}
	return []config.ColumnDef{
		{Column: "id", Type: "VARCHAR", PrimaryKey: true},
		{Column: "content", Type: "VARCHAR"},
		{Column: "metadata", Type: "JSON"},
		{Column: "embedding", Type: embeddingType},
		{Column: "_is_tainted", Type: "BOOLEAN"},
	}
}

// ResolveEmbeddingType extracts and validates the DuckDB FLOAT[N] type from a table schema,
// falling back to DefaultVectorType when no vector column is declared.
func ResolveEmbeddingType(schema []config.ColumnDef) (string, error) {
	for _, col := range schema {
		if col.Column == "embedding" {
			return resolveDuckDBColumnType(col)
		}
	}
	for _, col := range schema {
		if IsVectorColumn(col) {
			return resolveDuckDBColumnType(col)
		}
	}
	return DefaultVectorType, nil
}

// ExpectedEmbeddingDim extracts the configured vector dimension from a table schema if declared.
func ExpectedEmbeddingDim(schema []config.ColumnDef) int {
	for _, col := range schema {
		if !IsVectorColumn(col) {
			continue
		}
		if col.Dimensions > 0 {
			return col.Dimensions
		}
		upper := strings.ToUpper(strings.TrimSpace(col.Type))
		if m := floatArrayRegex.FindStringSubmatch(upper); len(m) == 2 {
			if dim, err := strconv.Atoi(m[1]); err == nil && dim > 0 {
				return dim
			}
		}
	}
	return 0
}

func composeSQL(parts ...string) string {
	return strings.Join(parts, "")
}

func sanitizeDSNPath(dsn string) (string, error) {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" || trimmed == ":memory:" || strings.HasPrefix(trimmed, ":memory:") || strings.HasPrefix(trimmed, "?") {
		return trimmed, nil
	}
	pathPart := trimmed
	queryPart := ""
	if qIdx := strings.IndexByte(trimmed, '?'); qIdx >= 0 {
		pathPart = trimmed[:qIdx]
		queryPart = trimmed[qIdx:]
	}
	for _, seg := range strings.Split(filepath.ToSlash(pathPart), "/") {
		if seg == ".." {
			return "", fmt.Errorf("invalid duckdb path: directory traversal '..' is forbidden")
		}
	}
	cleanPath := filepath.Clean(pathPart)
	return cleanPath + queryPart, nil
}

type DuckDBEngine struct {
	db *sql.DB
}

func NewDuckDBEngine(ctx context.Context, dsn string) (*DuckDBEngine, error) {
	cleanDSN, err := sanitizeDSNPath(dsn)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open("duckdb", cleanDSN)
	if err != nil {
		return nil, fmt.Errorf("failed to open duckdb: %w", err)
	}

	// Bound CGO / DuckDB connection pool to prevent C++ thread exhaustion under traffic spikes
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(25)
	db.SetConnMaxLifetime(5 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("failed to ping duckdb: %w", err)
	}

	// Bootstrap Vector Search Extension (VSS): try fast LOAD first, fallback to one-time INSTALL
	if _, loadErr := db.ExecContext(ctx, "LOAD vss;"); loadErr != nil {
		vssInstallOnce.Do(func() {
			_, _ = db.ExecContext(ctx, "INSTALL vss;")
		})
		_, _ = db.ExecContext(ctx, "LOAD vss;")
	}

	return &DuckDBEngine{db: db}, nil
}

func (e *DuckDBEngine) Close() error {
	return e.db.Close()
}

func resolveDuckDBColumnType(col config.ColumnDef) (string, error) {
	upper := strings.ToUpper(strings.TrimSpace(col.Type))
	if IsVectorColumn(col) {
		if m := floatArrayRegex.FindStringSubmatch(upper); len(m) == 2 {
			dim, err := strconv.Atoi(m[1])
			if err != nil || dim <= 0 || dim > MaxVectorDimension {
				return "", fmt.Errorf("vector column '%s' requires positive dimensions <= %d", sanitizeEngineLog(col.Column), MaxVectorDimension)
			}
			return fmt.Sprintf("FLOAT[%d]", dim), nil
		}
		if col.Dimensions > 0 && col.Dimensions <= MaxVectorDimension {
			return fmt.Sprintf("FLOAT[%d]", col.Dimensions), nil
		}
		return "", fmt.Errorf("invalid embedding type '%s' for column '%s'", sanitizeEngineLog(col.Type), sanitizeEngineLog(col.Column))
	}

	switch strings.ToLower(strings.TrimSpace(col.Type)) {
	case "integer", "int", "int4", "serial":
		return "INTEGER", nil
	case "bigint", "int8", "bigserial":
		return "BIGINT", nil
	case "float", "float4", "real":
		return "FLOAT", nil
	case "double", "float8", "numeric", "decimal":
		return "DOUBLE", nil
	case "boolean", "bool":
		return "BOOLEAN", nil
	case "json", "jsonb":
		return "JSON", nil
	default:
		return "VARCHAR", nil
	}
}

func findVectorColumn(schema []config.ColumnDef) string {
	for _, col := range schema {
		if col.Column == "embedding" {
			return col.Column
		}
	}
	for _, col := range schema {
		if IsVectorColumn(col) {
			return col.Column
		}
	}
	return "embedding"
}

func (e *DuckDBEngine) InitSchema(ctx context.Context, tableName string, schema []config.ColumnDef) error {
	if err := ValidateSQLIdentifier(tableName); err != nil {
		return err
	}

	var colsBuilder strings.Builder
	for i, col := range schema {
		if err := ValidateSQLIdentifier(col.Column); err != nil {
			return err
		}
		sqlType, err := resolveDuckDBColumnType(col)
		if err != nil {
			return err
		}

		colsBuilder.WriteString(col.Column)
		colsBuilder.WriteString(" ")
		colsBuilder.WriteString(sqlType)
		if col.PrimaryKey {
			colsBuilder.WriteString(" PRIMARY KEY")
		}
		if i < len(schema)-1 {
			colsBuilder.WriteString(", ")
		}
	}

	query := composeSQL("CREATE TABLE IF NOT EXISTS ", tableName, " (", colsBuilder.String(), ");")

	if _, err := e.db.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("failed to initialize dynamic schema: %w", err)
	}
	return nil
}

func (e *DuckDBEngine) InsertBatch(ctx context.Context, tableName string, schema []config.ColumnDef, rows []map[string]any) error {
	if len(rows) == 0 {
		return nil
	}
	if err := ValidateSQLIdentifier(tableName); err != nil {
		return err
	}

	// 1. Build columns and placeholders 100% dynamically based ONLY on the validated schema
	var cols []string
	var placeholders []string
	var pkCol string

	for _, col := range schema {
		if err := ValidateSQLIdentifier(col.Column); err != nil {
			return err
		}
		cols = append(cols, col.Column)
		placeholders = append(placeholders, "?")
		if col.PrimaryKey {
			pkCol = col.Column
		}
	}

	insertVerb := "INSERT INTO"
	if pkCol != "" {
		insertVerb = "INSERT OR REPLACE INTO"
	}

	query := composeSQL(
		insertVerb, " ", tableName,
		" (", strings.Join(cols, ", "), ") VALUES (",
		strings.Join(placeholders, ", "), ")",
	)

	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin tx: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return fmt.Errorf("failed to prepare statement: %w", err)
	}
	defer stmt.Close()

	for _, rowMap := range rows {
		// Allocate space for schema length
		args := make([]any, 0, len(schema))

		for _, col := range schema {
			val := rowMap[col.Column]

			switch v := val.(type) {
			case []float32, []float64:
				// 1. Automatically marshal known numeric slices
				if b, err := json.Marshal(v); err == nil {
					val = string(b)
				}
			default:
				// If the schema says it's a vector, FLOAT array, or JSON column, serialize non-string values.
				colTypeUpper := strings.ToUpper(strings.TrimSpace(col.Type))
				if strings.Contains(colTypeUpper, "VECTOR") || strings.HasPrefix(colTypeUpper, "FLOAT[") || colTypeUpper == "JSON" || colTypeUpper == "JSONB" {
					if _, isStr := val.(string); !isStr && val != nil {
						if b, err := json.Marshal(val); err == nil {
							val = string(b)
						}
					}
				}
			}
			args = append(args, val)
		}

		if _, err := stmt.ExecContext(ctx, args...); err != nil {
			return fmt.Errorf("failed to execute dynamic insert: %w", err)
		}
	}

	return tx.Commit()
}

// DeleteRecord purges a record from the DuckDB vector cache by its primary key.
func (e *DuckDBEngine) DeleteRecord(ctx context.Context, tableName string, pkColumn string, id any) error {
	if pkColumn == "" {
		pkColumn = "id"
	}
	if err := ValidateSQLIdentifier(tableName); err != nil {
		return err
	}
	if err := ValidateSQLIdentifier(pkColumn); err != nil {
		return err
	}

	query := composeSQL("DELETE FROM ", tableName, " WHERE ", pkColumn, " = ?")
	if _, err := e.db.ExecContext(ctx, query, id); err != nil {
		return fmt.Errorf("failed to delete record %v from table %s: %w", id, sanitizeEngineLog(tableName), err)
	}
	return nil
}

func (e *DuckDBEngine) QueryVector(ctx context.Context, tableName string, schema []config.ColumnDef, vectorCol string, queryVector []float32, limit int) ([]map[string]any, error) {
	if err := ValidateSQLIdentifier(tableName); err != nil {
		return nil, err
	}
	if err := ValidateSQLIdentifier(vectorCol); err != nil {
		return nil, err
	}
	if err := ValidateQueryVector(queryVector); err != nil {
		return nil, err
	}

	var cols []string
	for _, col := range schema {
		if err := ValidateSQLIdentifier(col.Column); err != nil {
			return nil, err
		}
		cols = append(cols, col.Column)
	}

	vectorBytes, err := json.Marshal(queryVector)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal query vector: %w", err)
	}

	query := composeSQL(
		"SELECT ", strings.Join(cols, ", "),
		" FROM ", tableName,
		" WHERE _is_tainted = false ORDER BY array_cosine_distance(",
		vectorCol, ", ?::FLOAT[", strconv.Itoa(len(queryVector)),
		"]) ASC LIMIT ", strconv.Itoa(limit),
	)

	dbRows, err := e.db.QueryContext(ctx, query, string(vectorBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to execute vector query: %w", err)
	}
	defer dbRows.Close()

	return e.scanDynamicRows(dbRows)
}

func (e *DuckDBEngine) QueryAllClean(ctx context.Context, tableName string, schema []config.ColumnDef) ([]map[string]any, error) {
	if err := ValidateSQLIdentifier(tableName); err != nil {
		return nil, err
	}
	var cols []string
	for _, col := range schema {
		if err := ValidateSQLIdentifier(col.Column); err != nil {
			return nil, err
		}
		cols = append(cols, col.Column)
	}

	query := composeSQL("SELECT ", strings.Join(cols, ", "), " FROM ", tableName, " WHERE _is_tainted = false")

	dbRows, err := e.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query clean records: %w", err)
	}
	defer dbRows.Close()

	return e.scanDynamicRows(dbRows)
}

func (e *DuckDBEngine) scanDynamicRows(dbRows *sql.Rows) ([]map[string]any, error) {
	columns, err := dbRows.Columns()
	if err != nil {
		return nil, err
	}

	cleanData := make([]map[string]any, 0, 10)

	for dbRows.Next() {
		values := make([]any, len(columns))
		valuePtrs := make([]any, len(columns))
		for i := range values {
			valuePtrs[i] = &values[i]
		}

		if err := dbRows.Scan(valuePtrs...); err != nil {
			return nil, fmt.Errorf("failed to scan dynamic row: %w", err)
		}

		rowMap := make(map[string]any, len(columns))
		for i, colName := range columns {
			switch v := values[i].(type) {
			case []byte:
				rowMap[colName] = string(v)
			case float64:
				if math.IsNaN(v) || math.IsInf(v, 0) {
					rowMap[colName] = 0.0
				} else {
					rowMap[colName] = v
				}
			case float32:
				f64 := float64(v)
				if math.IsNaN(f64) || math.IsInf(f64, 0) {
					rowMap[colName] = float32(0.0)
				} else {
					rowMap[colName] = v
				}
			default:
				rowMap[colName] = v
			}
		}
		cleanData = append(cleanData, rowMap)
	}

	if err := dbRows.Err(); err != nil {
		return nil, fmt.Errorf("row iteration error: %w", err)
	}

	return cleanData, nil
}

// AutoMigrate ensures that all tables mapped in the Manifest exist in DuckDB with both
// unified governance columns and all schema-declared columns before receiving data.
func (e *DuckDBEngine) AutoMigrate(ctx context.Context, manifest *config.Manifest) error {
	type extraCol struct {
		name     string
		duckType string
	}

	for _, src := range manifest.Sources {
		if err := ValidateSQLIdentifier(src.Table); err != nil {
			return err
		}

		// 1. Dynamically read and validate the vector dimension from the manifest
		embeddingType, err := ResolveEmbeddingType(src.Schema)
		if err != nil {
			return fmt.Errorf("invalid embedding definition in table '%s': %w", sanitizeEngineLog(src.Table), err)
		}

		// 2. Preserve unified governance columns and append any additional columns declared in the manifest schema
		coreCols := CoreColumnDefs(embeddingType)
		seen := make(map[string]bool, len(coreCols)+len(src.Schema))
		colDefs := make([]string, 0, len(coreCols)+len(src.Schema))
		for _, core := range coreCols {
			seen[core.Column] = true
			coreType, err := resolveDuckDBColumnType(core)
			if err != nil {
				return err
			}
			def := composeSQL(core.Column, " ", coreType)
			if core.PrimaryKey {
				def = composeSQL(def, " PRIMARY KEY")
			}
			colDefs = append(colDefs, def)
		}
		var extraCols []extraCol
		for _, col := range src.Schema {
			if err := ValidateSQLIdentifier(col.Column); err != nil {
				return err
			}
			if seen[col.Column] {
				continue
			}
			seen[col.Column] = true
			duckType, err := resolveDuckDBColumnType(col)
			if err != nil {
				return err
			}
			colDefs = append(colDefs, composeSQL(col.Column, " ", duckType))
			extraCols = append(extraCols, extraCol{name: col.Column, duckType: duckType})
		}

		// 3. Dynamically build the query using validated table name and column definitions
		query := composeSQL(
			"CREATE TABLE IF NOT EXISTS ", src.Table, " (",
			strings.Join(colDefs, ", "),
			");",
		)

		if _, err := e.db.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("failed to create or verify table %s: %w", sanitizeEngineLog(src.Table), err)
		}

		// Ensure schema evolution on pre-existing DuckDB files adds newly declared manifest columns
		for _, ec := range extraCols {
			alterQuery := composeSQL("ALTER TABLE ", src.Table, " ADD COLUMN IF NOT EXISTS ", ec.name, " ", ec.duckType, ";")
			if _, err := e.db.ExecContext(ctx, alterQuery); err != nil {
				return fmt.Errorf("failed to synchronize column %s on table %s: %w", sanitizeEngineLog(ec.name), sanitizeEngineLog(src.Table), err)
			}
		}

		log.Printf("🛠️ AutoMigrate: Vector table '%s' successfully synchronized in DuckDB (Vector Type: %s, Columns: %d).", sanitizeEngineLog(src.Table), sanitizeEngineLog(embeddingType), len(colDefs))
	}

	return nil
}

// SemanticSearch performs a cosine similarity search on the vector database using the core column set.
func (e *DuckDBEngine) SemanticSearch(ctx context.Context, tableName string, queryVector []float32, limit int) ([]map[string]any, error) {
	return e.SemanticSearchWithSchema(ctx, tableName, nil, queryVector, limit)
}

// SemanticSearchWithSchema performs a cosine similarity search returning all columns declared in schema
// (or the legacy id/content/metadata projection when schema is empty) plus score, always returning a non-nil slice.
func (e *DuckDBEngine) SemanticSearchWithSchema(ctx context.Context, tableName string, schema []config.ColumnDef, queryVector []float32, limit int) ([]map[string]any, error) {
	if err := ValidateSQLIdentifier(tableName); err != nil {
		return nil, err
	}
	if err := ValidateQueryVector(queryVector); err != nil {
		return nil, err
	}

	vectorCol := findVectorColumn(schema)
	if err := ValidateSQLIdentifier(vectorCol); err != nil {
		return nil, err
	}

	var selectCols []string
	if len(schema) > 0 {
		seen := make(map[string]bool, len(schema))
		for _, col := range schema {
			if err := ValidateSQLIdentifier(col.Column); err != nil {
				return nil, err
			}
			if col.Column == "score" || seen[col.Column] {
				continue
			}
			seen[col.Column] = true
			selectCols = append(selectCols, col.Column)
		}
	}
	if len(selectCols) == 0 {
		selectCols = []string{"id", "content", "metadata"}
	}

	vecBytes, err := json.Marshal(queryVector)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize query vector: %w", err)
	}
	vecStr := string(vecBytes)

	query := composeSQL(
		"SELECT ", strings.Join(selectCols, ", "),
		", array_cosine_similarity(", vectorCol, ", ?::FLOAT[",
		strconv.Itoa(len(queryVector)),
		"]) as score FROM ", tableName,
		" WHERE _is_tainted = false ORDER BY score DESC LIMIT ?;",
	)

	rows, err := e.db.QueryContext(ctx, query, vecStr, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to execute vector search: %w", err)
	}
	defer rows.Close()

	return e.scanDynamicRows(rows)
}

// GetMaxID retrieves the highest numeric ID currently stored in the table.
// This is critical for resuming the Historical Backfill (Initial Sync) without duplicating vectors.
func (d *DuckDBEngine) GetMaxID(ctx context.Context, tableName string, pkColumn string) int {
	if ValidateSQLIdentifier(tableName) != nil || ValidateSQLIdentifier(pkColumn) != nil {
		return 0
	}

	query := composeSQL("SELECT MAX(CAST(", pkColumn, " AS BIGINT)) FROM ", tableName)

	var maxID sql.NullInt64
	err := d.db.QueryRowContext(ctx, query).Scan(&maxID)

	if err != nil || !maxID.Valid {
		return 0
	}

	return int(maxID.Int64)
}

// InitMetadata ensures internal metadata table exists for durable checkpointing.
func (d *DuckDBEngine) InitMetadata(ctx context.Context) error {
	query := `CREATE TABLE IF NOT EXISTS _jaguarbase_metadata (
		key VARCHAR PRIMARY KEY,
		value VARCHAR
	);`
	_, err := d.db.ExecContext(ctx, query)
	return err
}

// GetStringCheckpoint retrieves an arbitrary checkpoint string (supporting integer, UUID, or string cursors).
func (d *DuckDBEngine) GetStringCheckpoint(ctx context.Context, key string) (string, error) {
	if err := d.InitMetadata(ctx); err != nil {
		return "", err
	}
	var valStr string
	query := `SELECT value FROM _jaguarbase_metadata WHERE key = ?`
	err := d.db.QueryRowContext(ctx, query, key).Scan(&valStr)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return valStr, nil
}

// SetStringCheckpoint atomically persists an arbitrary checkpoint string.
func (d *DuckDBEngine) SetStringCheckpoint(ctx context.Context, key string, checkpoint string) error {
	if err := d.InitMetadata(ctx); err != nil {
		return err
	}
	query := `INSERT OR REPLACE INTO _jaguarbase_metadata (key, value) VALUES (?, ?)`
	_, err := d.db.ExecContext(ctx, query, key, checkpoint)
	return err
}

// GetCheckpoint retrieves an isolated ingestion checkpoint without interference from real-time events.
func (d *DuckDBEngine) GetCheckpoint(ctx context.Context, key string) (int, error) {
	valStr, err := d.GetStringCheckpoint(ctx, key)
	if err != nil || valStr == "" {
		return 0, err
	}
	var id int
	if _, err := fmt.Sscanf(valStr, "%d", &id); err != nil {
		return 0, nil
	}
	return id, nil
}

// SetCheckpoint atomically persists an ingestion checkpoint in the isolated metadata store.
func (d *DuckDBEngine) SetCheckpoint(ctx context.Context, key string, checkpoint int) error {
	return d.SetStringCheckpoint(ctx, key, fmt.Sprintf("%d", checkpoint))
}
