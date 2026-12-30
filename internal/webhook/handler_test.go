package webhook

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/little-sparkleeesss/variant-controller/internal/config"
	"github.com/little-sparkleeesss/variant-controller/internal/state"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testStore(t *testing.T, caps map[string]bool, profileYAML string) *state.Store {
	t.Helper()
	capsConfig := config.Capabilities{}
	for name := range caps {
		capsConfig[name] = &config.Capability{AnyOf: []config.Predicate{}}
	}
	profile, err := config.ParseProfile([]byte(profileYAML), capsConfig)
	if err != nil {
		t.Fatalf("解析测试 profile 失败: %v", err)
	}
	store := state.NewStore()
	store.Store(&state.Snapshot{
		CapabilitiesLoaded: true,
		CapabilityValues:   caps,
		Ready:              true,
		EnabledNamespaces:  map[string]struct{}{"ns": {}},
		Profiles: map[string]map[string]*config.Profile{
			"ns": {"app": profile},
		},
		ProfilesLoaded: map[string]bool{"ns": true},
	})
	return store
}

func testPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "app-pod",
			Namespace: "ns",
			Annotations: map[string]string{
				config.ProfileAnnotationKey: "app",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "main", Image: "ghcr.io/example/app:v1"},
			},
		},
	}
}

func makeReview(t *testing.T, operation admissionv1.Operation, pod *corev1.Pod) *admissionv1.AdmissionReview {
	t.Helper()
	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatal(err)
	}
	return &admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
		Request: &admissionv1.AdmissionRequest{
			UID:       types.UID("uid-1"),
			Namespace: "ns",
			Operation: operation,
			Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
			Object:    runtime.RawExtension{Raw: raw},
		},
	}
}

func doRequest(t *testing.T, handler http.Handler, body []byte) *admissionv1.AdmissionReview {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 HTTP 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	var review admissionv1.AdmissionReview
	if err := json.Unmarshal(rec.Body.Bytes(), &review); err != nil {
		t.Fatalf("响应不是合法 AdmissionReview: %v\n%s", err, rec.Body.String())
	}
	if review.Response == nil {
		t.Fatalf("响应缺少 response: %s", rec.Body.String())
	}
	return &review
}

func sendReview(t *testing.T, handler http.Handler, review *admissionv1.AdmissionReview) *admissionv1.AdmissionResponse {
	t.Helper()
	body, err := json.Marshal(review)
	if err != nil {
		t.Fatal(err)
	}
	resp := doRequest(t, handler, body).Response
	if !resp.Allowed {
		t.Fatal("webhook 绝不能拒绝 Pod 创建")
	}
	return resp
}

func TestWebhookMutatesPod(t *testing.T) {
	store := testStore(t, map[string]bool{"nvidia": true}, `
variants:
  - name: cuda
    requires: [nvidia]
    containers:
      main:
        imageSuffix: "-cuda"
        limits:
          nvidia.com/gpu: "1"
  - name: cpu
    requires: []
`)
	handler := NewHandler(store, testLogger())
	resp := sendReview(t, handler, makeReview(t, admissionv1.Create, testPod()))

	if resp.UID != types.UID("uid-1") {
		t.Fatalf("UID 应原样返回，得到 %q", resp.UID)
	}
	if resp.PatchType == nil || *resp.PatchType != admissionv1.PatchTypeJSONPatch {
		t.Fatalf("PatchType 应为 JSONPatch: %v", resp.PatchType)
	}
	if len(resp.Patch) == 0 {
		t.Fatal("应有 JSON Patch")
	}
	var ops []struct {
		Op    string          `json:"op"`
		Path  string          `json:"path"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(resp.Patch, &ops); err != nil {
		t.Fatalf("patch 非法: %v", err)
	}
	values := map[string]string{}
	for _, op := range ops {
		switch op.Path {
		case "/metadata/annotations/" + escapePath(config.AppliedVariantAnnotationKey):
			values["variant"] = string(op.Value)
		case "/metadata/annotations/" + escapePath(config.AppliedHashAnnotationKey):
			values["hash"] = string(op.Value)
		case "/spec/containers/0/image":
			values["image"] = string(op.Value)
		}
	}
	if values["variant"] != `"cuda"` || values["hash"] == "" {
		t.Fatalf("应写入 applied 注解并选择 cuda 变体: %v\npatch=%s", values, resp.Patch)
	}
	if values["image"] != `"ghcr.io/example/app:v1-cuda"` {
		t.Fatalf("镜像应追加 -cuda: %v", values)
	}
}

func escapePath(s string) string {
	// annotations 的 key 会被 JSON Pointer 转义；这里仅用于匹配路径。
	out := ""
	for _, r := range s {
		switch r {
		case '~':
			out += "~0"
		case '/':
			out += "~1"
		default:
			out += string(r)
		}
	}
	return out
}

func TestWebhookSkipsWithoutProfileAnnotation(t *testing.T) {
	store := testStore(t, map[string]bool{}, `
variants:
  - name: cpu
    requires: []
`)
	pod := testPod()
	delete(pod.Annotations, config.ProfileAnnotationKey)
	handler := NewHandler(store, testLogger())
	resp := sendReview(t, handler, makeReview(t, admissionv1.Create, pod))
	if resp.Patch != nil || resp.PatchType != nil {
		t.Fatal("没有 profile 注解时不应返回 patch")
	}
}

func TestWebhookIgnoresNonPodCreate(t *testing.T) {
	store := testStore(t, map[string]bool{}, `
variants:
  - name: cpu
    requires: []
`)
	handler := NewHandler(store, testLogger())

	updateReview := makeReview(t, admissionv1.Update, testPod())
	resp := sendReview(t, handler, updateReview)
	if resp.Patch != nil {
		t.Fatal("非 CREATE 不应返回 patch")
	}

	otherReview := makeReview(t, admissionv1.Create, testPod())
	otherReview.Request.Resource.Resource = "deployments"
	otherReview.Request.Kind.Kind = "Deployment"
	resp = sendReview(t, handler, otherReview)
	if resp.Patch != nil {
		t.Fatal("非 Pod 资源不应返回 patch")
	}
}

func TestWebhookFailOpenWhenNotReadyOrMissingProfile(t *testing.T) {
	emptyStore := state.NewStore()
	handler := NewHandler(emptyStore, testLogger())
	resp := sendReview(t, handler, makeReview(t, admissionv1.Create, testPod()))
	if resp.Patch != nil {
		t.Fatal("能力快照未初始化时不应返回 patch")
	}

	store := testStore(t, map[string]bool{}, `
variants:
  - name: cpu
    requires: []
`)
	badProfile := testPod()
	badProfile.Annotations[config.ProfileAnnotationKey] = "missing"
	handler = NewHandler(store, testLogger())
	resp = sendReview(t, handler, makeReview(t, admissionv1.Create, badProfile))
	if resp.Patch != nil {
		t.Fatal("profile 不存在时不应返回 patch")
	}

	// 命名空间未加载。
	podOtherNS := testPod()
	podOtherNS.Namespace = "other"
	reviewOtherNS := makeReview(t, admissionv1.Create, podOtherNS)
	reviewOtherNS.Request.Namespace = "other"
	resp = sendReview(t, handler, reviewOtherNS)
	if resp.Patch != nil {
		t.Fatal("命名空间 profile 未加载时不应返回 patch")
	}
}

func TestWebhookNoMatchingVariant(t *testing.T) {
	store := testStore(t, map[string]bool{"nvidia": false}, `
variants:
  - name: cuda
    requires: [nvidia]
`)
	handler := NewHandler(store, testLogger())
	resp := sendReview(t, handler, makeReview(t, admissionv1.Create, testPod()))
	if resp.Patch != nil {
		t.Fatal("没有匹配变体时不应返回 patch")
	}
}

func TestWebhookImageSuffixFailureAbandonsPod(t *testing.T) {
	store := testStore(t, map[string]bool{}, `
variants:
  - name: cuda
    requires: []
    containers:
      main:
        imageSuffix: "-cuda"
`)
	pod := testPod()
	pod.Spec.Containers[0].Image = "ghcr.io/example/app@sha256:abcdef"
	handler := NewHandler(store, testLogger())
	resp := sendReview(t, handler, makeReview(t, admissionv1.Create, pod))
	if resp.Patch != nil || resp.PatchType != nil {
		t.Fatalf("imageSuffix 失败时应整体放弃改写: %+v", resp)
	}
}

func TestWebhookMissingContainerStillApplied(t *testing.T) {
	store := testStore(t, map[string]bool{}, `
variants:
  - name: cpu
    requires: []
    containers:
      missing:
        image: foo:v1
`)
	handler := NewHandler(store, testLogger())
	resp := sendReview(t, handler, makeReview(t, admissionv1.Create, testPod()))
	if len(resp.Patch) == 0 {
		t.Fatal("容器不存在仅警告，仍应写入注解并返回 patch")
	}
	if !bytes.Contains(resp.Patch, []byte(config.AppliedVariantAnnotationKey)) {
		t.Fatalf("patch 应包含 %s 注解: %s", config.AppliedVariantAnnotationKey, resp.Patch)
	}
}

func TestWebhookIdempotentAndOverwritesExistingAnnotations(t *testing.T) {
	store := testStore(t, map[string]bool{}, `
variants:
  - name: cpu
    requires: []
    containers:
      main:
        env:
          MODE: cpu
`)
	pod := testPod()
	pod.Annotations[config.AppliedVariantAnnotationKey] = "old"
	pod.Annotations[config.AppliedHashAnnotationKey] = "old-hash"
	handler := NewHandler(store, testLogger())
	review := makeReview(t, admissionv1.Create, pod)

	resp1 := sendReview(t, handler, review)
	resp2 := sendReview(t, handler, review)
	if len(resp1.Patch) == 0 {
		t.Fatal("应返回 patch")
	}
	if !bytes.Equal(resp1.Patch, resp2.Patch) {
		t.Fatalf("相同请求多次调用应返回相同 patch:\n%v\n%v", resp1.Patch, resp2.Patch)
	}
	if !bytes.Contains(resp1.Patch, []byte(`"cpu"`)) {
		t.Fatalf("应覆盖旧 variant-applied: %s", resp1.Patch)
	}
}

func TestWebhookPanicFailOpenPreservesUID(t *testing.T) {
	// nil store 会在 evaluate 中触发 panic，验证 panic 恢复路径仍回填 request UID。
	handler := NewHandler(nil, testLogger())
	resp := sendReview(t, handler, makeReview(t, admissionv1.Create, testPod()))
	if resp.UID != types.UID("uid-1") {
		t.Fatalf("panic 恢复后应保留 request UID，得到 %q", resp.UID)
	}
	if resp.Patch != nil {
		t.Fatal("panic 恢复后不应返回 patch")
	}
}

func TestWebhookFailOpenPreservesUIDOnBadRequestBody(t *testing.T) {
	handler := NewHandler(testStore(t, map[string]bool{}, "variants: []"), testLogger())

	cases := []struct {
		name string
		body []byte
		want types.UID
	}{
		{
			name: "字段类型错误但 uid 已解析",
			body: []byte(`{"request":{"uid":"uid-type-err","namespace":123,"operation":"CREATE"}}`),
			want: "uid-type-err",
		},
		{
			name: "字段类型错误且 uid 在出错字段之后",
			body: []byte(`{"request":{"operation":"CREATE","object":{"metadata":{"labels":{"a":123}}},"uid":"uid-after-err"}}`),
			want: "uid-after-err",
		},
		{
			name: "请求体超 4MB 被截断",
			body: []byte(strings.ReplaceAll(
				`{"kind":"AdmissionReview","request":{"uid":"uid-truncated","operation":"CREATE","object":{"metadata":{"annotations":{"big":"`+"BIG"+`"}}}}`,
				"BIG", strings.Repeat("x", 5<<20),
			)),
			want: "uid-truncated",
		},
		{
			name: "uid 前存在嵌套字段需跳过",
			body: []byte(`{"extra":{"a":[1,{"b":2}],"c":"request"},"request":{"metadata":{"x":1},"uid":"uid-skip"},"trailing":`),
			want: "uid-skip",
		},
		{
			name: "request 字段不是对象时提取不到 uid 仍 fail-open",
			body: []byte(`{"request":"not-an-object"}`),
			want: "",
		},
		{
			name: "完全非法 JSON",
			body: []byte("{invalid"),
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := doRequest(t, handler, tc.body).Response
			if !resp.Allowed || resp.Patch != nil {
				t.Fatalf("应 fail-open 放行且不返回 patch: %+v", resp)
			}
			if resp.UID != tc.want {
				t.Fatalf("期望 UID %q, 得到 %q", tc.want, resp.UID)
			}
		})
	}
}

func TestWebhookFailOpenOnInternalErrors(t *testing.T) {
	store := testStore(t, map[string]bool{}, `
variants:
  - name: cpu
    requires: []
`)
	handler := NewHandler(store, testLogger())

	// 非法 JSON 请求体。
	resp := doRequest(t, handler, []byte("{invalid")).Response
	if !resp.Allowed || resp.Patch != nil {
		t.Fatalf("非法请求体应 fail-open: %+v", resp)
	}

	// 非法 Pod 对象（直接调用 evaluate，避免 RawExtension 序列化限制）。
	badPodReq := &admissionv1.AdmissionRequest{
		UID:       types.UID("uid-bad"),
		Namespace: "ns",
		Operation: admissionv1.Create,
		Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
		Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
		Object:    runtime.RawExtension{Raw: []byte("{invalid")},
	}
	resp = handler.evaluate(badPodReq)
	if !resp.Allowed || resp.Patch != nil {
		t.Fatal("Pod 对象解析失败时应 fail-open 且无 patch")
	}
}

func TestHealthAndReadiness(t *testing.T) {
	store := state.NewStore()
	handler := NewHealthHandler(store, testLogger())

	check := func(path string) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := check("/healthz"); got != http.StatusOK {
		t.Fatalf("healthz 应始终 200，得到 %d", got)
	}
	if got := check("/readyz"); got != http.StatusServiceUnavailable {
		t.Fatalf("未初始化时 readyz 应为 503，得到 %d", got)
	}

	// 只具备 capabilities 与能力快照，不依赖任何 profile ConfigMap。
	store.Store(&state.Snapshot{
		CapabilitiesLoaded: true,
		CapabilityValues:   map[string]bool{},
		Ready:              true,
		EnabledNamespaces:  map[string]struct{}{},
		Profiles:           map[string]map[string]*config.Profile{},
		ProfilesLoaded:     map[string]bool{},
	})
	if got := check("/readyz"); got != http.StatusOK {
		t.Fatalf("capabilities + 能力快照就绪后 readyz 应为 200，得到 %d", got)
	}
}
