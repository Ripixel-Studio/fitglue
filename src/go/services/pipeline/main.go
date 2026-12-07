// nolint:proto-json
package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	cehttp "github.com/cloudevents/sdk-go/v2/protocol/http"
	"github.com/fitglue/server/src/go/internal/infra"
	"github.com/fitglue/server/src/go/internal/pipeline"
	"github.com/fitglue/server/src/go/internal/pipeline/enricher"
	"github.com/fitglue/server/src/go/internal/pipeline/router"
	"github.com/fitglue/server/src/go/internal/pipeline/splitter"
	"github.com/fitglue/server/src/go/pkg/bootstrap"
	firestore "github.com/fitglue/server/src/go/pkg/docstore"
	"github.com/fitglue/server/src/go/pkg/hyroxresults"
	infradb "github.com/fitglue/server/src/go/pkg/infrastructure/database"
	"github.com/fitglue/server/src/go/pkg/infrastructure/localqueue"
	infrapubsub "github.com/fitglue/server/src/go/pkg/infrastructure/pubsub"
	infrastorage "github.com/fitglue/server/src/go/pkg/infrastructure/storage"
	pb "github.com/fitglue/server/src/go/pkg/types/pb/services/pipeline"
	userpb "github.com/fitglue/server/src/go/pkg/types/pb/services/user"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

func main() {
	logger := infra.NewLoggerWithComponent("pipeline")
	infra.InitSentry()
	ctx := context.Background()

	// Initialize dependencies
	fsClient, err := firestore.NewClient(ctx, os.Getenv("PROJECT_ID"))
	if err != nil {
		log.Fatalf("failed to init firestore: %v", err)
	}
	defer fsClient.Close()

	store := pipeline.NewFirestoreStore(fsClient)

	// In the new architecture, we use a real publisher and blob store
	pubClient, queue, closePub, err := infrapubsub.NewPublisherFromEnv(ctx, os.Getenv("PROJECT_ID"), logger)
	if err != nil {
		log.Fatalf("failed to init publisher: %v", err)
	}
	defer closePub()

	gcsClient, err := storage.NewClient(ctx)
	if err != nil {
		log.Fatalf("failed to init gcs: %v", err)
	}

	blobStore := NewGCSBlobStore(gcsClient)
	bucketName := os.Getenv("ARTIFACT_BUCKET")
	if bucketName == "" {
		bucketName = "fitglue-server-dev-artifacts"
	}

	// Connect to user service for source credential lookups (backfill feature)
	userTarget := os.Getenv("USER_SERVICE_URL")
	if userTarget == "" {
		userTarget = "localhost:50051"
	}
	userConn, err := infra.GRPCDial(userTarget)
	if err != nil {
		log.Fatalf("failed to dial user service: %v", err)
	}
	defer userConn.Close()
	userClient := userpb.NewUserServiceClient(userConn)

	// Full database adapter (for cross-user queries used by the parkrun checker)
	db := infradb.NewFirestoreAdapter(fsClient)

	// 1. gRPC Service (CRUD) — serves on the same port as HTTP (required for Cloud Run single-port)
	svc := pipeline.NewService(store, pubClient, blobStore, logger, userClient)

	// Wire out-of-band single-enricher invocation (editable-activities spec, DECISION 2a).
	// The enricher registry is populated at init() via the blank imports in the enricher
	// package (linked in for /pubsub/run above), so InvokeSingle resolves providers by name.
	// SetService receives a bootstrap.Service assembled from the clients this binary already
	// holds; the artifact-writing enrichers use its bucket/object Store.
	enricherBootSvc := &bootstrap.Service{
		DB:    db,
		Store: &infrastorage.StorageAdapter{Client: gcsClient},
		Pub:   pubClient,
		Config: &bootstrap.Config{
			ProjectID:         os.Getenv("PROJECT_ID"),
			GCSArtifactBucket: bucketName,
		},
	}
	svc.SetEnricherInvocation(db, enricher.NewSingleInvoker(enricherBootSvc, nil))

	grpcServer := grpc.NewServer(grpc.UnaryInterceptor(infra.LoggingUnaryInterceptor(logger)))
	pb.RegisterPipelineServiceServer(grpcServer, svc)

	healthcheck := health.NewServer()
	grpc_health_v1.RegisterHealthServer(grpcServer, healthcheck)

	// 2. HTTP Server for Pub/Sub Pushes
	splitterSvc := splitter.NewSplitter(store, pubClient, logger)
	routerSvc := router.NewRouter(store, pubClient, blobStore, bucketName, logger)

	mux := http.NewServeMux()
	parkrunChecker := pipeline.NewParkrunChecker(db, svc, logger)

	// Hyrox official results: a calendar race's WAITING official_results input is looked
	// up on results.hyrox.com every 15 min (first pass a minute after start) and resumed
	// once the result is posted. In-process: the pipeline service is long-running on the box.
	hyroxChecker := pipeline.NewHyroxChecker(db, svc,
		&hyroxresults.Client{HTTP: &http.Client{Timeout: 15 * time.Second}},
		pipeline.HyroxResultsConfig(db), logger)
	go hyroxChecker.Loop(ctx, 15*time.Minute)

	// Push endpoints: on Cloud Run the platform verifies the subscription's
	// OIDC token; on the box PUBSUB_PUSH_AUDIENCE turns the check on here.
	pushAuth := infra.PubSubPushAuthFromEnv(logger)
	rawHandler := handlePubSubPush(logger, splitterSvc.SplitByPipeline)
	runHandler := http.HandlerFunc(enricher.EnrichActivityHTTP)
	enrichedHandler := handlePubSubPush(logger, routerSvc.RouteActivity)
	mux.HandleFunc("/pubsub/raw", pushAuth.WrapFunc(rawHandler))
	mux.HandleFunc("/pubsub/run", pushAuth.WrapFunc(runHandler))
	mux.HandleFunc("/pubsub/enriched", pushAuth.WrapFunc(enrichedHandler))
	// On the box the same handlers are fed from the SQLite queue in-process.
	if queue != nil {
		if err := queue.Run(ctx, []localqueue.Subscription{
			{Policy: localqueue.SubPipelineRaw, Handler: rawHandler},
			{Policy: localqueue.SubPipelineRun, Handler: runHandler},
			{Policy: localqueue.SubEnrichmentLag, Handler: runHandler},
			{Policy: localqueue.SubPipelineEnriched, Handler: enrichedHandler},
		}); err != nil {
			log.Fatalf("failed to start queue consumers: %v", err)
		}
	}
	mux.HandleFunc("/internal/parkrun-recheck", parkrunChecker.HandleRecheck)
	mux.HandleFunc("/internal/parkrun-pending", parkrunChecker.HandlePending)
	mux.HandleFunc("/internal/parkrun-html", parkrunChecker.HandleSubmitHTML)
	mux.HandleFunc("/internal/parkrun-expire", parkrunChecker.HandleExpire)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})

	loggingMux := infra.LoggingMiddleware(logger, mux)

	// 3. Unified handler: route gRPC vs HTTP based on content-type
	// Cloud Run only exposes a single port, so both must share it.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			grpcServer.ServeHTTP(w, r)
		} else {
			loggingMux.ServeHTTP(w, r)
		}
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// Use h2c so gRPC works without TLS (Cloud Run terminates TLS at the load balancer)
	h2s := &http2.Server{}

	logger.Info(ctx, "Starting service.pipeline (gRPC + HTTP)", "port", port)
	if err := http.ListenAndServe(os.Getenv("BIND_ADDR")+":"+port, h2c.NewHandler(handler, h2s)); err != nil {
		log.Fatalf("failed to serve: %v", err)
	}
}

// handlePubSubPush wraps a domain function taking (ctx, cloudevents.Event) with HTTP Pub/Sub Push unmarshalling
func handlePubSubPush(logger infra.Logger, handler func(context.Context, cloudevents.Event) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		// Try standard CloudEvents HTTP first
		event, err := cehttp.NewEventFromHTTPRequest(r)
		if err != nil {
			// Fallback: This might be wrapped in a Pub/Sub push payload {"message": {"data": "...", ...}}
			body, ioErr := io.ReadAll(r.Body)
			if ioErr != nil {
				logger.Error(ctx, "Failed to read request body", "error", ioErr)
				http.Error(w, "Bad Request", http.StatusBadRequest)
				return
			}
			defer r.Body.Close()

			var pushMsg struct {
				Message struct {
					Data       []byte            `json:"data"`
					MessageID  string            `json:"messageId"`
					Attributes map[string]string `json:"attributes"`
				} `json:"message"`
			}
			if unmarshalErr := json.Unmarshal(body, &pushMsg); unmarshalErr != nil || len(pushMsg.Message.Data) == 0 {
				logger.Error(ctx, "Failed to parse Pub/Sub push payload", "error", unmarshalErr)
				http.Error(w, "Bad Request", http.StatusBadRequest)
				return
			}

			// The inner data should be our serialized CloudEvent
			parsedEvent := cloudevents.NewEvent()
			if jsonErr := json.Unmarshal(pushMsg.Message.Data, &parsedEvent); jsonErr != nil || parsedEvent.Type() == "" {
				// Very raw payload, encapsulate it
				parsedEvent.SetID(pushMsg.Message.MessageID)
				parsedEvent.SetSource("pubsub-push")
				parsedEvent.SetType("com.fitglue.unknown")
				parsedEvent.SetData(cloudevents.ApplicationJSON, pushMsg.Message.Data)
			}
			event = &parsedEvent
		}

		if err := handler(ctx, *event); err != nil {
			logger.Error(ctx, "Handler failed processing event", "error", err, "eventId", event.ID())
			// Return 500 so Pub/Sub retries NACKs
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok"}`))
	}
}
