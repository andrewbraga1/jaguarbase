package ingestion

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/andrewbraga1/jaguarbase/internal/engine"
	"github.com/lib/pq"
)

// ErrRecordNotFound is a sentinel error indicating that a record does not exist in the source table.
var ErrRecordNotFound = errors.New("record not found")

// PostgresAdapter connects to PostgreSQL and listens for real-time events.
type PostgresAdapter struct {
	db          *sql.DB
	connStr     string
	channel     string
	tableName   string
	pkColumn    string
	contentCol  string
	listener    *pq.Listener
	ready       chan struct{}
	reconnected chan struct{}
}

// NewPostgresAdapter initializes a new adapter with primary key and content column awareness.
func NewPostgresAdapter(db *sql.DB, connStr, channel, tableName string, pkColumn, contentColumn string) *PostgresAdapter {
	if pkColumn == "" {
		pkColumn = "id"
	}
	if contentColumn == "" {
		contentColumn = "content"
	}
	return &PostgresAdapter{
		db:          db,
		connStr:     connStr,
		channel:     channel,
		tableName:   tableName,
		pkColumn:    pkColumn,
		contentCol:  contentColumn,
		ready:       make(chan struct{}),
		reconnected: make(chan struct{}, 1),
	}
}

// Ready returns a channel that closes when the LISTEN subscription is confirmed active.
func (p *PostgresAdapter) Ready() <-chan struct{} {
	return p.ready
}

// Reconnected returns a channel that signals whenever the listener successfully re-establishes connection.
func (p *PostgresAdapter) Reconnected() <-chan struct{} {
	return p.reconnected
}

// Watch listens to the Postgres NOTIFY channel and fetches full records dynamically.
func (p *PostgresAdapter) Watch(ctx context.Context, events chan<- RawRecord) error {
	reportProblem := func(ev pq.ListenerEventType, err error) {
		if err != nil {
			log.Printf("⚠️ [Postgres Adapter] Listener error on table '%s': %v", sanitizeLog(p.tableName), err)
		}
		if ev == pq.ListenerEventReconnected {
			log.Printf("🔄 [Postgres Adapter] Listener reconnected to table '%s'. Emitting reconciliation signal...", sanitizeLog(p.tableName))
			select {
			case p.reconnected <- struct{}{}:
			default:
			}
		}
	}

	p.listener = pq.NewListener(p.connStr, 10*time.Second, time.Minute, reportProblem)
	if err := p.listener.Listen(p.channel); err != nil {
		return fmt.Errorf("failed to listen on channel %s: %w", p.channel, err)
	}

	// Confirm that the LISTEN command is active on Postgres
	select {
	case <-p.ready:
	default:
		close(p.ready)
	}

	log.Printf("🎧 Postgres Adapter: Listening for '%s' on table '%s' via LISTEN/NOTIFY...", sanitizeLog(p.channel), sanitizeLog(p.tableName))

	for {
		select {
		case <-ctx.Done():
			return nil
		case notification := <-p.listener.Notify:
			if notification == nil {
				continue
			}

			// notification.Extra contains the Record ID emitted by the trigger
			recordID := notification.Extra
			cleanRecordID := sanitizeLog(recordID)
			record, err := p.fetchRecordDynamic(ctx, recordID)
			if err != nil {
				// JB-02: Only emit tombstone when the record is strictly confirmed missing (ErrRecordNotFound)
				// Transient query errors, network timeouts, or iteration errors must NOT delete the record!
				if errors.Is(err, ErrRecordNotFound) {
					log.Printf("🗑️ [Postgres Adapter] Record %s confirmed deleted in PostgreSQL; propagating tombstone to vector cache.", cleanRecordID)
					events <- RawRecord{
						ID:        recordID,
						Table:     p.tableName,
						IsDeleted: true,
					}
					continue
				}
				log.Printf("❌ [Postgres Adapter] Failed to fetch record %s (transient query error, NOT tombstone): %v", cleanRecordID, err)
				continue
			}

			events <- *record
		}
	}
}

// fetchRecordDynamic queries the record and routes columns dynamically.
func (p *PostgresAdapter) fetchRecordDynamic(ctx context.Context, recordID string) (*RawRecord, error) {
	cleanRecordID := sanitizeLog(recordID)
	pkCol := p.pkColumn
	if pkCol == "" {
		pkCol = "id"
	}
	if err := engine.ValidateSQLIdentifier(p.tableName); err != nil {
		return nil, err
	}
	if err := engine.ValidateSQLIdentifier(pkCol); err != nil {
		return nil, err
	}

	query := strings.Join([]string{"SELECT * FROM ", p.tableName, " WHERE ", pkCol, " = $1"}, "")
	rows, err := p.db.QueryContext(ctx, query, recordID)
	if err != nil {
		return nil, fmt.Errorf("failed to query record %s: %w", cleanRecordID, err)
	}
	defer rows.Close()

	if !rows.Next() {
		// JB-02: Guard against error during row iteration before concluding absence
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iteration error while checking record %s: %w", cleanRecordID, err)
		}
		return nil, ErrRecordNotFound
	}

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	// Prepare dynamic memory pointers to receive arbitrary column data
	values := make([]interface{}, len(cols))
	valuePtrs := make([]interface{}, len(cols))
	for i := range cols {
		valuePtrs[i] = &values[i]
	}

	if err := rows.Scan(valuePtrs...); err != nil {
		return nil, err
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error during row scan for record %s: %w", cleanRecordID, err)
	}

	var id, content string
	metaMap := make(map[string]interface{})

	// Route core fields and encapsulate the rest into the metadata map
	for i, colName := range cols {
		val := values[i]
		if val == nil {
			continue // Skip nulls
		}

		// Postgres driver often returns strings as []byte; convert them safely
		var finalVal interface{}
		if b, ok := val.([]byte); ok {
			finalVal = string(b)
		} else {
			finalVal = val
		}

		// Dynamic PK mapping: support arbitrary primary key column names (JB-03)
		if colName == pkCol || (pkCol == "id" && colName == "id") {
			id = fmt.Sprintf("%v", finalVal)
		}
		// Dynamic content mapping: prioritize configured content column
		if colName == p.contentCol || colName == "message" || colName == "content" {
			if content == "" || colName == p.contentCol {
				content = fmt.Sprintf("%v", finalVal)
			}
		}
		// Retain all raw fields in metaMap to prevent dynamic schema dropping
		metaMap[colName] = finalVal
	}

	metaBytes, err := json.Marshal(metaMap)
	if err != nil {
		return nil, fmt.Errorf("failed to generate metadata JSON: %w", err)
	}

	return &RawRecord{
		ID:       id,
		Content:  content,
		Metadata: string(metaBytes),
		Table:    p.tableName,
	}, nil
}

// Close gracefully shuts down the listener.
func (p *PostgresAdapter) Close() error {
	if p.listener != nil {
		return p.listener.Close()
	}
	return nil
}

// FetchBatch performs a dynamic fetch for historical records (Backfill).
// It queries the database using agnostic mapping and returns a slice of generic maps,
// completely decoupling the Ingestion pipeline from the physical schema and supporting arbitrary PK types.
func (p *PostgresAdapter) FetchBatch(ctx context.Context, tableName string, columns []string, pkColumn string, lastCursor any, limit int) ([]map[string]any, error) {
	if len(columns) == 0 {
		return nil, fmt.Errorf("no columns provided for dynamic fetch")
	}
	if err := engine.ValidateSQLIdentifier(tableName); err != nil {
		return nil, err
	}
	if err := engine.ValidateSQLIdentifier(pkColumn); err != nil {
		return nil, err
	}
	for _, col := range columns {
		if err := engine.ValidateSQLIdentifier(col); err != nil {
			return nil, err
		}
	}

	var query string
	var args []any

	// Support both initial fetch (cursor zero/nil/empty) and continuation cursor across types (int, string, uuid)
	isInitial := false
	if lastCursor == nil {
		isInitial = true
	} else {
		switch v := lastCursor.(type) {
		case int:
			isInitial = (v <= 0)
		case int64:
			isInitial = (v <= 0)
		case string:
			isInitial = (v == "" || v == "0")
		}
	}

	colList := strings.Join(columns, ", ")
	if isInitial {
		query = strings.Join([]string{"SELECT ", colList, " FROM ", tableName, " ORDER BY ", pkColumn, " ASC LIMIT $1"}, "")
		args = []any{limit}
	} else {
		query = strings.Join([]string{"SELECT ", colList, " FROM ", tableName, " WHERE ", pkColumn, " > $1 ORDER BY ", pkColumn, " ASC LIMIT $2"}, "")
		args = []any{lastCursor, limit}
	}

	rows, err := p.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch historical records from table '%s': %w", tableName, err)
	}
	defer rows.Close()

	var results []map[string]any
	for rows.Next() {
		// Allocate slice of empty interfaces and their pointers to scan unknown columns
		values := make([]any, len(columns))
		valuePtrs := make([]any, len(columns))
		for i := range columns {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		// Map column names back to their scanned values
		rowMap := make(map[string]any, len(columns))
		for i, col := range columns {
			val := values[i]
			// Ensure bytes are converted to strings if returned as such by the driver
			if b, ok := val.([]byte); ok {
				rowMap[col] = string(b)
			} else {
				rowMap[col] = val
			}
		}

		results = append(results, rowMap)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error during row iteration: %w", err)
	}

	return results, nil
}
