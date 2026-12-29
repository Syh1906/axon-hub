package server

import (
	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/server/middleware"
)

func registerCodexRoutes(server *Server, inferenceRoot *gin.RouterGroup, handlers Handlers, services Services) {
	common := []gin.HandlerFunc{
		middleware.WithIPBlocklist(services.SystemService),
		handlers.CodexCompatibility.Enabled,
		middleware.WithStrictAPIKeyConfig(services.AuthService, nil),
		middleware.WithSource(request.SourceAPI),
	}
	timed := server.Group("/codex", middleware.WithTimeout(server.Config.LLMRequestTimeout), middleware.WithInferenceDeadline())
	timed.Use(common...)
	account := timed.Group("", requestTracking(server, services)...)
	account.GET("/v1/user-auth-credential/whoami", handlers.CodexCompatibility.Whoami)
	account.GET("/api/codex/accounts/check", handlers.CodexCompatibility.AccountsCheck)
	httpGroup := inferenceRoot.Group("/codex", common...)
	httpGroup.Use(middleware.RequireInferenceScope)
	httpGroup.Use(requestTracking(server, services)...)
	httpGroup.POST("/images/generations", handlers.OpenAI.CreateImage)
	httpGroup.POST("/images/edits", handlers.OpenAI.CreateImageEdit)
	httpGroup.POST("/responses", handlers.OpenAI.CreateResponse)
	websocketGroup := server.Group("/codex", common...)
	websocketGroup.Use(middleware.RequireInferenceScope)
	websocketGroup.Use(requestTracking(server, services)...)
	websocketGroup.GET("/responses", handlers.OpenAI.CreateResponseWebSocket(server.Config.LLMRequestTimeout))
}
