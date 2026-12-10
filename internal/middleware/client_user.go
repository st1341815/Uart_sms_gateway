package middleware

import (
	"net/http"
	"strings"

	"github.com/dushixiang/uart_sms_forwarder/internal/service"
	"github.com/dushixiang/uart_sms_forwarder/internal/util"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// ContextKeyClientUsername 客户端「用户登录态」在 echo.Context 里的 key。
const ContextKeyClientUsername = "client_username"

// ClientUserAuth 安卓客户端的账号登录态中间件（第二层闸门）。
//
// 两层职责必须分清，否则会做出「设备 == 用户」的错误模型：
//
//	ClientAuth（第一层，签名）  → 证明请求来自一台被授权的 App 实例
//	ClientUserAuth（本中间件）  → 证明当前操作的人是哪个账号
//
// 设备签名再强也回答不了「现在是谁在用这台手机」：手机可以借人、可以丢，
// 而吊销设备是「事后」动作，不是「事前」授权。
//
// required=false 时的行为（默认）：没带 token 就放行，带了就必须有效。
// 这样旧版 App 不受影响，新版 App 一旦登录就自动进入受控状态；
// 且「带了过期 token 却被当成匿名放行」这种半吊子状态不会出现——
// 那种状态最坑人，客户端会以为登录还在。
func ClientUserAuth(secret string, required bool, logger *zap.Logger) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			authHeader := c.Request().Header.Get("Authorization")
			if strings.TrimSpace(authHeader) == "" {
				if !required {
					return next(c)
				}
				return respondAuthError(c, service.NewAPIError(
					http.StatusUnauthorized, "MISSING_TOKEN",
					"未登录：请先 POST /client/v1/login 换取 token，再带 Authorization: Bearer <token>"))
			}

			parts := strings.SplitN(authHeader, " ", 2)
			if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || strings.TrimSpace(parts[1]) == "" {
				// 与 JWTMiddleware 同样的纪律：只记长度，绝不落 token 原文
				logger.Warn("客户端 Authorization 格式错误", zap.Int("length", len(authHeader)))
				return respondAuthError(c, service.NewAPIError(
					http.StatusUnauthorized, "TOKEN_MALFORMED", "Authorization 必须是 Bearer <token>"))
			}

			claims, err := util.VerifyToken(strings.TrimSpace(parts[1]), secret)
			if err != nil {
				logger.Warn("客户端 token 验证失败", zap.String("reason", err.Error()))
				return respondAuthError(c, service.NewAPIError(
					http.StatusUnauthorized, "TOKEN_INVALID", "登录已过期，请重新登录"))
			}

			c.Set(ContextKeyClientUsername, claims.Username)
			return next(c)
		}
	}
}

// GetClientUsername 取出中间件放进来的登录账号。未登录（required=false 且没带 token）返回空串。
func GetClientUsername(c echo.Context) string {
	if v, ok := c.Get(ContextKeyClientUsername).(string); ok {
		return v
	}
	return ""
}
