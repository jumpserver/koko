package middleware

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/sessions"

	"github.com/jumpserver/koko/pkg/config"
	"github.com/jumpserver/koko/pkg/logger"

	"github.com/jumpserver/koko/sdk-go/service"
)

const sessionStoreKey = "lion.session.store"

func GinSessionAuth(store sessions.Store) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		ctx.Set(sessionStoreKey, store)
		ctx.Next()
	}
}

func SessionAuth(jmsService *service.JMService) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		store := ctx.MustGet(sessionStoreKey).(sessions.Store)
		cookieSession, err := store.Get(ctx.Request, config.GinSessionName)
		if err != nil {
			slog.Error("[sessions] ERROR!", "err", err)
		}
		if result := cookieSession.Values[config.GinSessionKey]; result != nil {
			if uid, ok := result.(string); ok {
				if user, err := jmsService.GetUserById(uid); err == nil {
					ctx.Set(config.GinCtxUserKey, user)
					return
				}
			}
		}
		logger.Error("Token authentication failed")
		ctx.Status(http.StatusForbidden)
		ctx.Abort()
	}
}
