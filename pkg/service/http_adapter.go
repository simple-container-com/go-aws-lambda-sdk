package service

import (
	"bufio"
	"context"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	echo "github.com/labstack/echo/v4"
	"github.com/pkg/errors"

	"github.com/simple-container-com/go-aws-lambda-sdk/pkg/logger"
)

type HttpWriterFlusher interface {
	http.ResponseWriter
	http.Flusher
	http.Hijacker
}

// normalizeRequestBody restores net/http's empty-body invariant: a handler is
// always handed a non-nil Body, http.NoBody when there is nothing to read.
//
// The Lambda event->request adapters do not honour that. its-felix's getBody
// returns a bare nil io.Reader for an empty payload, and
// http.NewRequestWithContext leaves Request.Body nil when given one, so a
// body-less POST reaches a handler with Body == nil. An unguarded
// json.NewDecoder(c.Request().Body).Decode(&v) then dereferences a nil
// interface and panics — a 502 with no useful log line — where the same code
// under net/http would have returned io.EOF.
//
// Normalising here, once, inside the SDK is what makes every existing call site
// in every dependent service correct without a per-service middleware.
func normalizeRequestBody(r *http.Request) {
	if r != nil && r.Body == nil {
		r.Body = http.NoBody
	}
}

// normalizeBodyGinMiddleware normalises the body for everything the gin engine
// serves — routes, consumer middleware, swagger, NoRoute — not just handlers
// registered through GinAdapter.
func normalizeBodyGinMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		normalizeRequestBody(c.Request)
		c.Next()
	}
}

// normalizeBodyEchoMiddleware is the echo equivalent, installed with Pre() so
// it runs before routing and before any consumer middleware.
func normalizeBodyEchoMiddleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			normalizeRequestBody(c.Request())
			return next(c)
		}
	}
}

// withNormalizedBody is the plain http.Handler equivalent, for the paths that
// bypass both routers (WithVanillaHandler, the Yandex trigger unwrapper).
func withNormalizedBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		normalizeRequestBody(r)
		next.ServeHTTP(w, r)
	})
}

type HttpAdapterRouter interface {
	Use(mw HttpAdapterHandler)
	Any(p string, h HttpAdapterHandler)
	GET(p string, h HttpAdapterHandler)
	POST(p string, h HttpAdapterHandler)
	DELETE(p string, h HttpAdapterHandler)
	PATCH(p string, h HttpAdapterHandler)
	PUT(p string, h HttpAdapterHandler)
	OPTIONS(p string, h HttpAdapterHandler)
	HEAD(p string, h HttpAdapterHandler)
	Group(name string) HttpAdapterRouter
	NoRoute(h HttpAdapterHandler)
}

type HttpAdapterHandler func(h HttpAdapter) error

type HttpAdapter interface {
	Context() context.Context
	SetContext(ctx context.Context)
	SetHeader(name, value string)
	Writer() HttpWriterFlusher
	JSON(code int, obj any)
	RequestBody() io.Reader
	Request() *http.Request
	AbortWithStatus(status int)
	RemoteIP() string
	Query(name string) string
	Param(name string) string
	FormFile(name string) (*multipart.FileHeader, error)
	MultipartForm() (*multipart.Form, error)
	Redirect(code int, location string) error
}

type ginAdapter struct {
	c          *gin.Context
	localDebug bool
	logger     logger.Logger
}

func (g *ginAdapter) Redirect(code int, location string) error {
	g.c.Redirect(code, location)
	return nil
}

func (g *ginAdapter) Param(name string) string {
	return g.c.Param(name)
}

func (g *ginAdapter) Query(name string) string {
	return g.c.Query(name)
}

func (g *ginAdapter) FormFile(name string) (*multipart.FileHeader, error) {
	return g.c.FormFile(name)
}

func (g *ginAdapter) MultipartForm() (*multipart.Form, error) {
	return g.c.MultipartForm()
}

func (g *ginAdapter) SetContext(ctx context.Context) {
	g.c.Request = g.Request().WithContext(ctx)
}

func (g *ginAdapter) AbortWithStatus(status int) {
	g.c.AbortWithStatus(status)
}

func (g *ginAdapter) RemoteIP() string {
	return g.c.RemoteIP()
}

type echoAdapter struct {
	c          echo.Context
	localDebug bool
	logger     logger.Logger
}

func (e *echoAdapter) Redirect(code int, location string) error {
	return e.c.Redirect(code, location)
}

func (e *echoAdapter) Param(name string) string {
	return e.c.Param(name)
}

func (e *echoAdapter) Query(name string) string {
	return e.c.QueryParam(name)
}

func (e *echoAdapter) FormFile(name string) (*multipart.FileHeader, error) {
	return e.c.FormFile(name)
}

func (e *echoAdapter) MultipartForm() (*multipart.Form, error) {
	return e.c.MultipartForm()
}

func (e *echoAdapter) SetContext(ctx context.Context) {
	e.c.SetRequest(e.c.Request().WithContext(ctx))
}

func (e *echoAdapter) AbortWithStatus(status int) {
	e.c.Response().WriteHeader(status)
}

func (e *echoAdapter) RemoteIP() string {
	ip, _, err := net.SplitHostPort(strings.TrimSpace(e.Request().RemoteAddr))
	if err != nil {
		return ""
	}
	return ip
}

func (e *echoAdapter) Context() context.Context {
	return e.c.Request().Context()
}

func (e *echoAdapter) SetHeader(name, value string) {
	e.c.Response().Header().Set(name, value)
}

type withEchoFlusher struct {
	http.ResponseWriter
	c          echo.Context
	localDebug bool
}

func (w *withEchoFlusher) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hijacker.Hijack()
	} else {
		return nil, nil, errors.Errorf("ResponseWriter does not implement http.Hijacker")
	}
}

// Flush is a no-op only on the Lambda runtime, whose streaming writer
// cannot flush; every HTTP-serving start mode flushes.
func (w *withEchoFlusher) Flush() {
	if mode, err := detectStartMode(w.localDebug); err == nil && mode != startModeLambda {
		w.c.Response().Flush()
	}
}

func (e *echoAdapter) Writer() HttpWriterFlusher {
	return &withEchoFlusher{
		ResponseWriter: e.c.Response().Writer,
		c:              e.c,
		localDebug:     e.localDebug,
	}
}

func (e *echoAdapter) JSON(code int, obj any) {
	_ = e.c.JSON(code, obj)
}

func (e *echoAdapter) Request() *http.Request {
	return e.c.Request()
}

func (e *echoAdapter) RequestBody() io.Reader {
	return e.c.Request().Body
}

func EchoAdapter(callback func(c HttpAdapter) error, logger logger.Logger, localDebug bool) func(c echo.Context) error {
	return func(c echo.Context) error {
		normalizeRequestBody(c.Request())
		return callback(&echoAdapter{
			c:          c,
			localDebug: localDebug,
			logger:     logger,
		})
	}
}

func GinAdapter(callback func(c HttpAdapter) error, logger logger.Logger, localDebug bool) func(*gin.Context) {
	return func(g *gin.Context) {
		normalizeRequestBody(g.Request)
		if err := callback(&ginAdapter{
			c:          g,
			localDebug: localDebug,
			logger:     logger,
		}); err != nil {
			logger.Errorf(logger.WithValue(g.Request.Context(), "error", err.Error()), "failed to process request")
			g.AbortWithStatus(500)
		}
	}
}

func GinRouter(engine gin.IRouter, logger logger.Logger, debugMode bool) HttpAdapterRouter {
	return &ginRouter{
		router:     engine,
		localDebug: debugMode,
		logger:     logger,
	}
}

func EchoRouter(engine *echo.Echo, logger logger.Logger, debugMode bool) HttpAdapterRouter {
	return &echoRouter{
		router:     engine,
		logger:     logger,
		localDebug: debugMode,
	}
}

func (g *ginRouter) Use(mw HttpAdapterHandler) {
	g.router.Use(func(c *gin.Context) {
		normalizeRequestBody(c.Request)
		adapter := g.newGinAdapter(c)
		if err := mw(adapter); err != nil {
			c.AbortWithStatus(500)
			g.logger.Errorf(g.logger.WithValue(c.Request.Context(), "error", err.Error()), "error while processing middleware")
			return
		}
		c.Next()
	})
}

type ginRouter struct {
	router     gin.IRouter
	localDebug bool
	logger     logger.Logger
}

func (g *ginRouter) NoRoute(h HttpAdapterHandler) {
	if router, ok := g.router.(*gin.Engine); ok {
		router.NoRoute(GinAdapter(h, g.logger, g.localDebug))
	}
}

func (g *ginRouter) Group(name string) HttpAdapterRouter {
	return GinRouter(g.router.Group(name), g.logger, g.localDebug)
}

func (g *ginRouter) Any(p string, h HttpAdapterHandler) {
	g.router.Any(p, GinAdapter(h, g.logger, g.localDebug))
}

func (g *ginRouter) GET(p string, h HttpAdapterHandler) {
	g.router.GET(p, GinAdapter(h, g.logger, g.localDebug))
}

func (g *ginRouter) POST(p string, h HttpAdapterHandler) {
	g.router.POST(p, GinAdapter(h, g.logger, g.localDebug))
}

func (g *ginRouter) DELETE(p string, h HttpAdapterHandler) {
	g.router.DELETE(p, GinAdapter(h, g.logger, g.localDebug))
}

func (g *ginRouter) PATCH(p string, h HttpAdapterHandler) {
	g.router.PATCH(p, GinAdapter(h, g.logger, g.localDebug))
}

func (g *ginRouter) PUT(p string, h HttpAdapterHandler) {
	g.router.PUT(p, GinAdapter(h, g.logger, g.localDebug))
}

func (g *ginRouter) OPTIONS(p string, h HttpAdapterHandler) {
	g.router.OPTIONS(p, GinAdapter(h, g.logger, g.localDebug))
}

func (g *ginRouter) HEAD(p string, h HttpAdapterHandler) {
	g.router.HEAD(p, GinAdapter(h, g.logger, g.localDebug))
}

func (g *ginRouter) newGinAdapter(c *gin.Context) HttpAdapter {
	return &ginAdapter{
		c:          c,
		localDebug: g.localDebug,
	}
}

type echoRouter struct {
	router     *echo.Echo
	localDebug bool
	logger     logger.Logger
}

func (e *echoRouter) NoRoute(h HttpAdapterHandler) {
	e.router.RouteNotFound("/*", EchoAdapter(h, e.logger, e.localDebug))
}

type echoGroup struct {
	router     *echo.Group
	localDebug bool
	logger     logger.Logger
}

func (e *echoGroup) NoRoute(h HttpAdapterHandler) {
	e.router.RouteNotFound("/*", EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoGroup) Group(name string) HttpAdapterRouter {
	return &echoGroup{
		router:     e.router.Group(name),
		localDebug: e.localDebug,
		logger:     e.logger,
	}
}

func (e *echoRouter) Group(prefix string) HttpAdapterRouter {
	return &echoGroup{
		router:     e.router.Group(prefix),
		localDebug: e.localDebug,
		logger:     e.logger,
	}
}

func (e *echoGroup) Any(p string, h HttpAdapterHandler) {
	e.router.Any(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoGroup) GET(p string, h HttpAdapterHandler) {
	e.router.GET(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoGroup) POST(p string, h HttpAdapterHandler) {
	e.router.POST(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoGroup) DELETE(p string, h HttpAdapterHandler) {
	e.router.DELETE(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoGroup) PATCH(p string, h HttpAdapterHandler) {
	e.router.PATCH(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoGroup) PUT(p string, h HttpAdapterHandler) {
	e.router.PUT(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoGroup) OPTIONS(p string, h HttpAdapterHandler) {
	e.router.OPTIONS(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoGroup) HEAD(p string, h HttpAdapterHandler) {
	e.router.HEAD(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoGroup) Use(mw HttpAdapterHandler) {
	e.router.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if err := EchoAdapter(mw, e.logger, e.localDebug)(c); err != nil {
				return err
			}
			return next(c)
		}
	})
}

func (e *echoRouter) Any(p string, h HttpAdapterHandler) {
	e.router.Any(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoRouter) GET(p string, h HttpAdapterHandler) {
	e.router.GET(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoRouter) POST(p string, h HttpAdapterHandler) {
	e.router.POST(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoRouter) DELETE(p string, h HttpAdapterHandler) {
	e.router.DELETE(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoRouter) PATCH(p string, h HttpAdapterHandler) {
	e.router.PATCH(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoRouter) PUT(p string, h HttpAdapterHandler) {
	e.router.PUT(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoRouter) OPTIONS(p string, h HttpAdapterHandler) {
	e.router.OPTIONS(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoRouter) HEAD(p string, h HttpAdapterHandler) {
	e.router.HEAD(p, EchoAdapter(h, e.logger, e.localDebug))
}

func (e *echoRouter) Use(mw HttpAdapterHandler) {
	e.router.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if err := EchoAdapter(mw, e.logger, e.localDebug)(c); err != nil {
				return err
			}
			return next(c)
		}
	})
}

func (g *ginAdapter) Request() *http.Request {
	return g.c.Request
}

func (g *ginAdapter) Context() context.Context {
	return g.c.Request.Context()
}

func (g *ginAdapter) SetHeader(name, value string) {
	g.c.Writer.Header().Set(name, value)
}

func (g *ginAdapter) Next(h HttpAdapter) {
	g.c.Next()
}

func (g *ginAdapter) Writer() HttpWriterFlusher {
	return g.c.Writer
}

func (g *ginAdapter) JSON(code int, obj any) {
	g.c.JSON(code, obj)
}

func (g *ginAdapter) RequestBody() io.Reader {
	return g.c.Request.Body
}
