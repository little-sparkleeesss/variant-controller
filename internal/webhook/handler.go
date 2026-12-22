// Package webhook 实现 Pod 变更准入 webhook、健康检查与 TLS 服务。
package webhook

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/little-sparkleeesss/variant-controller/internal/config"
	"github.com/little-sparkleeesss/variant-controller/internal/mutate"
	selector "github.com/little-sparkleeesss/variant-controller/internal/select"
	"github.com/little-sparkleeesss/variant-controller/internal/state"
)

// Handler 处理 /mutate 的 AdmissionReview 请求。
// 处理路径中不访问 Kubernetes API，只读取内存快照。
type Handler struct {
	store  *state.Store
	logger *slog.Logger
}

// NewHandler 创建 Handler。
func NewHandler(store *state.Store, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{store: store, logger: logger}
}

// ServeHTTP 实现 http.Handler。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mutate" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	review := h.handleRequest(r)
	writeReview(w, review, h.logger)
}

func (h *Handler) handleRequest(r *http.Request) (review *admissionv1.AdmissionReview) {
	var req *admissionv1.AdmissionRequest
	defer func() {
		if rec := recover(); rec != nil {
			h.logger.Error("处理 AdmissionReview 时发生 panic，按 fail-open 放行", "panic", rec)
			review = allowReview()
			if req != nil {
				review.Response.UID = req.UID
			}
		}
	}()

	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		h.logger.Error("读取 AdmissionReview 请求体失败，按 fail-open 放行", "error", err)
		return allowReview()
	}

	var parsed admissionv1.AdmissionReview
	if err := json.Unmarshal(body, &parsed); err != nil {
		h.logger.Error("解析 AdmissionReview 失败，按 fail-open 放行", "error", err)
		return allowReview()
	}
	req = parsed.Request
	return h.handleReview(&parsed)
}

func (h *Handler) handleReview(review *admissionv1.AdmissionReview) *admissionv1.AdmissionReview {
	if review == nil || review.Request == nil {
		return allowReview()
	}
	resp := h.evaluate(review.Request)
	resp.UID = review.Request.UID
	return &admissionv1.AdmissionReview{Response: resp}
}

func (h *Handler) evaluate(req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	if !isPodCreate(req) {
		return &admissionv1.AdmissionResponse{Allowed: true}
	}

	if len(req.Object.Raw) == 0 {
		h.logger.Error("Pod CREATE 请求缺少 object，按 fail-open 放行")
		return &admissionv1.AdmissionResponse{Allowed: true}
	}
	var pod corev1.Pod
	if err := json.Unmarshal(req.Object.Raw, &pod); err != nil {
		h.logger.Error("解析 Pod 对象失败，按 fail-open 放行", "error", err)
		return &admissionv1.AdmissionResponse{Allowed: true}
	}

	profileName, ok := pod.Annotations[config.ProfileAnnotationKey]
	if !ok {
		return &admissionv1.AdmissionResponse{Allowed: true}
	}

	namespace := req.Namespace
	if namespace == "" {
		namespace = pod.Namespace
	}
	log := h.logger.With("namespace", namespace, "pod", pod.Name, "profile", profileName)

	snap := h.store.Load()
	if snap == nil || !snap.CapabilitiesLoaded || !snap.Ready {
		log.Warn("能力快照尚未初始化，跳过 Pod 改写")
		return &admissionv1.AdmissionResponse{Allowed: true}
	}
	if !snap.ProfilesLoaded[namespace] {
		log.Warn("命名空间 profile 配置尚未成功加载，跳过 Pod 改写")
		return &admissionv1.AdmissionResponse{Allowed: true}
	}
	profile := snap.Profiles[namespace][profileName]
	if profile == nil {
		log.Warn("profile 不存在，跳过 Pod 改写")
		return &admissionv1.AdmissionResponse{Allowed: true}
	}
	variant := selector.Select(profile, snap.CapabilityValues)
	if variant == nil {
		log.Warn("profile 当前没有匹配的变体，跳过 Pod 改写")
		return &admissionv1.AdmissionResponse{Allowed: true}
	}

	mutated, warnings, err := mutate.Apply(&pod, variant)
	for _, warning := range warnings {
		log.Warn("应用变体时出现警告", "variant", variant.Name, "warning", warning)
	}
	if err != nil {
		log.Error("变体无法应用到 Pod，放弃改写", "variant", variant.Name, "error", err)
		return &admissionv1.AdmissionResponse{Allowed: true}
	}

	if mutated.Annotations == nil {
		mutated.Annotations = map[string]string{}
	}
	mutated.Annotations[config.AppliedVariantAnnotationKey] = variant.Name
	mutated.Annotations[config.AppliedHashAnnotationKey] = variant.Hash()

	patch, err := mutate.JSONPatch(&pod, mutated)
	if err != nil {
		log.Error("生成 JSON Patch 失败，按 fail-open 放行", "error", err)
		return &admissionv1.AdmissionResponse{Allowed: true}
	}

	patchType := admissionv1.PatchTypeJSONPatch
	log.Debug("已生成 Pod 变体补丁", "variant", variant.Name, "hash", variant.Hash())
	return &admissionv1.AdmissionResponse{
		Allowed:   true,
		PatchType: &patchType,
		Patch:     patch,
	}
}

func isPodCreate(req *admissionv1.AdmissionRequest) bool {
	if req.Operation != admissionv1.Create {
		return false
	}
	if req.SubResource != "" {
		return false
	}
	if req.Resource.Resource != "" && (req.Resource.Group != "" || req.Resource.Resource != "pods") {
		return false
	}
	if req.Kind.Kind != "" && req.Kind.Kind != "Pod" {
		return false
	}
	return true
}

func allowReview() *admissionv1.AdmissionReview {
	return &admissionv1.AdmissionReview{
		Response: &admissionv1.AdmissionResponse{Allowed: true},
	}
}

func writeReview(w http.ResponseWriter, review *admissionv1.AdmissionReview, logger *slog.Logger) {
	review.APIVersion = "admission.k8s.io/v1"
	review.Kind = "AdmissionReview"
	data, err := json.Marshal(review)
	if err != nil {
		logger.Error("序列化 AdmissionReview 响应失败，返回最小 fail-open 响应", "error", err)
		fallback := `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","response":{"allowed":true}}`
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(fallback))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
