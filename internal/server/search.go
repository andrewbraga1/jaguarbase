package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/andrewbraga1/jaguarbase/internal/config"
	"github.com/andrewbraga1/jaguarbase/internal/engine"
)

const (
	// DefaultSearchLimit is used when callers omit or pass a non-positive search limit.
	DefaultSearchLimit = 10
	// MaxSearchLimit bounds per-query vector results to protect server memory and latency.
	MaxSearchLimit = 1000
)

var (
	// ErrInvalidQueryParam indicates malformed or out-of-bounds query arguments.
	ErrInvalidQueryParam = errors.New("invalid query parameter")
	// ErrTableNotFound indicates the requested table is absent from the active manifest.
	ErrTableNotFound = errors.New("table not found in manifest")
)

// VectorSearcher defines the minimal storage contract required by transport servers (DIP/ISP).
type VectorSearcher interface {
	SemanticSearchWithSchema(ctx context.Context, tableName string, schema []config.ColumnDef, queryVector []float32, limit int) ([]map[string]any, error)
}

// NormalizeSearchLimit clamps requested search limits to [1, MaxSearchLimit], defaulting to DefaultSearchLimit.
func NormalizeSearchLimit(limit int) int {
	if limit <= 0 || limit > MaxSearchLimit {
		return DefaultSearchLimit
	}
	return limit
}

// executeVectorSearch centralizes query vector validation, manifest schema lookup,
// dimension verification, storage execution, and canonical non-nil empty slice normalization.
func executeVectorSearch(
	ctx context.Context,
	db VectorSearcher,
	manifest *config.Manifest,
	tableName string,
	queryVector []float32,
	limit int,
) ([]map[string]any, error) {
	if db == nil {
		return nil, fmt.Errorf("vector search engine is not initialized")
	}
	if err := engine.ValidateQueryVector(queryVector); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidQueryParam, err)
	}

	src, ok := manifest.FindSource(tableName)
	if !ok || len(src.Schema) == 0 {
		return nil, fmt.Errorf("%w: table '%s' not found in manifest", ErrTableNotFound, tableName)
	}

	if expectedDim := engine.ExpectedEmbeddingDim(src.Schema); expectedDim > 0 && len(queryVector) != expectedDim {
		return nil, fmt.Errorf("%w: query_vector dimension mismatch (got %d, expected %d)", ErrInvalidQueryParam, len(queryVector), expectedDim)
	}

	records, err := db.SemanticSearchWithSchema(ctx, tableName, src.Schema, queryVector, NormalizeSearchLimit(limit))
	if err != nil {
		return nil, err
	}
	if records == nil {
		records = make([]map[string]any, 0)
	}
	return records, nil
}
