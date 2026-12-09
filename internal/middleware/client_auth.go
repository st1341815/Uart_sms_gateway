package middleware

import (
	"bytes"
	"io"
	"net/http"

	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/service"
	"github.com/labstack/echo/v4"
)

// ContextKeyClientDevice 认证通过的客户端设备在 echo.Context 里的 key。
const ContextKeyClientDevice = "client_device"

// maxClientBody 客户端接口的请求体上限。
// 这些接口全是小 JSON（注册 / 查询 / 发短信），64 KB 已经非常宽松。
const maxClientBody = 64 * 1024

// ClientAuth 安卓客户端签名认证中间件（ECDSA P-256）。
//
// 为什么在中间件里读 body：签名覆盖 BODY_SHA256，而 echo 的 body 是一次性读取的。
// 这里读完必须立刻复原，否则下游 handler 拿到的是空 body，表现为「签名过了但报文是空的」。
func ClientAuth(auth *service.ClientAuthService) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			req := c.Request()

			body, err := io.ReadAll(io.LimitReader(req.Body, maxClientBody))
			if err != nil {
				return respondAuthError(c, service.NewAPIError(
					http.StatusBadRequest, "BAD_BODY", "读取请求体失败"))
			}
			req.Body = io.NopCloser(bytes.NewReader(body))

			dev, err := auth.Verify(req.Context(), service.VerifyInput{
				DeviceID:    req.Header.Get("X-Device-Id"),
				Timestamp:   req.Header.Get("X-Timestamp"),
				Nonce:       req.Header.Get("X-Nonce"),
				Signature:   req.Header.Get("X-Signature"),
				Method:      req.Method,
				Path:        req.URL.Path,
				SortedQuery: service.SortedQuery(req.URL.Query()),
				BodySHA256:  service.SHA256Hex(body),
				ClientIP:    c.RealIP(),
			})
			if err != nil {
				return respondAuthError(c, err)
			}

			c.Set(ContextKeyClientDevice, dev)
			return next(c)
		}
	}
}

// GetClientDevice 取出中间件放进来的设备。未经过 ClientAuth 时返回 nil。
func GetClientDevice(c echo.Context) *models.ClientDevice {
	if v, ok := c.Get(ContextKeyClientDevice).(*models.ClientDevice); ok {
		return v
	}
	return nil
}

// clientAuthResponse 认证失败的响应体，字段与 /openapi 保持一致，
// 让客户端只需要写一套错误解析。
type clientAuthResponse struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func respondAuthError(c echo.Context, err error) error {
	e := service.AsAPIError(err)
	return c.JSON(e.HTTPStatus, clientAuthResponse{
		Success: false,
		Code:    e.Code,
		Message: e.Message,
	})
}
