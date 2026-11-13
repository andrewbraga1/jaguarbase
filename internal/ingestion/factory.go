package ingestion

import (
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/andrewbraga1/jaguarbase/internal/config"
	// pq driver is required for sql.Open to recognize the "postgres" dialect.
	_ "github.com/lib/pq"
)

// NewAdapter is a convenience factory for single-table usage.
func NewAdapter(dsn string, tableName string) (DataSource, error) {
	return NewAdapterForSource(dsn, config.SourceDef{
		Table: tableName,
		Schema: []config.ColumnDef{
			{Column: "id", PrimaryKey: true},
		},
	})
}

// NewAdapterForSource is a Factory that returns the correct DataSource implementation
// dynamically configured for a specific SourceDef, honoring primary keys and content columns.
func NewAdapterForSource(dsn string, src config.SourceDef) (DataSource, error) {
	parsedURL, err := url.Parse(dsn)
	if err != nil {
		return nil, fmt.Errorf("invalid DSN format: %w", err)
	}

	scheme := strings.ToLower(parsedURL.Scheme)

	switch scheme {
	case "postgres", "postgresql":
		// 1. Establish the connection pool using the standard Go database/sql driver
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			return nil, fmt.Errorf("failed to open postgres connection: %w", err)
		}

		// Defense-in-depth: Bound database connection pool against descriptor and thread exhaustion
		db.SetMaxOpenConns(25)
		db.SetMaxIdleConns(25)
		db.SetConnMaxLifetime(5 * time.Minute)

		if err := db.Ping(); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("failed to ping postgres: %w", err)
		}

		// 2. Define the CDC listener channel dynamically based strictly on the table name.
		channel := fmt.Sprintf("new_%s", src.Table)

		// 3. Return the fully initialized adapter that complies with the DataSource interface
		return NewPostgresAdapter(db, dsn, channel, src.Table, src.GetPrimaryKeyColumn(), src.ContentColumn), nil

	case "mysql":
		return nil, fmt.Errorf("mysql adapter is planned but not implemented yet")

	case "mongodb":
		return nil, fmt.Errorf("mongodb adapter is planned but not implemented yet")

	default:
		return nil, fmt.Errorf("unsupported database scheme: %s", scheme)
	}
}
