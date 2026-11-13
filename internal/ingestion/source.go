package ingestion

import "context"

// RawRecord represents an agnostic data row fetched from any transactional source.
// Used primarily for real-time events captured via Watch.
type RawRecord struct {
	ID        string
	Content   string
	Metadata  string // JSON payload for dynamic columns (CPF, status, dates)
	Table     string // The source table name for dynamic routing
	IsDeleted bool   // True if the record was removed in the primary system of record (tombstone)
}

// DataSource defines the contract for any external database adapter.
// It guarantees support for both historical backfilling and real-time streaming.
type DataSource interface {
	// FetchBatch retrieves a chunk of historical records for initial sync.
	// It accepts lastCursor as any (int, int64, string, or UUID) to support arbitrary primary key contracts.
	FetchBatch(ctx context.Context, tableName string, columns []string, pkColumn string, lastCursor any, limit int) ([]map[string]any, error)

	// Watch starts the real-time event listener (e.g., LISTEN/NOTIFY or CDC).
	Watch(ctx context.Context, events chan<- RawRecord) error

	// Close gracefully terminates the adapter connection.
	Close() error
}

// ReadyNotifier is an optional interface implemented by DataSources to signal when
// their real-time listener is fully active and confirmed subscribed to the stream.
type ReadyNotifier interface {
	Ready() <-chan struct{}
}

// ReconnectionNotifier is an optional interface implemented by DataSources to signal when
// the connection was re-established after a transient disconnection, enabling reconciliation.
type ReconnectionNotifier interface {
	Reconnected() <-chan struct{}
}
