package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/fx"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/api"
	"github.com/looplj/axonhub/internal/server/backup"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/datatransfer"
	"github.com/looplj/axonhub/internal/server/dependencies"
	"github.com/looplj/axonhub/internal/server/events"
	"github.com/looplj/axonhub/internal/server/gc"
	"github.com/looplj/axonhub/internal/server/gql"
	"github.com/looplj/axonhub/internal/server/gql/openapi"
	"github.com/looplj/axonhub/internal/server/gql/selfusage"
	"github.com/looplj/axonhub/internal/server/lifecycle"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/internal/server/plugin"
	"github.com/looplj/axonhub/internal/server/safeguards"
	"github.com/looplj/axonhub/internal/server/scheduler"
	"github.com/looplj/axonhub/internal/server/video_storage"
	"github.com/looplj/axonhub/internal/tracing"
)

func New(config Config) *Server {
	if !config.Debug {
		gin.SetMode(gin.ReleaseMode)
	}

	engine := gin.New()
	serverLifetime := lifecycle.New()
	engine.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(serverLifetime.Attach(c.Request.Context()))
		c.Next()
	})

	// Gin trusts all proxies by default. Never inherit that unsafe default:
	// forwarded client IP headers must only be honored for explicitly configured
	// proxy networks, otherwise IP access controls and API-key IP restrictions
	// can be bypassed with a forged request header.
	if err := engine.SetTrustedProxies(config.TrustedProxies); err != nil {
		panic(fmt.Errorf("invalid server.trusted_proxies: %w", err))
	}

	// Set max multipart memory for file uploads (e.g., backup restore).
	// Default 32 MB may be insufficient for large backup files.
	if config.MaxMultipartMemory > 0 {
		engine.MaxMultipartMemory = int64(config.MaxMultipartMemory)
	}

	engine.Use(middleware.Recovery())

	return &Server{
		Config:   config,
		Engine:   engine,
		lifetime: serverLifetime,
	}
}

type Server struct {
	*gin.Engine

	Config   Config
	server   *http.Server
	addr     string
	lifetime *lifecycle.Manager
}

func (srv *Server) Run() error {
	log.Info(context.Background(), "run server",
		log.String("name", srv.Config.Name),
		log.String("host", srv.Config.Host),
		log.Int("port", srv.Config.Port),
	)
	addr := fmt.Sprintf("%s:%d", srv.Config.Host, srv.Config.Port)
	srv.server = &http.Server{
		Addr:         addr,
		Handler:      srv.Engine,
		ReadTimeout:  srv.Config.ReadTimeout,
		WriteTimeout: responseWriteTimeout(srv.Config),
	}
	srv.addr = addr

	err := srv.server.ListenAndServe()
	if err != nil {
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}

		return err
	}

	return nil
}

func responseWriteTimeout(config Config) time.Duration {
	timeout := max(config.RequestTimeout, config.LLMRequestTimeout, config.ChannelTestTimeout)
	if timeout <= 0 {
		return 0
	}
	return timeout + middleware.InferenceDeliveryWindow
}

// Shutdown cancels upgraded connections immediately: a single-instance
// replacement cannot start listening until the old process exits.
func (srv *Server) Shutdown(ctx context.Context) error {
	srv.lifetime.Shutdown(nil)
	var err error
	if srv.server != nil {
		err = srv.server.Shutdown(ctx)
	}
	if srv.lifetime != nil {
		err = errors.Join(err, srv.lifetime.WaitHandlers(ctx), srv.lifetime.WaitDetached(ctx))
	}
	return err
}

// DrainAndShutdown is only for a handoff with another listener serving new traffic.
func (srv *Server) DrainAndShutdown(ctx context.Context) error {
	drainCtx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		// Forced socket cancellation must leave time for accounting cleanup.
		reserve := min(5*time.Second, max(0, time.Until(deadline)/5))
		var cancel context.CancelFunc
		drainCtx, cancel = context.WithDeadline(ctx, deadline.Add(-reserve))
		defer cancel()
	}
	if srv.lifetime != nil {
		srv.lifetime.BeginDrain()
	}
	var err error
	if srv.server != nil {
		err = srv.server.Shutdown(drainCtx)
	}
	if srv.lifetime != nil {
		err = errors.Join(err, srv.lifetime.WaitHandlers(drainCtx), srv.lifetime.WaitDetached(drainCtx))
		srv.lifetime.Shutdown(err)
	}
	if err != nil && srv.server != nil {
		err = errors.Join(err, srv.server.Close())
	}
	if srv.lifetime != nil {
		err = errors.Join(err, srv.lifetime.WaitHandlers(ctx), srv.lifetime.WaitDetached(ctx))
	}
	if err != nil {
		return fmt.Errorf("server shutdown did not drain cleanly: %w", err)
	}
	return nil
}

func Run(opts ...fx.Option) {
	constructors := []any{
		openapi.NewGraphqlHandlers,
		selfusage.NewGraphqlHandlers,
		gql.NewGraphqlHandlers,
		gc.NewWorker,
		New,
		NewIPAccessControlRuntime,
	}

	app := fx.New(
		append([]fx.Option{
			fx.NopLogger,
			fx.Provide(constructors...),
			dependencies.Module,
			scheduler.Module,
			biz.Module,
			orchestrator.Module,
			events.Module,
			plugin.Module,
			backup.Module,
			datatransfer.Module,
			video_storage.Module,
			api.Module,
			fx.Provide(fx.Annotate(func(cfg Config) string { return cfg.PublicURL }, fx.ResultTags(`name:"public_url"`))),
			fx.Provide(func(cfg Config) safeguards.Config { return cfg.Safeguards }),
			fx.Provide(func(cfg Config) api.SSEKeepAliveConfig {
				return api.SSEKeepAliveConfig{
					Enabled:  cfg.SSEKeepAlive.Enabled,
					Interval: cfg.SSEKeepAlive.Interval,
				}
			}),
			fx.Provide(func(cfg Config) orchestrator.ChannelTestTimeout {
				return orchestrator.ChannelTestTimeout(cfg.ChannelTestTimeout)
			}),
			fx.Invoke(func(cfg log.Config) {
				log.SetGlobalConfig(cfg)
				tracing.SetupLogger(log.GetGlobalLogger())
				slog.SetDefault(log.GetGlobalLogger().AsSlog())
			}),
			fx.Invoke(func(usageLogSvc *biz.UsageLogService) {
				usageLogSvc.OnUsageLogCreated = gql.InvalidateAllTimeTokenStatsCache
			}),
			fx.Invoke(func(cfg Config) {
				if cfg.Dashboard.AllTimeTokenStatsSoftTTL > 0 && cfg.Dashboard.AllTimeTokenStatsHardTTL > 0 {
					gql.SetTokenStatsCacheTTL(cfg.Dashboard.AllTimeTokenStatsSoftTTL, cfg.Dashboard.AllTimeTokenStatsHardTTL)
				}
			}),
			fx.Invoke(func(lc fx.Lifecycle, worker *gc.Worker, s *scheduler.Scheduler) {
				lc.Append(fx.Hook{
					OnStart: func(ctx context.Context) error {
						return worker.RegisterScheduledTasks(ctx, s)
					},
				})
			}),
			fx.Invoke(SetupRoutes),
			fx.Invoke(registerPprof),
		}, opts...)...,
	)
	app.Run()
}
