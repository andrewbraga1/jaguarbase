package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var identifierRegex = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// MaxManifestSizeBytes defines the upper bound for manifest YAML files (1 MB).
const MaxManifestSizeBytes = 1 << 20

// DefaultMCPInFlightLimit defines the default concurrent MCP request cap when unset in manifest.
const DefaultMCPInFlightLimit int32 = 100

// DefaultMCPMaxPayloadBytes defines the default JSON-RPC payload cap (128 KB) when unset in manifest.
const DefaultMCPMaxPayloadBytes = 128 << 10

// MaxAllowedMCPPayloadBytes defines the hard safety ceiling for manifest-configured MCP payloads (4 MB).
const MaxAllowedMCPPayloadBytes = 4 << 20

// ColumnDef defines the governance rules and types for a specific column.
type ColumnDef struct {
	Column     string `yaml:"column"`
	Type       string `yaml:"type"`
	Dimensions int    `yaml:"dimensions,omitempty"` // Used exclusively for 'vector' types (e.g., 1536)
	Governance string `yaml:"governance"`
	PrimaryKey bool   `yaml:"primary_key,omitempty"`
	Virtual    bool   `yaml:"virtual,omitempty"`
}

// SourceDef represents a data source (e.g., a PostgreSQL table).
type SourceDef struct {
	Name          string      `yaml:"name"`
	Type          string      `yaml:"type"`
	Table         string      `yaml:"table"`
	ContentColumn string      `yaml:"content_column"`
	LLMModel      string      `yaml:"llm_model,omitempty"`
	Schema        []ColumnDef `yaml:"schema"`
}

// GetPrimaryKeyColumn returns the designated primary key column name, defaulting to "id".
func (s SourceDef) GetPrimaryKeyColumn() string {
	for _, col := range s.Schema {
		if col.PrimaryKey {
			return col.Column
		}
	}
	for _, col := range s.Schema {
		if col.Column == "id" {
			return col.Column
		}
	}
	return "id"
}

// GetPrimaryKeyType returns the normalized lowercase data type of the primary key.
func (s SourceDef) GetPrimaryKeyType() string {
	pkCol := s.GetPrimaryKeyColumn()
	for _, col := range s.Schema {
		if col.Column == pkCol {
			return strings.ToLower(strings.TrimSpace(col.Type))
		}
	}
	return "int"
}

// IsPrimaryKeyNumeric returns true if the primary key column is an integer or serial type.
func (s SourceDef) IsPrimaryKeyNumeric() bool {
	t := s.GetPrimaryKeyType()
	return t == "int" || t == "int4" || t == "int8" || t == "bigint" || t == "serial" || t == "bigserial" || t == "integer"
}

// Manifest represents the entire jaguardb.yaml configuration.
type Manifest struct {
	Version  string      `yaml:"version" json:"version"`
	Sources  []SourceDef `yaml:"sources" json:"sources"`
	Security SecurityDef `yaml:"security" json:"security"`
}

// FindSource returns the SourceDef matching tableName if declared in the manifest.
func (m *Manifest) FindSource(tableName string) (SourceDef, bool) {
	if m == nil {
		return SourceDef{}, false
	}
	for _, src := range m.Sources {
		if src.Table == tableName {
			return src, true
		}
	}
	return SourceDef{}, false
}

// SecurityDef defines Edge and API security parameters.
type SecurityDef struct {
	MCPInFlightLimit   int32 `yaml:"mcp_in_flight_limit" json:"mcp_in_flight_limit"`
	MCPMaxPayloadBytes int64 `yaml:"mcp_max_payload_bytes,omitempty" json:"mcp_max_payload_bytes,omitempty"`
}

// LoadManifest reads and parses the YAML configuration file with bounded size protection.
func LoadManifest(path string) (*Manifest, error) {
	cleanPath := filepath.Clean(path)
	file, err := os.Open(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open manifest file: %w", err)
	}
	defer file.Close()

	// Defense-in-depth: Bound manifest parsing memory with +1 byte overflow detection
	limitedReader := io.LimitReader(file, MaxManifestSizeBytes+1)
	data, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, fmt.Errorf("failed to read manifest file: %w", err)
	}
	if len(data) > MaxManifestSizeBytes {
		return nil, fmt.Errorf("manifest file exceeds maximum allowed size (%d bytes): fail-closed", MaxManifestSizeBytes)
	}

	var manifest Manifest
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("failed to parse manifest yaml: %w", err)
	}

	// Fail-Closed: Basic validation at boot time
	if manifest.Version == "" {
		return nil, fmt.Errorf("invalid manifest: missing version")
	}
	if len(manifest.Sources) == 0 {
		return nil, fmt.Errorf("invalid manifest: no sources defined")
	}
	if manifest.Security.MCPInFlightLimit < 0 {
		return nil, fmt.Errorf("invalid manifest: security.mcp_in_flight_limit (%d) cannot be negative", manifest.Security.MCPInFlightLimit)
	}
	if manifest.Security.MCPMaxPayloadBytes < 0 || manifest.Security.MCPMaxPayloadBytes > MaxAllowedMCPPayloadBytes {
		return nil, fmt.Errorf("invalid manifest: security.mcp_max_payload_bytes (%d) must be between 0 and %d", manifest.Security.MCPMaxPayloadBytes, MaxAllowedMCPPayloadBytes)
	}

	// Validate SQL identifier safety, content column existence, and primary keys (Fail-Closed)
	for _, src := range manifest.Sources {
		if !identifierRegex.MatchString(src.Table) {
			return nil, fmt.Errorf("invalid table name '%s': must match ^[a-zA-Z_][a-zA-Z0-9_]*$", src.Table)
		}

		var hasPK bool
		var foundContentCol bool
		targetContentCol := src.ContentColumn
		if targetContentCol == "" {
			targetContentCol = "content"
		}

		for _, col := range src.Schema {
			if !identifierRegex.MatchString(col.Column) {
				return nil, fmt.Errorf("invalid column name '%s' in table '%s': must match ^[a-zA-Z_][a-zA-Z0-9_]*$", col.Column, src.Table)
			}
			if col.PrimaryKey || col.Column == "id" {
				hasPK = true
			}
			if col.Column == targetContentCol {
				foundContentCol = true
			}
		}

		if !hasPK {
			return nil, fmt.Errorf("invalid manifest: table '%s' must define at least one primary key", src.Table)
		}

		// Validate that the primary key type is supported by the ingestion pipeline
		pkType := src.GetPrimaryKeyType()
		switch pkType {
		case "int", "int4", "int8", "bigint", "serial", "bigserial", "integer", "string", "uuid", "varchar", "text":
			// Supported PK types
		default:
			return nil, fmt.Errorf("invalid manifest: unsupported primary key type '%s' for column '%s' in table '%s' (supported: integer, bigint, serial, string, uuid, varchar, text)", pkType, src.GetPrimaryKeyColumn(), src.Table)
		}

		// Ensure content column is explicitly declared in schema for fail-closed governance
		if src.ContentColumn != "" && !foundContentCol {
			return nil, fmt.Errorf("invalid manifest: content_column '%s' in table '%s' is not defined in schema", src.ContentColumn, src.Table)
		}
	}

	return &manifest, nil
}
