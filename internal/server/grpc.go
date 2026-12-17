package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/andrewbraga1/jaguarbase/internal/config"
	"github.com/andrewbraga1/jaguarbase/internal/engine"
	"github.com/andrewbraga1/jaguarbase/internal/security"
	"github.com/andrewbraga1/jaguarbase/internal/telemetry"
	pb "github.com/andrewbraga1/jaguarbase/pkg/api/v1/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// UnaryAuthInterceptor returns a gRPC UnaryServerInterceptor that enforces API Key validation
// if apiKey is configured. It checks 'authorization' (Bearer <token>) and 'x-api-key' metadata.
func UnaryAuthInterceptor(apiKey []byte) grpc.UnaryServerInterceptor {
	expectedDigest := sha256.Sum256(apiKey)
	return func(
		ctx context.Context,
		req any,
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		// If no API Key is configured, allow traffic (local edge / trusted mesh mode)
		if len(apiKey) == 0 {
			return handler(ctx, req)
		}

		md, ok := metadata.FromIncomingContext(ctx)
		if !ok {
			return nil, status.Error(codes.Unauthenticated, "missing request metadata")
		}

		var candidate string
		if authHeaders := md.Get("authorization"); len(authHeaders) > 0 {
			candidate = strings.TrimSpace(strings.TrimPrefix(authHeaders[0], "Bearer"))
		}
		if len(candidate) == 0 {
			if apiHeaders := md.Get("x-api-key"); len(apiHeaders) > 0 {
				candidate = strings.TrimSpace(apiHeaders[0])
			}
		}

		candidateDigest := sha256.Sum256([]byte(candidate))
		if len(candidate) == 0 || subtle.ConstantTimeCompare(candidateDigest[:], expectedDigest[:]) != 1 {
			return nil, status.Error(codes.Unauthenticated, "Unauthorized: invalid or missing API key")
		}

		return handler(ctx, req)
	}
}

// GRPCEngineServer implements the gRPC EngineService defined in protobuf.
type GRPCEngineServer struct {
	pb.UnimplementedEngineServiceServer
	db         *engine.DuckDBEngine
	manifest   *config.Manifest
	hmacSecret []byte
}

// NewGRPCEngineServer initializes the gRPC layer.
func NewGRPCEngineServer(db *engine.DuckDBEngine, manifest *config.Manifest, secret []byte) *GRPCEngineServer {
	return &GRPCEngineServer{
		db:         db,
		manifest:   manifest,
		hmacSecret: secret,
	}
}

// VectorSearch handles the incoming semantic RAG queries from LLM agents.
func (s *GRPCEngineServer) VectorSearch(ctx context.Context, req *pb.VectorRequest) (*pb.VectorResponse, error) {
	telemetry.IncQueries()

	if req == nil || strings.TrimSpace(req.TableName) == "" {
		return nil, status.Error(codes.InvalidArgument, "table_name is required")
	}

	if err := engine.ValidateQueryVector(req.QueryVector); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid query_vector: %v", err)
	}

	// 1. Locate the schema for the requested table
	var tableSchema []config.ColumnDef
	if s.manifest != nil {
		for _, source := range s.manifest.Sources {
			if source.Table == req.TableName {
				tableSchema = source.Schema
				break
			}
		}
	}

	if tableSchema == nil {
		return nil, status.Errorf(codes.NotFound, "table '%s' not found in manifest", req.TableName)
	}

	if expectedDim := engine.ExpectedEmbeddingDim(tableSchema); expectedDim > 0 && len(req.QueryVector) != expectedDim {
		return nil, status.Errorf(codes.InvalidArgument, "query_vector dimension mismatch: got %d, expected %d", len(req.QueryVector), expectedDim)
	}

	// 2. Execute the Vector Search in DuckDB
	const maxSearchLimit = 1000
	limit := int(req.Limit)
	if limit <= 0 || limit > maxSearchLimit {
		limit = 10
	}

	records, err := s.db.SemanticSearch(ctx, req.TableName, req.QueryVector, limit)
	if err != nil {
		return nil, fmt.Errorf("vector search failed: %w", err)
	}

	// 3. Serialize the clean records directly to bytes (Low-GC)
	safePayload, err := json.Marshal(records)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize safe records: %w", err)
	}

	// 4. Generate Zero-Trust Handoff Proof
	proof := security.GenerateFrameProof(s.hmacSecret, safePayload)

	totalRows := len(records)
	if totalRows > math.MaxInt32 {
		totalRows = math.MaxInt32
	}

	return &pb.VectorResponse{
		SafePayload:  safePayload,
		HandoffProof: proof,
		TotalRows:    int32(totalRows),
	}, nil
}

// HealthCheck returns high-performance telemetry data.
func (s *GRPCEngineServer) HealthCheck(ctx context.Context, req *pb.PingRequest) (*pb.PingResponse, error) {
	snap := telemetry.Snapshot()

	return &pb.PingResponse{
		Status:          "OK",
		UptimeSeconds:   uint64(snap["uptime_seconds"].(float64)), // time.Since().Seconds() returns float64
		QueriesExecuted: snap["queries_total"].(uint64),
		SecurityBlocks:  snap["security_blocks"].(uint64),
	}, nil
}
