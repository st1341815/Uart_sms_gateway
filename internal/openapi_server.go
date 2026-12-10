package internal

import (
    "net"
    "net/http"
    "strings"
    "time"

    "github.com/dushixiang/uart_sms_forwarder/config"
    "github.com/labstack/echo/v4"
    echomiddleware "github.com/labstack/echo/v4/middleware"
    "go.uber.org/zap"
)

// startOpenAPIListener 启动「App 专用」独立端口的 HTTP 服务。
//
// 设计要点：
//   - 全新 echo 实例，只挂 /openapi 与 /health —— 绝不复用主实例，
//     否则静态资源、/api/* 管理接口会跟着一起暴露在新端口上，隔离形同虚设。
//   - 监听失败只记日志、不 panic 主进程：独立端口的可用性不能拖垮管理台。
//   - 用 net.Listen 先同步 bind 再交给 goroutine，端口被占能在启动日志里
//     直接看到，而不是等到第一个请求才发现。
func startOpenAPIListener(cfg config.OpenAPIConfig, handlers *Handlers, logger *zap.Logger) {
    addr := strings.TrimSpace(cfg.ListenAddr)
    if addr == "" {
        logger.Info("开放接口独立端口未启用（App.OpenAPI.ListenAddr 为空）")
        return
    }

    mini := echo.New()
    mini.HideBanner = true
    mini.HidePort = true
    // IPExtractor 决定 c.RealIP() 的结果，也是各 handler 判断来源 IP 的唯一入口。
    // 默认的 XFF 解析会无条件信任请求头，等于把 IP 白名单和登录限流交给客户端。
    mini.IPExtractor = buildIPExtractor(cfg.TrustedProxy)

    mini.Use(echomiddleware.Recover())
    // 与主端口保持一致：本项目所有接口都是小 JSON。
    mini.Use(echomiddleware.BodyLimit("64K"))

    mini.GET("/health", func(c echo.Context) error {
        return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
    })

    // 只挂开放接口。App 的业务路由（阶段 4 起）会加在这里，
    // 但必须逐个显式注册，禁止 Group("/api") 一挂了之。
    openapi := mini.Group("/openapi")
    openapi.POST("/v1/sms/send", handlers.OpenAPI.Send)
    openapi.GET("/v1/templates", handlers.OpenAPI.ListTemplates)

    // 安卓客户端接口。走公网的手机连这里，不连主端口——
    // 主端口挂着一整套 JWT 管理接口和 SPA 静态资源，能少暴露一层是一层。
    registerClientRoutes(mini.Group("/client/v1"), handlers, handlers.ClientUserAuth)

    listener, err := net.Listen("tcp", addr)
    if err != nil {
        logger.Error("开放接口独立端口监听失败，已跳过（主端口不受影响）",
            zap.String("addr", addr), zap.Error(err))
        return
    }

    srv := &http.Server{
        Handler:           mini,
        ReadHeaderTimeout: 10 * time.Second,
        IdleTimeout:       60 * time.Second,
    }

    logger.Info("开放接口独立端口已启动",
        zap.String("addr", addr),
        zap.String("trusted_proxy", strings.TrimSpace(cfg.TrustedProxy)))

    go func() {
        if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
            logger.Error("开放接口独立端口服务异常退出",
                zap.String("addr", addr), zap.Error(err))
        }
    }()
}

// buildIPExtractor 构造来源 IP 解析器。
//
// 规则只有一条：只有来自 trustedProxy 的连接才允许读 X-Real-IP / X-Forwarded-For；
// 其余一律用 TCP 连接的对端地址。否则任何人都能伪造头，
// 让 IP 白名单和「同 IP 登录失败次数」失效。
func buildIPExtractor(trustedProxy string) echo.IPExtractor {
    trusted := strings.TrimSpace(trustedProxy)
    return func(req *http.Request) string {
        host, _, err := net.SplitHostPort(req.RemoteAddr)
        if err != nil {
            host = req.RemoteAddr
        }
        if trusted != "" && host == trusted {
            if realIP := strings.TrimSpace(req.Header.Get("X-Real-IP")); realIP != "" {
                return realIP
            }
            if xff := req.Header.Get("X-Forwarded-For"); xff != "" {
                if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
                    return first
                }
            }
        }
        return host
    }
}
