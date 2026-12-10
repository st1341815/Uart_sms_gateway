package internal

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/config"
)

// 造一套最小可用的证书：CA + 服务端证书（带上 clientAuth 无关紧要）+ 客户端证书。
// 用 ecdsa P-256，和真实部署同一套算法，几十毫秒的事。
type testPKI struct {
	dir        string
	caFile     string
	certFile   string
	keyFile    string
	clientCert string
	clientKey  string
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成 CA 私钥失败: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("签发 CA 证书失败: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("解析 CA 证书失败: %v", err)
	}

	caFile := filepath.Join(dir, "ca.pem")
	writePEM(t, caFile, "CERTIFICATE", caDER)

	issue := func(name string, serial int64, usage x509.ExtKeyUsage) (string, string) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("生成 %s 私钥失败: %v", name, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatalf("签发 %s 证书失败: %v", name, err)
		}
		certPath := filepath.Join(dir, name+".crt")
		keyPath := filepath.Join(dir, name+".key")
		writePEM(t, certPath, "CERTIFICATE", der)
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatalf("序列化 %s 私钥失败: %v", name, err)
		}
		writePEM(t, keyPath, "EC PRIVATE KEY", keyDER)
		return certPath, keyPath
	}

	serverCert, serverKey := issue("server", 2, x509.ExtKeyUsageServerAuth)
	clientCert, clientKey := issue("client", 3, x509.ExtKeyUsageClientAuth)

	return &testPKI{
		dir: dir, caFile: caFile,
		certFile: serverCert, keyFile: serverKey,
		clientCert: clientCert, clientKey: clientKey,
	}
}

func writePEM(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("创建 %s 失败: %v", path, err)
	}
	defer f.Close()
	if err := pem.Encode(f, &pem.Block{Type: blockType, Bytes: der}); err != nil {
		t.Fatalf("写 %s 失败: %v", path, err)
	}
}

// TestBuildTLSConfig_PlainTLS 只配证书 = 普通 HTTPS，不要求客户端证书。
func TestBuildTLSConfig_PlainTLS(t *testing.T) {
	p := newTestPKI(t)

	cfg, err := buildTLSConfig(config.TLSConfig{CertFile: p.certFile, KeyFile: p.keyFile})
	if err != nil {
		t.Fatalf("期望成功，实际失败: %v", err)
	}
	if len(cfg.Certificates) != 1 {
		t.Fatalf("期望 1 张服务端证书，实际 %d", len(cfg.Certificates))
	}
	if cfg.ClientAuth != tls.NoClientCert {
		t.Fatalf("没配 CA 时不应要求客户端证书，实际 ClientAuth=%v", cfg.ClientAuth)
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion 应为 TLS1.2，实际 %x", cfg.MinVersion)
	}
}

// TestBuildTLSConfig_MTLS 配了 CA 才升级成 mTLS，且必须是「验证」而非「随便出示」。
func TestBuildTLSConfig_MTLS(t *testing.T) {
	p := newTestPKI(t)

	cfg, err := buildTLSConfig(config.TLSConfig{
		CertFile: p.certFile, KeyFile: p.keyFile, ClientCAFile: p.caFile,
	})
	if err != nil {
		t.Fatalf("期望成功，实际失败: %v", err)
	}
	if cfg.ClientAuth != tls.RequireAndVerifyClientCert {
		// RequireAnyClientCert 会让任意自签证书通过，等于没开 mTLS
		t.Fatalf("期望 RequireAndVerifyClientCert，实际 %v", cfg.ClientAuth)
	}
	if cfg.ClientCAs == nil || len(cfg.ClientCAs.Subjects()) == 0 {
		t.Fatalf("ClientCAs 为空，客户端证书链无从校验")
	}
}

// TestBuildTLSConfig_FailsClosed 配置坏了必须报错，不能返回一个「能用但没加密」的配置。
func TestBuildTLSConfig_FailsClosed(t *testing.T) {
	p := newTestPKI(t)

	t.Run("证书文件不存在", func(t *testing.T) {
		if _, err := buildTLSConfig(config.TLSConfig{
			CertFile: filepath.Join(p.dir, "nope.crt"), KeyFile: p.keyFile,
		}); err == nil {
			t.Fatal("证书缺失时应报错")
		}
	})

	t.Run("CA 文件不是 PEM", func(t *testing.T) {
		bad := filepath.Join(p.dir, "bad-ca.pem")
		if err := os.WriteFile(bad, []byte("this is not a certificate"), 0o600); err != nil {
			t.Fatalf("写文件失败: %v", err)
		}
		if _, err := buildTLSConfig(config.TLSConfig{
			CertFile: p.certFile, KeyFile: p.keyFile, ClientCAFile: bad,
		}); err == nil {
			t.Fatal("CA 内容非法时应报错，而不是静默不启用 mTLS")
		}
	})

	t.Run("CA 文件不存在", func(t *testing.T) {
		if _, err := buildTLSConfig(config.TLSConfig{
			CertFile: p.certFile, KeyFile: p.keyFile,
			ClientCAFile: filepath.Join(p.dir, "missing-ca.pem"),
		}); err == nil {
			t.Fatal("CA 路径错时应报错")
		}
	})
}

// TestTLSConfigEnabledAndMTLS 覆盖两个判定函数：TLS 只认「证书+私钥都给了」，
// 少一半必须算没配——半个 TLS 配置没有任何合理的运行时语义。
func TestTLSConfigEnabledAndMTLS(t *testing.T) {
	cases := []struct {
		name    string
		cfg     config.TLSConfig
		enabled bool
		mtls    bool
	}{
		{"全空", config.TLSConfig{}, false, false},
		{"只有证书", config.TLSConfig{CertFile: "a.crt"}, false, false},
		{"只有私钥", config.TLSConfig{KeyFile: "a.key"}, false, false},
		{"证书+私钥", config.TLSConfig{CertFile: "a.crt", KeyFile: "a.key"}, true, false},
		{"证书+私钥+CA", config.TLSConfig{CertFile: "a.crt", KeyFile: "a.key", ClientCAFile: "ca.pem"}, true, true},
		{"只有 CA", config.TLSConfig{ClientCAFile: "ca.pem"}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.cfg.Enabled(); got != c.enabled {
				t.Fatalf("Enabled() = %v, 期望 %v", got, c.enabled)
			}
			if got := c.cfg.MTLS(); got != c.mtls {
				t.Fatalf("MTLS() = %v, 期望 %v", got, c.mtls)
			}
		})
	}
}
