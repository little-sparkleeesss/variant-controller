package webhook

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// CertReloader 在每次 TLS 握手时从磁盘读取证书，实现证书文件变化后自动重载。
type CertReloader struct {
	certFile string
	keyFile  string
	logger   *slog.Logger

	mu    sync.Mutex
	cache *tls.Certificate
}

// NewCertReloader 创建证书加载器。
func NewCertReloader(certFile, keyFile string, logger *slog.Logger) *CertReloader {
	if logger == nil {
		logger = slog.Default()
	}
	return &CertReloader{certFile: certFile, keyFile: keyFile, logger: logger}
}

// Validate 在启动时加载并校验证书与私钥文件，同时预热缓存。
func (r *CertReloader) Validate() error {
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return fmt.Errorf("加载 TLS 证书失败: %w", err)
	}
	r.mu.Lock()
	r.cache = &cert
	r.mu.Unlock()
	return nil
}

// GetCertificate 实现 tls.Config.GetCertificate。
func (r *CertReloader) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		r.mu.Lock()
		cached := r.cache
		r.mu.Unlock()
		if cached != nil {
			r.logger.Warn("重新加载 TLS 证书失败，继续使用上一次有效证书",
				"certFile", r.certFile,
				"keyFile", r.keyFile,
				"error", err,
			)
			return cached, nil
		}
		return nil, fmt.Errorf("加载 TLS 证书失败: %w", err)
	}

	r.mu.Lock()
	r.cache = &cert
	r.mu.Unlock()
	return &cert, nil
}

// NewWebhookServer 创建启用 TLS 的 webhook HTTP server。
func NewWebhookServer(addr string, handler http.Handler, reloader *CertReloader) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS13,
			GetCertificate: reloader.GetCertificate,
		},
	}
}

// NewHealthServer 创建明文健康检查 HTTP server。
func NewHealthServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
}
