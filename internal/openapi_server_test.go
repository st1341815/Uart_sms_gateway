package internal

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// buildIPExtractor 是各 handler 判断来源 IP 的唯一入口：
// AK/SK 的 IP 白名单、「同 IP 登录失败次数」、审计日志全靠它。
// 规则错一条，这些基于来源 IP 的防护就整体失效，所以单独钉住行为。
func TestBuildIPExtractor(t *testing.T) {
	cases := []struct {
		name         string
		trustedProxy string
		remoteAddr   string
		realIP       string
		xff          string
		want         string
	}{
		{"未配置反代：用 TCP 对端", "", "203.0.113.9:1234", "", "", "203.0.113.9"},
		{"未配置反代：X-Real-IP 必须忽略", "", "203.0.113.9:1234", "1.1.1.1", "", "203.0.113.9"},
		{"未配置反代：XFF 必须忽略", "", "203.0.113.9:1234", "", "9.9.9.9, 8.8.8.8", "203.0.113.9"},
		{"可信反代：优先 X-Real-IP", "127.0.0.1", "127.0.0.1:5000", "198.51.100.7", "9.9.9.9", "198.51.100.7"},
		{"可信反代：无 X-Real-IP 时取 XFF 首段", "127.0.0.1", "127.0.0.1:5000", "", "198.51.100.7, 10.0.0.1", "198.51.100.7"},
		{"可信反代：两头都没有则用对端", "127.0.0.1", "127.0.0.1:5000", "", "", "127.0.0.1"},
		{"非可信来源：伪造的头必须被忽略", "127.0.0.1", "203.0.113.9:1234", "1.1.1.1", "2.2.2.2", "203.0.113.9"},
		{"配置带空格也算可信", " 127.0.0.1 ", "127.0.0.1:5000", "198.51.100.7", "", "198.51.100.7"},
		{"RemoteAddr 无端口时直接用原值", "", "203.0.113.9", "", "", "203.0.113.9"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			extract := buildIPExtractor(c.trustedProxy)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = c.remoteAddr
			if c.realIP != "" {
				req.Header.Set("X-Real-IP", c.realIP)
			}
			if c.xff != "" {
				req.Header.Set("X-Forwarded-For", c.xff)
			}
			if got := extract(req); got != c.want {
				t.Fatalf("来源 IP = %q，期望 %q", got, c.want)
			}
		})
	}
}
