package ingestion

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/andrewbraga1/jaguarbase/internal/ai"
	"github.com/andrewbraga1/jaguarbase/internal/config"
	"github.com/andrewbraga1/jaguarbase/internal/dynamic"
	"github.com/andrewbraga1/jaguarbase/internal/engine"
)

// sanitizeLog strips CRLF characters from string inputs to prevent log injection vulnerabilities.
func sanitizeLog(val string) string {
	return strings.ReplaceAll(strings.ReplaceAll(val, "\n", ""), "\r", "")
}

// Pipeline orchestrates the agnostic flow of data from raw sources to the vector engine,
// enforcing Zero-Trust governance (PII masking, taint checking) at the edge.
type Pipeline struct {
	source      DataSource
	duckDB      *engine.DuckDBEngine
	manifest    *config.Manifest
	sourceDef   config.SourceDef
	embedder    ai.Embedder
	processor   *dynamic.Processor
	failedMu    sync.Mutex
	failedQueue []RawRecord
	reconcileCh chan struct{}
}

// NewPipeline initializes the agnostic ingestion worker using the first source in manifest.
func NewPipeline(source DataSource, duckDB *engine.DuckDBEngine, manifest *config.Manifest, embedder ai.Embedder, processor *dynamic.Processor) *Pipeline {
	var srcDef config.SourceDef
	if manifest != nil && len(manifest.Sources) > 0 {
		srcDef = manifest.Sources[0]
	}
	return NewPipelineForSource(source, duckDB, manifest, srcDef, embedder, processor)
}

// NewPipelineForSource initializes an agnostic ingestion worker bound to a specific table SourceDef (JB-04).
func NewPipelineForSource(source DataSource, duckDB *engine.DuckDBEngine, manifest *config.Manifest, srcDef config.SourceDef, embedder ai.Embedder, processor *dynamic.Processor) *Pipeline {
	return &Pipeline{
		source:      source,
		duckDB:      duckDB,
		manifest:    manifest,
		sourceDef:   srcDef,
		embedder:    embedder,
		processor:   processor,
		failedQueue: make([]RawRecord, 0),
		reconcileCh: make(chan struct{}, 10),
	}
}

// Start begins processing events asynchronously from the configured data source.
// It starts the real-time event watcher first to avoid event loss during backfill,
// runs the historical backfill, and processes incoming events with idempotent upsert.
func (p *Pipeline) Start(ctx context.Context) {
	tableName := p.sourceDef.Table
	if tableName == "" && p.manifest != nil && len(p.manifest.Sources) > 0 {
		tableName = p.manifest.Sources[0].Table
	}
	log.Printf("🔄 Starting Agnostic Ingestion Pipeline for table '%s'...", sanitizeLog(tableName))

	// 1. PHASE 1: Start Real-Time Watcher immediately to eliminate event loss window
	events := make(chan RawRecord, 2048)

	go func() {
		if err := p.source.Watch(ctx, events); err != nil {
			log.Printf("❌ [Ingestion Source Error]: Real-time watch failed on table '%s': %v", sanitizeLog(tableName), err)
		}
	}()

	// Wait for watcher readiness if the source supports ReadyNotifier to eliminate race window
	if readySource, ok := p.source.(ReadyNotifier); ok {
		log.Printf("⏳ Waiting for data source watcher on table '%s' to become ready...", sanitizeLog(tableName))
		select {
		case <-readySource.Ready():
			log.Printf("✅ Data source watcher on table '%s' is actively listening.", sanitizeLog(tableName))
		case <-time.After(5 * time.Second):
			log.Printf("⚠️ Data source watcher readiness on table '%s' timed out after 5s; proceeding with backfill.", sanitizeLog(tableName))
		case <-ctx.Done():
			return
		}
	}

	// 2. PHASE 2: Historical Backfill (Carga Inicial)
	if err := p.performBackfill(ctx); err != nil {
		log.Printf("⚠️ [Ingestion Warning]: Backfill encountered an error on table '%s': %v", sanitizeLog(tableName), err)
	}

	// 3. PHASE 3: Background Reconciliation Worker (JB-01: auto-recovery from transient failures)
	go p.reconciliationLoop(ctx)

	// If source supports reconnection notification, trigger immediate reconciliation upon reconnect
	if reconSource, ok := p.source.(ReconnectionNotifier); ok {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-reconSource.Reconnected():
					log.Printf("🔄 [Reconciliation] Reconnection detected on table '%s'. Triggering convergence pass...", sanitizeLog(tableName))
					p.TriggerReconciliation()
				}
			}
		}()
	}

	// 4. PHASE 4: Real-Time Event Ingestion with Retry and Dead-Letter Queue
	log.Printf("📡 Switching to Real-Time Streaming mode for table '%s'...", sanitizeLog(tableName))
	for {
		select {
		case <-ctx.Done():
			log.Printf("🛑 Stopping Ingestion Pipeline for table '%s' gracefully.", sanitizeLog(tableName))
			if err := p.source.Close(); err != nil {
				log.Printf("⚠️ Error closing ingestion source on table '%s': %v", sanitizeLog(tableName), err)
			}
			return
		case record := <-events:
			// Ensure record is tagged with correct table name
			if record.Table == "" {
				record.Table = tableName
			}

			// In-memory retry with backoff for transient failures (JB-01)
			var procErr error
			for attempt := 1; attempt <= 3; attempt++ {
				procErr = p.processRecord(ctx, record)
				if procErr == nil {
					break
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Duration(attempt*50) * time.Millisecond):
				}
			}

			if procErr != nil {
				log.Printf("⚠️ [Real-time Ingestion Warning]: Failed to process record %s after 3 retries: %v. Enqueueing for background reconciliation.", sanitizeLog(record.ID), procErr)
				p.enqueueFailed(record)
			}
		}
	}
}

// enqueueFailed safely registers a failed record for background reconciliation.
func (p *Pipeline) enqueueFailed(record RawRecord) {
	p.failedMu.Lock()
	defer p.failedMu.Unlock()
	p.failedQueue = append(p.failedQueue, record)
}

// TriggerReconciliation triggers an immediate pass of the reconciliation loop.
func (p *Pipeline) TriggerReconciliation() {
	select {
	case p.reconcileCh <- struct{}{}:
	default:
	}
}

// reconciliationLoop continuously retries any failed real-time records to ensure index convergence (JB-01).
func (p *Pipeline) reconciliationLoop(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.drainFailedQueue(ctx)
		case <-p.reconcileCh:
			p.drainFailedQueue(ctx)
		}
	}
}

// drainFailedQueue processes and retries pending failed records until convergence.
func (p *Pipeline) drainFailedQueue(ctx context.Context) {
	p.failedMu.Lock()
	if len(p.failedQueue) == 0 {
		p.failedMu.Unlock()
		return
	}
	pending := make([]RawRecord, len(p.failedQueue))
	copy(pending, p.failedQueue)
	p.failedQueue = p.failedQueue[:0]
	p.failedMu.Unlock()

	var stillFailed []RawRecord
	for _, record := range pending {
		if err := p.processRecord(ctx, record); err != nil {
			log.Printf("⚠️ [Reconciliation Retry] Record %s still failing: %v", sanitizeLog(record.ID), err)
			stillFailed = append(stillFailed, record)
		} else {
			log.Printf("✅ [Reconciliation Success] Record %s successfully converged into vector cache.", sanitizeLog(record.ID))
		}
	}

	if len(stillFailed) > 0 {
		p.failedMu.Lock()
		p.failedQueue = append(p.failedQueue, stillFailed...)
		p.failedMu.Unlock()
	}
}

// performBackfill executes the initial sync of legacy data before real-time streaming starts.
func (p *Pipeline) performBackfill(ctx context.Context) error {
	log.Println("🕰️ Initiating Historical Data Sync (Backfill)...")

	// Resolve configuration for target table (JB-04)
	srcConfig := p.sourceDef
	if srcConfig.Table == "" {
		if p.manifest == nil || len(p.manifest.Sources) == 0 {
			return fmt.Errorf("no sources defined in manifest")
		}
		srcConfig = p.manifest.Sources[0]
	}

	tableName := srcConfig.Table
	contentCol := srcConfig.ContentColumn
	if contentCol == "" {
		contentCol = "content"
	}

	// Identify primary key and all columns required (JB-03)
	pkColumn := srcConfig.GetPrimaryKeyColumn()
	var allColumns []string
	for _, col := range srcConfig.Schema {
		if !col.Virtual {
			allColumns = append(allColumns, col.Column)
		}
	}

	if pkColumn == "" {
		return fmt.Errorf("no primary key defined for table '%s' in manifest", tableName)
	}

	batchSize := 1000
	totalSynced := 0

	// Retrieve durable checkpoint supporting both numeric and UUID/string cursors (JB-03)
	checkpointKey := "backfill_checkpoint_" + tableName
	var lastCursor string
	if p.duckDB != nil {
		if cpStr, err := p.duckDB.GetStringCheckpoint(ctx, checkpointKey); err == nil {
			lastCursor = cpStr
		}
	}
	log.Printf("📊 Resuming Backfill for '%s' from checkpoint '%s'...", sanitizeLog(tableName), sanitizeLog(lastCursor))

	isNumericPK := srcConfig.IsPrimaryKeyNumeric()

	for {
		// Convert cursor to appropriate type for the driver
		var cursorArg any = lastCursor
		if isNumericPK {
			var numID int
			if lastCursor != "" {
				_, _ = fmt.Sscanf(lastCursor, "%d", &numID)
			}
			cursorArg = numID
		}

		// 1. Fetch a batch of historical records dynamically
		records, err := p.source.FetchBatch(ctx, tableName, allColumns, pkColumn, cursorArg, batchSize)
		if err != nil {
			return fmt.Errorf("FetchBatch failed: %w", err)
		}

		if len(records) == 0 {
			break // No more historical data to sync
		}

		batchLastCursor := lastCursor

		// 2. Process each historical record through the Zero-Trust Governance and Embedding flow
		for _, rawMap := range records {
			var content string
			var idStr string

			if c, ok := rawMap[contentCol].(string); ok {
				content = c
			} else {
				contentBytes, _ := json.Marshal(rawMap)
				content = string(contentBytes)
			}
			if id, ok := rawMap[pkColumn]; ok {
				idStr = fmt.Sprintf("%v", id)
			}

			metaBytes, _ := json.Marshal(rawMap)
			record := RawRecord{
				ID:       idStr,
				Table:    tableName,
				Content:  content,
				Metadata: string(metaBytes),
			}

			// Synchronous processing with retries ensures we don't overwhelm the local LLM
			var procErr error
			for attempt := 1; attempt <= 3; attempt++ {
				procErr = p.processRecord(ctx, record)
				if procErr == nil {
					break
				}
				log.Printf("⚠️ [Backfill Retry %d/3] Failed to process record %s: %v", attempt, sanitizeLog(record.ID), procErr)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Duration(attempt*200) * time.Millisecond):
				}
			}
			if procErr != nil {
				return fmt.Errorf("backfill halted at record %s (cursor=%s): %w", record.ID, lastCursor, procErr)
			}

			// Update batchLastCursor ONLY after successful processing (supporting string, UUID, or int)
			if rawID, exists := rawMap[pkColumn]; exists {
				batchLastCursor = fmt.Sprintf("%v", rawID)
			}
		}

		// Persist durable checkpoint after successful batch processing (JB-03)
		if batchLastCursor != "" && batchLastCursor != lastCursor {
			lastCursor = batchLastCursor
			if p.duckDB != nil {
				if err := p.duckDB.SetStringCheckpoint(ctx, checkpointKey, lastCursor); err != nil {
					log.Printf("⚠️ Failed to persist backfill checkpoint for %s (cursor %s): %v", sanitizeLog(tableName), sanitizeLog(lastCursor), err)
				}
			}
		}

		totalSynced += len(records)
		log.Printf("⏳ Backfill progress for '%s': synced %d records so far...", sanitizeLog(tableName), totalSynced)

		if len(records) < batchSize {
			break
		}
	}

	if p.duckDB != nil {
		completeKey := "backfill_complete_" + tableName
		if err := p.duckDB.SetCheckpoint(ctx, completeKey, 1); err != nil {
			log.Printf("⚠️ Failed to mark backfill complete for %s: %v", sanitizeLog(tableName), err)
		}
	}

	log.Printf("✅ Historical Sync Complete for '%s': %d legacy records securely vectorized and stored.", sanitizeLog(tableName), totalSynced)
	return nil
}

type resolvedSourceConfig struct {
	schema        []config.ColumnDef
	contentCol    string
	pkCol         string
	llmModel      string
	embeddingType string
}

func (p *Pipeline) resolveTargetTable(record RawRecord) string {
	if record.Table != "" {
		return record.Table
	}
	if p.sourceDef.Table != "" {
		return p.sourceDef.Table
	}
	if p.manifest != nil && len(p.manifest.Sources) > 0 {
		return p.manifest.Sources[0].Table
	}
	return ""
}

func (p *Pipeline) resolveSourceConfig(targetTable string) (resolvedSourceConfig, error) {
	cfg := resolvedSourceConfig{
		contentCol: "content",
		pkCol:      "id",
		llmModel:   os.Getenv("LLM_MODEL"),
	}

	if src, ok := p.manifest.FindSource(targetTable); ok && len(src.Schema) > 0 {
		cfg.schema = src.Schema
		cfg.pkCol = src.GetPrimaryKeyColumn()
		if src.ContentColumn != "" {
			cfg.contentCol = src.ContentColumn
		}
		if src.LLMModel != "" {
			cfg.llmModel = src.LLMModel
		}
	} else if len(p.sourceDef.Schema) > 0 {
		cfg.schema = p.sourceDef.Schema
		cfg.pkCol = p.sourceDef.GetPrimaryKeyColumn()
		if p.sourceDef.ContentColumn != "" {
			cfg.contentCol = p.sourceDef.ContentColumn
		}
		if p.sourceDef.LLMModel != "" {
			cfg.llmModel = p.sourceDef.LLMModel
		}
	}

	if len(cfg.schema) == 0 {
		return cfg, fmt.Errorf("schema not found for target table '%s'", targetTable)
	}

	embType, err := engine.ResolveEmbeddingType(cfg.schema)
	if err != nil {
		return cfg, err
	}
	cfg.embeddingType = embType
	return cfg, nil
}

func buildSanitizedMetadata(safeMap map[string]any, pkColName, contentColName string, cleanID string) []byte {
	metadataOut := make(map[string]any)
	if existingMeta, ok := safeMap["metadata"]; ok && existingMeta != nil {
		switch m := existingMeta.(type) {
		case map[string]any:
			for mk, mv := range m {
				metadataOut[mk] = mv
			}
		case string:
			var parsed map[string]any
			if err := json.Unmarshal([]byte(m), &parsed); err == nil {
				for mk, mv := range parsed {
					metadataOut[mk] = mv
				}
			}
		}
	}
	for k, v := range safeMap {
		if !engine.IsCoreColumn(k) && k != pkColName && k != contentColName && v != nil {
			metadataOut[k] = v
		}
	}

	metadataBytes, err := json.Marshal(metadataOut)
	if err != nil {
		log.Printf("⚠️ [Ingestion Warning]: Failed to marshal sanitized metadata for record %s: %v", cleanID, err)
		return []byte("{}")
	}
	return metadataBytes
}

func assembleStorageRecord(
	recordID string,
	safeMessage string,
	pkColName string,
	contentColName string,
	embeddingType string,
	metadataBytes []byte,
	vector []float32,
	safeMap map[string]any,
	tableSchema []config.ColumnDef,
) ([]config.ColumnDef, map[string]any) {
	finalRecord := map[string]any{
		"id":          recordID,
		"content":     safeMessage,
		"metadata":    string(metadataBytes),
		"embedding":   vector,
		"_is_tainted": safeMap["_is_tainted"],
	}

	targetSchemaDef := engine.CoreColumnDefs(embeddingType)
	seenCols := make(map[string]bool, len(targetSchemaDef)+len(tableSchema))
	for _, core := range targetSchemaDef {
		seenCols[core.Column] = true
	}

	for _, col := range tableSchema {
		if seenCols[col.Column] {
			continue
		}
		seenCols[col.Column] = true
		colCopy := col
		colCopy.PrimaryKey = false // id is the canonical DuckDB primary key
		targetSchemaDef = append(targetSchemaDef, colCopy)

		switch {
		case col.Column == contentColName:
			finalRecord[col.Column] = safeMessage
		case col.Column == pkColName:
			if val, exists := safeMap[col.Column]; exists && val != nil {
				finalRecord[col.Column] = val
			} else {
				finalRecord[col.Column] = recordID
			}
		default:
			finalRecord[col.Column] = safeMap[col.Column]
		}
	}
	return targetSchemaDef, finalRecord
}

// processRecord handles the end-to-end flow for a single record: schema resolution,
// governance enforcement, in-text PII redaction, embedding generation, and dynamic storage.
func (p *Pipeline) processRecord(ctx context.Context, record RawRecord) error {
	targetTable := p.resolveTargetTable(record)

	// 0. Handle Deletion / Tombstone event (JB-02 / JB-03)
	if record.IsDeleted {
		log.Printf("🗑️ [Ingestion] Purging deleted record %s from vector cache '%s'...", sanitizeLog(record.ID), sanitizeLog(targetTable))
		if err := p.duckDB.DeleteRecord(ctx, targetTable, "id", record.ID); err != nil {
			return fmt.Errorf("failed to purge record %s from duckdb: %w", record.ID, err)
		}
		log.Printf("✅ [Ingestion] Successfully purged record %s from vector cache '%s'.", sanitizeLog(record.ID), sanitizeLog(targetTable))
		return nil
	}

	// 1. Resolve table schema and configurations from the Manifest
	srcCfg, err := p.resolveSourceConfig(targetTable)
	if err != nil {
		return err
	}

	// 2. Prepare dynamic map for the Governance Processor
	rawMap := make(map[string]any)
	if err := json.Unmarshal([]byte(record.Metadata), &rawMap); err != nil {
		log.Printf("⚠️ [Ingestion Warning]: Failed to parse metadata JSON for record %s: %v", sanitizeLog(record.ID), err)
	}
	if record.ID != "" {
		rawMap[srcCfg.pkCol] = record.ID
	}
	if record.Content != "" {
		rawMap[srcCfg.contentCol] = record.Content
		rawMap["content"] = record.Content
	} else if val, ok := rawMap[srcCfg.contentCol].(string); ok {
		record.Content = val
		rawMap["content"] = val
	}
	rawMap["id"] = record.ID

	// 3. ZERO-TRUST GOVERNANCE: Apply PII Masking and Taint Check dynamically
	safeMap, err := p.processor.ProcessRow(ctx, rawMap, srcCfg.schema)
	if err != nil {
		log.Printf("❌ [Governance Error]: Record %s rejected by Fail-Closed rules: %v", sanitizeLog(record.ID), err)
		return fmt.Errorf("governance failure for record %s: %w", record.ID, err)
	}

	// 4. Prepare the sanitized string for vectorization (Fail-Closed: never fall back to raw uninspected content)
	var contentToVectorize string
	if safeContent, ok := safeMap[srcCfg.contentCol].(string); ok && safeContent != "" {
		contentToVectorize = safeContent
	} else if safeContent, ok := safeMap["content"].(string); ok && safeContent != "" {
		contentToVectorize = safeContent
	} else {
		return fmt.Errorf("fail-closed: content column '%s' missing or empty in governance output for record %s", srcCfg.contentCol, record.ID)
	}

	// JB-05: IN-TEXT PII SANITIZATION BEFORE VECTORIZATION
	safeMessage := dynamic.SanitizeEntitiesInText(contentToVectorize)
	safeMap["content"] = safeMessage

	// 5. Generate Semantic Embeddings via Local LLM (Ollama)
	cleanModel := sanitizeLog(srcCfg.llmModel)
	cleanID := sanitizeLog(record.ID)
	log.Printf("🧠 [Ollama] Generating %s embedding for record %s...", cleanModel, cleanID)
	vector, err := p.embedder.Generate(ctx, safeMessage, srcCfg.llmModel)
	if err != nil {
		log.Printf("❌ [Ollama Error]: Failed to generate embedding for record %s: %v", cleanID, err)
		return fmt.Errorf("embedding generation failed for record %s: %w", record.ID, err)
	}

	// 6. Restructure metadata payload and assemble target DuckDB record
	metadataBytes := buildSanitizedMetadata(safeMap, srcCfg.pkCol, srcCfg.contentCol, cleanID)
	recordID := record.ID
	if recordID == "" && safeMap["id"] != nil {
		recordID = fmt.Sprintf("%v", safeMap["id"])
	}
	if recordID == "" && safeMap[srcCfg.pkCol] != nil {
		recordID = fmt.Sprintf("%v", safeMap[srcCfg.pkCol])
	}
	if recordID == "" {
		return fmt.Errorf("fail-closed: missing primary key ID for record in table '%s'", targetTable)
	}

	targetSchemaDef, finalRecord := assembleStorageRecord(
		recordID,
		safeMessage,
		srcCfg.pkCol,
		srcCfg.contentCol,
		srcCfg.embeddingType,
		metadataBytes,
		vector,
		safeMap,
		srcCfg.schema,
	)

	// 7. Commit to Vector Storage (DuckDB with idempotent upsert)
	if err := p.duckDB.InsertBatch(ctx, targetTable, targetSchemaDef, []map[string]any{finalRecord}); err != nil {
		log.Printf("❌ [DuckDB Insert Error]: Failed to store record %s: %v", cleanID, err)
		return fmt.Errorf("duckdb insert failed for record %s: %w", record.ID, err)
	}

	log.Printf("⚡ [Ingestion] Record %s vectorized and securely stored in '%s'.", cleanID, sanitizeLog(targetTable))
	return nil
}
