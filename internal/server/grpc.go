package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/andrewbraga1/jaguarbase/internal/config"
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
	db         VectorSearcher
	manifest   *config.Manifest
	hmacSecret []byte
}

// NewGRPCEngineServer initializes the gRPC layer.
func NewGRPCEngineServer(db VectorSearcher, manifest *config.Manifest, secret []byte) *GRPCEngineServer {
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

	records, err := executeVectorSearch(ctx, s.db, s.manifest, req.TableName, req.QueryVector, int(req.Limit))
	if err != nil {
		if errors.Is(err, ErrInvalidQueryParam) {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		if errors.Is(err, ErrTableNotFound) {
			return nil, status.Errorf(codes.NotFound, "%v", err)
		}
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
