package config_test

import (
	"os"
	"testing"

	"github.com/andrewbraga1/jaguarbase/internal/config"
)

func TestLoadManifest(t *testing.T) {
	// Create a temporary valid yaml file for testing
	validYAML := `
version: "1.0"
sources:
  - name: "test_db"
    type: "postgres"
    table: "users"
    schema:
      - column: "id"
        type: "string"
        primary_key: true
      - column: "cpf"
        type: "string"
        governance: "pii_vault"
`
	tmpFile, err := os.CreateTemp("", "jaguardb_test_*.yaml")
	if err != nil {
		t.Fatalf("Failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.Write([]byte(validYAML)); err != nil {
		t.Fatalf("Failed to write temp file: %v", err)
	}
	tmpFile.Close()

	t.Run("Successfully loads valid manifest", func(t *testing.T) {
		manifest, err := config.LoadManifest(tmpFile.Name())
		if err != nil {
			t.Fatalf("Expected no error, got: %v", err)
		}

		if manifest.Version != "1.0" {
			t.Errorf("Expected version 1.0, got %s", manifest.Version)
		}
		if len(manifest.Sources) != 1 {
			t.Fatalf("Expected 1 source, got %d", len(manifest.Sources))
		}

		source := manifest.Sources[0]
		if source.Name != "test_db" || source.Table != "users" {
			t.Errorf("Source mapping failed")
		}
		if source.Schema[1].Governance != "pii_vault" {
			t.Errorf("Expected pii_vault governance, got %s", source.Schema[1].Governance)
		}
	})

	t.Run("Fails gracefully on missing file", func(t *testing.T) {
		_, err := config.LoadManifest("non_existent_file.yaml")
		if err == nil {
			t.Errorf("Expected error for missing file, got nil")
		}
	})

	t.Run("Fails gracefully on invalid YAML content", func(t *testing.T) {
		badFile, _ := os.CreateTemp("", "bad_*.yaml")
		defer os.Remove(badFile.Name())
		badFile.Write([]byte(`version: "1.0" \n sources: [invalid_yaml_format`))
		badFile.Close()

		_, err := config.LoadManifest(badFile.Name())
		if err == nil {
			t.Errorf("Expected error for invalid yaml, got nil")
		}
	})

	t.Run("Fail-Closed: Rejects manifest when content_column is missing from schema", func(t *testing.T) {
		missingContentYAML := `
version: "1.0"
sources:
  - name: "test_db"
    type: "postgres"
    table: "users"
    content_column: "unmapped_body"
    schema:
      - column: "id"
        type: "string"
        primary_key: true
      - column: "cpf"
        type: "string"
`
		tmp, _ := os.CreateTemp("", "missing_content_*.yaml")
		defer os.Remove(tmp.Name())
		tmp.Write([]byte(missingContentYAML))
		tmp.Close()

		_, err := config.LoadManifest(tmp.Name())
		if err == nil {
			t.Fatalf("Expected Fail-Closed error when content_column is not defined in schema, got nil")
		}
	})

	t.Run("Fail-Closed: Rejects manifest without primary key", func(t *testing.T) {
		noPKYAML := `
version: "1.0"
sources:
  - name: "test_db"
    type: "postgres"
    table: "logs"
    schema:
      - column: "message"
        type: "string"
`
		tmp, _ := os.CreateTemp("", "no_pk_*.yaml")
		defer os.Remove(tmp.Name())
		tmp.Write([]byte(noPKYAML))
		tmp.Close()

		_, err := config.LoadManifest(tmp.Name())
		if err == nil {
			t.Fatalf("Expected Fail-Closed error when no primary key is defined, got nil")
		}
	})

	t.Run("Fail-Closed: Rejects manifest exceeding maximum allowed size", func(t *testing.T) {
		tmp, err := os.CreateTemp("", "oversized_manifest_*.yaml")
		if err != nil {
			t.Fatalf("Failed to create temp file: %v", err)
		}
		defer os.Remove(tmp.Name())

		// Write MaxManifestSizeBytes + 1 byte
		oversized := make([]byte, config.MaxManifestSizeBytes+1)
		for i := range oversized {
			oversized[i] = '#'
		}
		if _, err := tmp.Write(oversized); err != nil {
			t.Fatalf("Failed to write oversized manifest: %v", err)
		}
		tmp.Close()

		_, err = config.LoadManifest(tmp.Name())
		if err == nil {
			t.Fatalf("Expected Fail-Closed error on oversized manifest, got nil")
		}
	})

	t.Run("Parses and bounds security.mcp_max_payload_bytes", func(t *testing.T) {
		customPayloadYAML := `
version: "1.0"
security:
  mcp_in_flight_limit: 50
  mcp_max_payload_bytes: 262144
sources:
  - name: "generic_src"
    type: "postgres"
    table: "records"
    schema:
      - column: "id"
        type: "string"
        primary_key: true
`
		tmp, _ := os.CreateTemp("", "payload_limit_*.yaml")
		defer os.Remove(tmp.Name())
		tmp.Write([]byte(customPayloadYAML))
		tmp.Close()

		m, err := config.LoadManifest(tmp.Name())
		if err != nil {
			t.Fatalf("Expected valid manifest with custom mcp_max_payload_bytes, got: %v", err)
		}
		if m.Security.MCPMaxPayloadBytes != 262144 {
			t.Fatalf("Expected mcp_max_payload_bytes=262144, got %d", m.Security.MCPMaxPayloadBytes)
		}

		invalidPayloadYAML := `
version: "1.0"
security:
  mcp_max_payload_bytes: 99999999
sources:
  - name: "generic_src"
    type: "postgres"
    table: "records"
    schema:
      - column: "id"
        type: "string"
        primary_key: true
`
		tmpBad, _ := os.CreateTemp("", "payload_limit_bad_*.yaml")
		defer os.Remove(tmpBad.Name())
		tmpBad.Write([]byte(invalidPayloadYAML))
		tmpBad.Close()

		if _, err := config.LoadManifest(tmpBad.Name()); err == nil {
			t.Fatalf("Expected Fail-Closed error when mcp_max_payload_bytes exceeds ceiling")
		}

		negInFlightYAML := `
version: "1.0"
security:
  mcp_in_flight_limit: -1
sources:
  - name: "generic_src"
    type: "postgres"
    table: "records"
    schema:
      - column: "id"
        type: "string"
        primary_key: true
`
		tmpNeg, _ := os.CreateTemp("", "inflight_neg_*.yaml")
		defer os.Remove(tmpNeg.Name())
		tmpNeg.Write([]byte(negInFlightYAML))
		tmpNeg.Close()

		if _, err := config.LoadManifest(tmpNeg.Name()); err == nil {
			t.Fatalf("Expected Fail-Closed error when mcp_in_flight_limit is negative")
		}

		if _, ok := m.FindSource("records"); !ok {
			t.Fatalf("Expected FindSource('records') to match")
		}
		if _, ok := m.FindSource("missing"); ok {
			t.Fatalf("Expected FindSource('missing') to return false")
		}
		var nilManifest *config.Manifest
		if _, ok := nilManifest.FindSource("records"); ok {
			t.Fatalf("Expected nil Manifest.FindSource to return false safely")
		}
	})
}
