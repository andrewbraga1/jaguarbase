package main

import (
	"context"
	"testing"
	"time"
)

func TestStartIngestionRuntime_ConditionalRedisVault(t *testing.T) {
	t.Run("Bypasses Redis Vault in Query-Only Edge Mode when JAGUARBASE_DB_PLUGGED is empty", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		// Unreachable Redis address must NOT fail when no upstream DB is plugged
		cleanup, err := startIngestionRuntime(ctx, nil, nil, "", "redis://127.0.0.1:1", "")
		if err != nil {
			t.Fatalf("Expected Query-Only mode to succeed without Redis, got error: %v", err)
		}
		if cleanup == nil {
			t.Fatalf("Expected non-nil cleanup function")
		}
		cleanup()
	})

	t.Run("Fails closed when JAGUARBASE_DB_PLUGGED is set and Redis Vault is unreachable", func(t *testing.T) {
		t.Setenv("JAGUARBASE_HMAC_SECRET", "test-hmac-secret")
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()

		_, err := startIngestionRuntime(ctx, nil, nil, "postgres://localhost:5432/app", "redis://127.0.0.1:1", "")
		if err == nil {
			t.Fatalf("Expected Fail-Closed error when ingestion is active and Redis Vault is unreachable")
		}
	})
}
