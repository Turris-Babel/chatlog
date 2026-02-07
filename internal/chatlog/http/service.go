package http

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/sjzar/chatlog/internal/chatlog/ctx"
	"github.com/sjzar/chatlog/internal/chatlog/database"
	"github.com/sjzar/chatlog/internal/chatlog/mcp"
	"github.com/sjzar/chatlog/internal/errors"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
)

const (
	DefalutHTTPAddr = "127.0.0.1:5030"

	DefaultReadHeaderTimeout = 5 * time.Second
	DefaultReadTimeout       = 15 * time.Second
	DefaultWriteTimeout      = 2 * time.Minute
	DefaultIdleTimeout       = 1 * time.Minute
	DefaultMaxHeaderBytes    = 1 << 20 // 1MB
)

type Service struct {
	ctx *ctx.Context
	db  *database.Service
	mcp *mcp.Service

	router *gin.Engine
	server *http.Server
}

func NewService(ctx *ctx.Context, db *database.Service, mcp *mcp.Service) *Service {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()

	// Handle error from SetTrustedProxies
	if err := router.SetTrustedProxies(nil); err != nil {
		log.Err(err).Msg("Failed to set trusted proxies")
	}

	// Middleware
	router.Use(
		errors.RecoveryMiddleware(),
		errors.ErrorHandlerMiddleware(),
		gin.LoggerWithWriter(log.Logger),
	)

	s := &Service{
		ctx:    ctx,
		db:     db,
		mcp:    mcp,
		router: router,
	}

	s.initRouter()
	return s
}

func (s *Service) Start() error {

	if s.ctx.HTTPAddr == "" {
		s.ctx.HTTPAddr = DefalutHTTPAddr
	}
	if err := s.validateHTTPAddress(); err != nil {
		return err
	}

	s.server = s.newHTTPServer(s.ctx.HTTPAddr)

	go func() {
		// Handle error from Run
		if err := s.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Err(err).Msg("Failed to start HTTP server")
		}
	}()

	log.Info().Msg("Starting HTTP server on " + s.ctx.HTTPAddr)
	log.Info().Msgf("Use header 'X-Chatlog-Token' for /api/v1/* and MCP endpoints (token: %s)", maskToken(s.ctx.APIToken))

	return nil
}

func (s *Service) ListenAndServe() error {

	if s.ctx.HTTPAddr == "" {
		s.ctx.HTTPAddr = DefalutHTTPAddr
	}
	if err := s.validateHTTPAddress(); err != nil {
		return err
	}

	s.server = s.newHTTPServer(s.ctx.HTTPAddr)

	log.Info().Msg("Starting HTTP server on " + s.ctx.HTTPAddr)
	log.Info().Msgf("Use header 'X-Chatlog-Token' for /api/v1/* and MCP endpoints (token: %s)", maskToken(s.ctx.APIToken))
	return s.server.ListenAndServe()
}

func (s *Service) Stop() error {

	if s.server == nil {
		return nil
	}

	// 使用超时上下文优雅关闭
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := s.server.Shutdown(ctx); err != nil {
		log.Debug().Err(err).Msg("Failed to shutdown HTTP server")
		return nil
	}

	log.Info().Msg("HTTP server stopped")
	return nil
}

func (s *Service) GetRouter() *gin.Engine {
	return s.router
}

func (s *Service) newHTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.router,
		ReadHeaderTimeout: DefaultReadHeaderTimeout,
		ReadTimeout:       DefaultReadTimeout,
		WriteTimeout:      DefaultWriteTimeout,
		IdleTimeout:       DefaultIdleTimeout,
		MaxHeaderBytes:    DefaultMaxHeaderBytes,
	}
}

func (s *Service) validateHTTPAddress() error {
	host, _, err := net.SplitHostPort(s.ctx.HTTPAddr)
	if err != nil {
		return fmt.Errorf("invalid HTTP address %q: %w", s.ctx.HTTPAddr, err)
	}

	if host == "" {
		if s.isRemoteHTTPAllowed() {
			log.Warn().Msgf("Binding to all interfaces (%s) with remote access explicitly enabled", s.ctx.HTTPAddr)
			return nil
		}
		return fmt.Errorf("refusing to bind %q: non-loopback binding requires --allow-remote or CHATLOG_ALLOW_REMOTE_HTTP=1", s.ctx.HTTPAddr)
	}

	if isLoopbackHost(host) {
		return nil
	}

	if s.isRemoteHTTPAllowed() {
		log.Warn().Msgf("Binding to non-loopback address %s with remote access explicitly enabled", s.ctx.HTTPAddr)
		return nil
	}

	return fmt.Errorf("refusing to bind non-loopback address %q: pass --allow-remote or set CHATLOG_ALLOW_REMOTE_HTTP=1", s.ctx.HTTPAddr)
}

func (s *Service) isRemoteHTTPAllowed() bool {
	if s.ctx.AllowRemoteHTTP {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CHATLOG_ALLOW_REMOTE_HTTP"))) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func isLoopbackHost(host string) bool {
	h := strings.Trim(host, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func maskToken(token string) string {
	token = strings.TrimSpace(token)
	switch {
	case token == "":
		return "<empty>"
	case len(token) <= 8:
		return "****"
	default:
		return token[:4] + "..." + token[len(token)-4:]
	}
}
