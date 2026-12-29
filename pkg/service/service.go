package service

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	echoadapter "github.com/its-felix/aws-lambda-go-http-adapter/adapter"
	echohandler "github.com/its-felix/aws-lambda-go-http-adapter/handler"
	echo "github.com/labstack/echo/v4"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	echoSwagger "github.com/swaggo/echo-swagger"
	swaggerfiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	ginadapter "github.com/awslabs/aws-lambda-go-api-proxy/gin"

	"github.com/simple-container-com/go-aws-lambda-sdk/pkg/awsutil"
	"github.com/simple-container-com/go-aws-lambda-sdk/pkg/logger"
)

const (
	serviceVersionEnv            = "SIMPLE_CONTAINER_VERSION"
	lambdaRoutingTypeEnv         = "SIMPLE_CONTAINER_AWS_LAMBDA_ROUTING_TYPE"
	lambdaSizeMbEnv              = "SIMPLE_CONTAINER_AWS_LAMBDA_SIZE_MB"
	lambdaRoutingTypeFunctionUrl = "function-url"
	lambdaRoutingTypeApiGw       = "api-gateway"
	lambdaCostPerMbMs            = 1.62760742e-11
)

type Service interface {
	Start() error
	Logger() logger.Logger
	IsLocalDebugMode() bool
	IsRequestDebugEnabled() bool
	Port() string
	Version() string
	GetMeta(ctx context.Context) ResultMeta
	GinAdapter() *ginadapter.GinLambda
}

type service struct {
	ctx                           context.Context
	apiKey                        string
	cancels                       []func()
	lambdaAdapter                 *ginadapter.GinLambda
	server                        *http.Server
	localDebugMode                bool
	requestDebugMode              bool
	logger                        logger.Logger
	port                          string
	registerRoutesCallback        RegisterRoutesCallback
	skipAuthRoutes                []string
	version                       string
	routingType                   string
	registerStatusEndpoint        *bool
	httpRouter                    HttpAdapterRouter
	lambdaStartFunc               any
	lambdaSize                    float64
	lambdaCostPerMbPerMillisecond float64
	useResponseStreaming          bool
	vanillaHandler                http.Handler
	swaggerInstanceName           string
	bindHost                      string
}

func New(ctx context.Context, opts ...Option) (Service, error) {
	log := logger.NewLogger()

	// stdout and stderr are sent to AWS CloudWatch Logs
	log.Infof(ctx, "Server cold start")

	if apiKey, err := awsutil.GetEnvOrSecret("API_KEY"); err != nil {
		log.Warnf(ctx, "Failed to get API_KEY secret: %v", err)
	} else {
		opts = append([]Option{WithApiKey(apiKey)}, opts...)
	}

	opts = append([]Option{WithVersion(os.Getenv(serviceVersionEnv))}, opts...)

	opts = append([]Option{WithRoutingType(os.Getenv(lambdaRoutingTypeEnv))}, opts...)

	if os.Getenv("REQUEST_DEBUG") != "" {
		opts = append([]Option{WithRequestDebugMode()}, opts...)
	}

	if os.Getenv("LOCAL_DEBUG") == "true" {
		opts = append([]Option{WithLocalDebugMode()}, opts...)
	}
	if os.Getenv("PORT") != "" {
		opts = append([]Option{WithPort(os.Getenv("PORT"))}, opts...)
	}
	if host := os.Getenv(bindHostEnv); host != "" {
		opts = append([]Option{WithBindHost(host)}, opts...)
	}
	if os.Getenv(lambdaSizeMbEnv) != "" {
		sizeFloat, err := strconv.ParseFloat(os.Getenv(lambdaSizeMbEnv), 64)
		if err == nil {
			opts = append([]Option{WithLambdaSize(sizeFloat)}, opts...)
		} else {
			// default lambda size
			opts = append([]Option{WithLambdaSize(128)}, opts...)
		}
	}
	opts = append([]Option{WithLambdaCostPerMbPerMs(lambdaCostPerMbMs)}, opts...)
	invokeMode := os.Getenv("SIMPLE_CONTAINER_AWS_LAMBDA_INVOKE_MODE")
	if invokeMode != "" {
		if invokeMode == "RESPONSE_STREAM" {
			opts = append([]Option{UseResponseStreaming(true)}, opts...)
		}
	}

	gin.SetMode(gin.ReleaseMode)
	gin.DefaultWriter = io.Discard

	s := &service{
		ctx: ctx,
	}

	s.logger = log
	for _, opt := range opts {
		opt(s)
	}

	// Outside Lambda Start serves HTTP, so the lambda start func built from
	// the routing type is never invoked; function-url just lets the router
	// build. Same start-mode resolution as Start, after options apply.
	if s.routingType == "" {
		if mode, err := detectStartMode(s.localDebugMode); err != nil || mode != startModeLambda {
			s.routingType = lambdaRoutingTypeFunctionUrl
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	s.cancels = append(s.cancels, cancel)
	s.ctx = ctx

	// Vanilla escape hatch: a plain http.Handler owns routing, middleware,
	// and auth. Skip the echo/gin router, SDK middleware, /api/status,
	// swagger, and the RegisterRoutes requirement; just bind the handler to
	// the same its-felix Function URL start path the echo router uses.
	if s.vanillaHandler != nil {
		// The vanilla handler gets the raw its-felix-built request, so it needs
		// the empty-body normalisation the routers get from their middleware.
		vanillaHandler := withNormalizedBody(s.vanillaHandler)
		s.server = &http.Server{
			Addr:              s.listenAddr(),
			Handler:           vanillaHandler,
			ReadHeaderTimeout: httpReadHeaderTimeout,
		}
		adapter := echoadapter.NewVanillaAdapter(vanillaHandler)
		if s.useResponseStreaming {
			s.lambdaStartFunc = echohandler.NewFunctionURLStreamingHandler(adapter)
		} else {
			s.lambdaStartFunc = echohandler.NewFunctionURLHandler(adapter)
		}
		return s, nil
	}

	var router http.Handler
	if s.httpRouter == nil && s.useResponseStreaming {
		log.Infof(ctx, "setting up echo router")
		echoRouter, err := s.initEchoAdapter()
		if err != nil {
			return nil, errors.Wrapf(err, "failed to init echo router")
		}
		router = echoRouter
		// Pre() so an empty body is normalised before routing and before any
		// consumer middleware, not just for EchoAdapter-wrapped handlers.
		echoRouter.Pre(normalizeBodyEchoMiddleware())
		s.httpRouter = EchoRouter(echoRouter, s.logger, s.localDebugMode)
		s.lambdaStartFunc = s.newEchoLambdaStartFunc(echoRouter)
		// Pass a configurable instance name through so composite hosts
		// (e.g. Local Forge, which runs multiple services in one process)
		// can serve each service's /api/swagger/* from its own non-default
		// swag instance. Empty swaggerInstanceName → echoSwagger falls back
		// to swag.Name = "swagger", preserving historical behaviour.
		if s.swaggerInstanceName != "" {
			echoRouter.GET("/api/swagger/*", echoSwagger.EchoWrapHandler(echoSwagger.InstanceName(s.swaggerInstanceName)))
		} else {
			echoRouter.GET("/api/swagger/*", echoSwagger.WrapHandler)
		}
	} else if s.httpRouter == nil {
		log.Infof(ctx, "setting up gin router")
		ginRouter := gin.New()
		s.httpRouter = GinRouter(ginRouter, s.logger, s.localDebugMode)
		// First in the chain: normalise an empty body before gin.Recovery, the
		// SDK's middleware, consumer middleware, swagger, and NoRoute.
		ginRouter.Use(normalizeBodyGinMiddleware())
		ginRouter.Use(gin.Recovery())
		s.lambdaAdapter = ginadapter.New(ginRouter)
		router = ginRouter
		switch s.routingType {
		case lambdaRoutingTypeFunctionUrl:
			s.lambdaStartFunc = s.ProxyLambdaFunctionURL
		case lambdaRoutingTypeApiGw:
			s.lambdaStartFunc = s.ProxyLambdaApiGateway
		default:
			return nil, errors.Errorf("Unknown routing type: %q \n", s.routingType)
		}
		ginRouter.Use(func(c *gin.Context) {
			if c.Request.RequestURI == "/api/swagger" || c.Request.RequestURI == "/api/swagger/" {
				c.Request.RequestURI = "/api/swagger/index.html"
			}
		})
		// Same instance-name option as the echo branch above.
		if s.swaggerInstanceName != "" {
			ginRouter.GET("/api/swagger/*any", ginSwagger.WrapHandler(swaggerfiles.Handler, ginSwagger.InstanceName(s.swaggerInstanceName)))
		} else {
			ginRouter.GET("/api/swagger/*any", ginSwagger.WrapHandler(swaggerfiles.Handler))
		}
	}

	s.server = &http.Server{
		Addr:              s.listenAddr(),
		Handler:           router,
		ReadHeaderTimeout: httpReadHeaderTimeout,
	}

	s.skipAuthRoutes = append(s.skipAuthRoutes, "/api/status")

	if s.registerRoutesCallback == nil {
		return nil, errors.Errorf("register routes callback is not set")
	}
	s.httpRouter.Use(s.requestUIDMiddleware())
	s.httpRouter.Use(s.debugLogMiddleware())
	if s.apiKey != "" {
		s.httpRouter.Use(s.apiKeyAuthMiddleware())
		s.httpRouter.Use(s.tryApiKeyAuthMiddleware())
	}
	if s.registerStatusEndpoint == nil || lo.FromPtr(s.registerStatusEndpoint) {
		s.httpRouter.GET("/api/status", s.statusEndpoint)
	}

	if err := s.registerRoutesCallback(s.httpRouter); err != nil {
		return nil, errors.Wrapf(err, "failed to register routes")
	}

	return s, nil
}

func (s *service) newEchoLambdaStartFunc(echoRouter *echo.Echo) func(context.Context, events.LambdaFunctionURLRequest) (*events.LambdaFunctionURLStreamingResponse, error) {
	delegate := echohandler.NewFunctionURLStreamingHandler(echoadapter.NewEchoAdapter(echoRouter))
	return func(ctx context.Context, request events.LambdaFunctionURLRequest) (*events.LambdaFunctionURLStreamingResponse, error) {
		if s.requestDebugMode {
			s.Logger().Infof(s.Logger().WithValue(ctx, "lambdaEvent", request), "got lambda event")
		}
		return delegate(ctx, request)
	}
}

func (s *service) initEchoAdapter() (*echo.Echo, error) {
	e := echo.New()
	return e, nil
}

// GetMeta assembles the per-request metadata block services attach to
// their responses (notably every error response).
//
// Every read here is a CHECKED type assertion, and that is load-bearing
// rather than defensive habit: the values come from requestUIDMiddleware,
// which only `New` installs (see s.httpRouter.Use in New). A host that
// composes its own router — Local Forge mounts conductor + aigateway on
// one echo instance via EchoRouter — never runs that middleware, so the
// context is empty. With a bare `.(time.Time)` this function panicked,
// net/http closed the connection, and the caller saw a bare EOF instead
// of the error the handler was trying to report. Every 4xx/5xx of the
// embedded aigateway was unreadable that way; live-caught 2026-11-20 on
// POST /v1/generations.
//
// Absent values yield a zero-value block, never a wrong one: with no
// start time, RequestTime and Cost stay 0 rather than reporting the
// ~2000 years since the zero instant.
func (s *service) GetMeta(ctx context.Context) ResultMeta {
	meta := ResultMeta{RequestFinishedAt: time.Now()}
	if startedAt, ok := s.logger.GetValue(ctx, RequestStartedKey).(time.Time); ok {
		meta.RequestStartedAt = startedAt
		meta.RequestTime = time.Since(startedAt)
		meta.Cost = s.lambdaSize * float64(meta.RequestTime.Milliseconds()) * s.lambdaCostPerMbPerMillisecond
	}
	if uid, ok := s.logger.GetValue(ctx, RequestUIDKey).(string); ok {
		meta.RequestUID = uid
	}
	if isAuthorized, ok := s.logger.GetValue(ctx, IsAuthorizedKey).(bool); ok {
		meta.IsAuthorized = isAuthorized
	}
	return meta
}

func (s *service) Start() error {
	mode, err := detectStartMode(s.localDebugMode)
	if err != nil {
		return err
	}
	switch mode {
	case startModeYandex:
		// A Serverless Container has no runtime API to register with: YC starts
		// the image and sends it ordinary HTTP on $PORT. Scheduled invocations
		// arrive the same way, wrapped in a trigger envelope — see
		// yandexTriggerHandler.
		s.server.Handler = s.yandexTriggerHandler(s.server.Handler)
		s.Logger().Infof(context.Background(), "starting yandex serverless container on %s...", s.server.Addr)
		return s.serveHTTP()
	case startModeLocalDebug:
		return s.serveHTTP()
	case startModeHTTP:
		s.Logger().Infof(context.Background(), "starting http server on %s (no lambda runtime api)...", s.server.Addr)
		return s.serveHTTP()
	default:
		s.Logger().Infof(context.Background(), "starting lambda handler...")
		lambda.Start(s.lambdaStartFunc)
		s.Logger().Infof(context.Background(), "finished lambda handler...")
		return nil
	}
}

// serveHTTP serves until the service context is cancelled or the process gets
// SIGTERM/SIGINT (Cloud Run sends SIGTERM before stopping an instance), then
// drains in-flight requests.
func (s *service) serveHTTP() error {
	base := s.ctx
	if base == nil {
		base = context.Background()
	}
	ctx, stop := signal.NotifyContext(base, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- s.server.ListenAndServe() }()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		// Restore default signal handling so a second SIGTERM/SIGINT
		// during the drain terminates the process.
		stop()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
	defer cancel()
	if err := s.server.Shutdown(shutdownCtx); err != nil {
		return errors.Wrap(err, "http server shutdown")
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *service) Logger() logger.Logger {
	return s.logger
}

func (s *service) IsLocalDebugMode() bool {
	return s.localDebugMode
}

func (s *service) IsRequestDebugEnabled() bool {
	return s.requestDebugMode
}

func (s *service) Port() string {
	return s.port
}

func (s *service) Version() string {
	return s.version
}

func (s *service) GinAdapter() *ginadapter.GinLambda {
	return s.lambdaAdapter
}

func (s *service) ProxyLambdaApiGateway(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	if s.lambdaAdapter == nil {
		return events.APIGatewayProxyResponse{}, errors.Errorf("lambda adapter is not configure, are you using gin adapter?")
	}
	return s.lambdaAdapter.ProxyWithContext(ctx, request)
}

func (s *service) ProxyLambdaFunctionURL(ctx context.Context, request events.LambdaFunctionURLRequest) (any, error) {
	apiGwReq := awsutil.ToAPIGatewayRequest(request)
	if s.lambdaAdapter == nil {
		return events.APIGatewayProxyResponse{}, errors.Errorf("lambda adapter is not configure, are you using gin adapter?")
	}
	res, err := s.lambdaAdapter.ProxyWithContext(ctx, apiGwReq)
	if err != nil {
		return events.LambdaFunctionURLResponse{}, errors.Wrapf(err, "failed to process request")
	}
	return awsutil.ToLambdaFunctionURLResponse(res), nil
}
