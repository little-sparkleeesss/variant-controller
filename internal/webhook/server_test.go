package webhook

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCertReloaderValidate(t *testing.T) {
	dir := t.TempDir()
	reloader := NewCertReloader(filepath.Join(dir, "missing.crt"), filepath.Join(dir, "missing.key"), testLogger())
	if err := reloader.Validate(); err == nil {
		t.Fatal("证书文件不存在时 Validate 应报错")
	}

	certPath := filepath.Join(dir, "tls.crt")
	keyPath := filepath.Join(dir, "tls.key")
	writeSelfSignedCert(t, certPath, keyPath)
	reloader = NewCertReloader(certPath, keyPath, testLogger())
	if err := reloader.Validate(); err != nil {
		t.Fatalf("合法证书 Validate 失败: %v", err)
	}
}

func TestServerTimeoutsConfigured(t *testing.T) {
	webhookServer := NewWebhookServer(":0", http.NewServeMux(), NewCertReloader("", "", testLogger()))
	if webhookServer.ReadTimeout <= 0 || webhookServer.WriteTimeout <= 0 || webhookServer.IdleTimeout <= 0 {
		t.Fatalf("webhook server 应配置读写与空闲超时: %+v", webhookServer)
	}
	healthServer := NewHealthServer(":0", http.NewServeMux())
	if healthServer.ReadTimeout <= 0 || healthServer.WriteTimeout <= 0 || healthServer.IdleTimeout <= 0 {
		t.Fatalf("health server 应配置读写与空闲超时: %+v", healthServer)
	}
}

func writeSelfSignedCert(t *testing.T, certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "variant-controller"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("生成证书失败: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("序列化私钥失败: %v", err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("写入证书失败: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("写入私钥失败: %v", err)
	}
}
