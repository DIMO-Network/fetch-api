package app

import (
	"context"
	"fmt"
	"net/http"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/executor"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/DIMO-Network/fetch-api/internal/auth"
	"github.com/DIMO-Network/fetch-api/internal/config"
	"github.com/DIMO-Network/fetch-api/internal/fetch/rpc"
	"github.com/DIMO-Network/fetch-api/internal/graph"
	"github.com/DIMO-Network/fetch-api/internal/identity"
	"github.com/DIMO-Network/fetch-api/internal/limits"
	"github.com/DIMO-Network/fetch-api/pkg/eventrepo"
	fetchgrpc "github.com/DIMO-Network/fetch-api/pkg/grpc"
	"github.com/DIMO-Network/server-garage/pkg/gql/errorhandler"
	gqlmetrics "github.com/DIMO-Network/server-garage/pkg/gql/metrics"
	"github.com/DIMO-Network/server-garage/pkg/mcpserver"
	"github.com/DIMO-Network/shared/pkg/middleware/metrics"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	grpc_middleware "github.com/grpc-ecosystem/go-grpc-middleware"
	grpc_ctxtags "github.com/grpc-ecosystem/go-grpc-middleware/tags"
	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/recovery"
	grpc_prometheus "github.com/grpc-ecosystem/go-grpc-prometheus"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
)

// AppName is the name of the application.
var AppName = "fetch-api"

// App is the main application (GraphQL over net/http). gRPC is created separately via CreateGRPCServer.
type App struct {
	Handler    http.Handler
	MCPHandler http.Handler
	cleanup    func()
}

// New creates a new application with GraphQL handler and middleware.
func New(settings config.Settings) (*App, error) {
	chConn, err := chClientFromSettings(&settings)
	if err != nil {
		return nil, fmt.Errorf("failed to create ClickHouse connection: %w", err)
	}
	s3Client := s3ClientFromSettings(&settings)
	buckets := []string{settings.CloudEventBucket, settings.EphemeralBucket, settings.ParquetBucket}
	eventService := eventrepo.New(chConn, s3Client, s3.NewPresignClient(s3Client), settings.ParquetBucket, settings.BlobBucket)
	eventService.AllowBuckets(settings.CloudEventBucket, settings.EphemeralBucket)

	var identityClient identity.Client
	if settings.IdentityAPIURL != "" {
		identityClient = identity.New(settings.IdentityAPIURL)
	}

	es := newExecutableSchema(eventService, buckets, identityClient)
	gqlSrv := newGraphQLHandler(es)

	jwtMiddleware, err := auth.NewJWTMiddleware(settings.TokenExchangeIssuer, settings.TokenExchangeJWTKeySetURL)
	if err != nil {
		return nil, fmt.Errorf("failed to create JWT middleware: %w", err)
	}

	maxReqDur := settings.MaxRequestDuration
	if maxReqDur == "" {
		maxReqDur = "60s"
	}
	limiter, err := limits.New(maxReqDur)
	if err != nil {
		return nil, fmt.Errorf("couldn't create request time limit middleware: %w", err)
	}

	rps, burst, err := settings.SubjectRateLimit()
	if err != nil {
		return nil, fmt.Errorf("invalid subject rate limit: %w", err)
	}
	if rps <= 0 {
		zerolog.Ctx(context.Background()).Warn().Msg("SUBJECT_RATE_LIMIT_PER_SECOND=0: /query and /mcp have no per-subject rate limit")
	} else {
		zerolog.Ctx(context.Background()).Info().Float64("perSecond", rps).Int("burst", burst).Msg("Per-subject rate limit on /query and /mcp (per pod).")
	}

	// authChain wraps one endpoint; each endpoint gets its own rate-limit
	// buckets, so /mcp is limited apart from /query. limitBody is outermost so
	// an oversized body is refused before any other work.
	authChain := func(endpoint string, inner http.Handler) http.Handler {
		return limitBody(PanicRecoveryMiddleware(
			LoggerMiddleware(
				limiter.AddRequestTimeout(
					jwtMiddleware.CheckJWT(
						// After CheckJWT, so the subject it keys on is verified.
						newSubjectRateLimit(endpoint, rps, burst)(
							authLoggerMiddleware(
								auth.AddClaimHandler(inner),
							),
						),
					),
				),
			),
		))
	}

	serverHandler := authChain("query", gqlSrv)

	// The MCP executor gets the same extension set as the HTTP GraphQL server
	// so tool calls are complexity-limited, traced, and error-shaped identically.
	mcpHandler, err := mcpserver.New(newMCPExecutor(es), "DIMO Fetch", "0.1.0", "fetch",
		mcpserver.WithTools(graph.MCPTools),
		mcpserver.WithCondensedSchema(graph.CondensedSchema),
	)
	if err != nil {
		return nil, fmt.Errorf("couldn't create MCP handler: %w", err)
	}

	return &App{
		Handler:    serverHandler,
		MCPHandler: authChain("mcp", mcpHandler),
		cleanup:    func() {},
	}, nil
}

// Cleanup runs any cleanup logic (e.g. closing connections).
func (a *App) Cleanup() {
	if a.cleanup != nil {
		a.cleanup()
	}
}

// newExecutableSchema builds the gqlgen ExecutableSchema shared by the GraphQL and MCP handlers.
func newExecutableSchema(eventService *eventrepo.Service, buckets []string, identityClient identity.Client) graphql.ExecutableSchema {
	resolver := &graph.Resolver{
		EventService:   eventService,
		Buckets:        buckets,
		IdentityClient: identityClient,
	}
	return graph.NewExecutableSchema(graph.Config{Resolvers: resolver})
}

// newGraphQLHandler creates a configured gqlgen handler.Server.
func newGraphQLHandler(es graphql.ExecutableSchema) *handler.Server {
	srv := handler.New(es)
	srv.SetParserTokenLimit(maxQueryTokens)
	srv.SetValidationRulesFn(cappedValidationRules)
	srv.Use(querySizeLimit{})
	srv.AddTransport(transport.Options{})
	srv.AddTransport(transport.GET{})
	srv.AddTransport(transport.POST{})
	configureGQLExtensions(srv)
	return srv
}

// newMCPExecutor creates the MCP GraphQL executor with the same parser and
// validation limits and the same extension set as the HTTP GraphQL server.
func newMCPExecutor(es graphql.ExecutableSchema) mcpserver.GraphQLExecutor {
	return mcpserver.NewGQLGenExecutor(es, func(e *executor.Executor) {
		e.SetParserTokenLimit(maxQueryTokens)
		e.SetDefaultRulesFn(cappedValidationRules)
		e.Use(querySizeLimit{})
		configureGQLExtensions(e)
	})
}

// gqlExtensionTarget is satisfied by both *handler.Server and
// *executor.Executor, letting the HTTP GraphQL server and the MCP executor
// share one extension configuration.
type gqlExtensionTarget interface {
	Use(graphql.HandlerExtension)
	SetErrorPresenter(graphql.ErrorPresenterFunc)
}

// configureGQLExtensions applies the extension set shared by the HTTP GraphQL
// server and the MCP executor: introspection, complexity limit, metrics, and
// error shaping. MaskRawErrors turns every resolver error that is not a coded
// gqlerror (ClickHouse, S3 bucket/key, presign failures) into a coded
// "internal server error"; ErrorPresenter still logs the original.
func configureGQLExtensions(srv gqlExtensionTarget) {
	srv.Use(extension.Introspection{})
	srv.Use(extension.FixedComplexityLimit(100))
	srv.Use(gqlmetrics.Tracer{})
	srv.Use(errorhandler.MaskRawErrors{})
	srv.SetErrorPresenter(errorhandler.ErrorPresenter)
}

// CreateGRPCServer creates a new gRPC server with the given logger and settings.
func CreateGRPCServer(logger *zerolog.Logger, settings *config.Settings) (*grpc.Server, error) {
	chConn, err := chClientFromSettings(settings)
	if err != nil {
		return nil, fmt.Errorf("failed to create ClickHouse connection: %w", err)
	}

	s3Client := s3ClientFromSettings(settings)
	eventService := eventrepo.New(chConn, s3Client, s3.NewPresignClient(s3Client), settings.ParquetBucket, settings.BlobBucket)
	eventService.AllowBuckets(settings.CloudEventBucket, settings.EphemeralBucket)

	jwtValidator, err := auth.NewValidator(settings.TokenExchangeIssuer, settings.TokenExchangeJWTKeySetURL)
	if err != nil {
		return nil, fmt.Errorf("failed to create gRPC JWT validator: %w", err)
	}
	authorizer := rpc.NewAuthorizer(jwtValidator, auth.TokenFromValidated, settings.FetchGRPCRequireJWT, logger)

	rpcServer := rpc.NewServer([]string{settings.CloudEventBucket, settings.EphemeralBucket, settings.ParquetBucket}, eventService, authorizer)

	grpcPanic := metrics.GRPCPanicker{Logger: logger}
	server := grpc.NewServer(
		grpc.UnaryInterceptor(grpc_middleware.ChainUnaryServer(
			// Outermost, so the log line below keeps the full error and callers do not.
			rpc.MaskInternalErrors,
			metrics.GRPCMetricsAndLogMiddleware(logger),
			grpc_ctxtags.UnaryServerInterceptor(),
			grpc_prometheus.UnaryServerInterceptor,
			recovery.UnaryServerInterceptor(recovery.WithRecoveryHandler(grpcPanic.GRPCPanicRecoveryHandler)),
			// Innermost: metrics and logs above see the codes it returns.
			authorizer.UnaryInterceptor(),
		)),
		grpc.StreamInterceptor(grpc_prometheus.StreamServerInterceptor),
	)
	fetchgrpc.RegisterFetchServiceServer(server, rpcServer)

	return server, nil
}
