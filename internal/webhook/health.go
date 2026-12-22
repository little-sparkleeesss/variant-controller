package webhook

import (
	"log/slog"
	"net/http"

	"github.com/little-sparkleeesss/variant-controller/internal/state"
)

// NewHealthHandler 创建 /healthz 与 /readyz 处理器。
// /readyz 只依赖 capabilities 配置和能力快照，不依赖任何 profile ConfigMap。
func NewHealthHandler(store *state.Store, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		snap := store.Load()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if snap != nil && snap.CapabilitiesLoaded && snap.Ready {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
			return
		}
		logger.Debug("readyz 未就绪")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("not ready\n"))
	})
	return mux
}
