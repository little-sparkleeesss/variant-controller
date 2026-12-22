package mutate

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/little-sparkleeesss/variant-controller/internal/config"
)

func basePod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "app",
			Namespace: "ns",
			Annotations: map[string]string{
				config.ProfileAnnotationKey: "app",
				"keep":                      "me",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "main",
					Image: "ghcr.io/example/app:v4.0.1",
					Env: []corev1.EnvVar{
						{Name: "B", Value: "old-b"},
						{Name: "A", Value: "old-a", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
						{Name: "KEEP", Value: "keep"},
					},
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"cpu": resource.MustParse("1"),
						},
					},
				},
				{
					Name:  "sidecar",
					Image: "ghcr.io/example/sidecar:v1",
				},
			},
			InitContainers: []corev1.Container{
				{Name: "init", Image: "busybox:1"},
			},
			NodeSelector: map[string]string{
				"existing": "keep",
				"override": "old",
			},
			Tolerations: []corev1.Toleration{
				{Key: "existing", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			},
		},
	}
}

func TestApplyImageAndSuffix(t *testing.T) {
	pod := basePod()
	variant := &config.Variant{
		Name: "cuda",
		Containers: map[string]config.ContainerOverride{
			"main": {ImageSuffix: "-cuda"},
		},
	}
	mutated, warnings, err := Apply(pod, variant)
	if err != nil {
		t.Fatalf("Apply 失败: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("不应有警告: %v", warnings)
	}
	if mutated.Spec.Containers[0].Image != "ghcr.io/example/app:v4.0.1-cuda" {
		t.Fatalf("镜像 tag 追加错误: %s", mutated.Spec.Containers[0].Image)
	}
	if pod.Spec.Containers[0].Image != "ghcr.io/example/app:v4.0.1" {
		t.Fatal("不应修改原始 Pod")
	}

	// 带端口的 registry。
	pod.Spec.Containers[0].Image = "localhost:5000/team/app:v1"
	mutated, _, err = Apply(pod, &config.Variant{
		Name: "cuda",
		Containers: map[string]config.ContainerOverride{
			"main": {ImageSuffix: "-cuda"},
		},
	})
	if err != nil {
		t.Fatalf("registry 端口解析被破坏: %v", err)
	}
	if mutated.Spec.Containers[0].Image != "localhost:5000/team/app:v1-cuda" {
		t.Fatalf("端口 registry 镜像错误: %s", mutated.Spec.Containers[0].Image)
	}

	// 完整替换镜像。
	mutated, _, err = Apply(pod, &config.Variant{
		Name: "arm64",
		Containers: map[string]config.ContainerOverride{
			"main": {Image: "ghcr.io/example/app:arm64"},
		},
	})
	if err != nil {
		t.Fatalf("Apply 完整替换失败: %v", err)
	}
	if mutated.Spec.Containers[0].Image != "ghcr.io/example/app:arm64" {
		t.Fatalf("完整替换镜像错误: %s", mutated.Spec.Containers[0].Image)
	}
}

func TestApplyImageSuffixInvalid(t *testing.T) {
	cases := []string{
		"ghcr.io/example/app",
		"ghcr.io/example/app@sha256:abcdef",
		"ghcr.io/example/app:",
	}
	for _, image := range cases {
		pod := basePod()
		pod.Spec.Containers[0].Image = image
		if _, _, err := Apply(pod, &config.Variant{
			Name: "cuda",
			Containers: map[string]config.ContainerOverride{
				"main": {ImageSuffix: "-cuda"},
			},
		}); !errors.Is(err, ErrInapplicable) {
			t.Fatalf("镜像 %q 应返回 ErrInapplicable，得到 %v", image, err)
		}
	}
}

func TestApplyEnvMerge(t *testing.T) {
	pod := basePod()
	mutated, _, err := Apply(pod, &config.Variant{
		Name: "v",
		Containers: map[string]config.ContainerOverride{
			"main": {
				Env: map[string]string{
					"B":     "new-b",
					"A":     "new-a",
					"Z":     "z",
					"NEW-1": "n1",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Apply 失败: %v", err)
	}
	env := mutated.Spec.Containers[0].Env
	wantNames := []string{"B", "A", "KEEP", "NEW-1", "Z"}
	if len(env) != len(wantNames) {
		t.Fatalf("env 数量错误: %+v", env)
	}
	for i, want := range wantNames {
		if env[i].Name != want {
			t.Fatalf("env[%d] name 期望 %s，得到 %s", i, want, env[i].Name)
		}
	}
	if env[0].Value != "new-b" {
		t.Fatalf("B 覆盖错误: %+v", env[0])
	}
	if env[1].Value != "new-a" || env[1].ValueFrom != nil {
		t.Fatalf("覆盖已有项应去掉 valueFrom: %+v", env[1])
	}
	if env[2].Value != "keep" {
		t.Fatalf("未提及的 env 不应变化: %+v", env[2])
	}
}

func TestApplyResources(t *testing.T) {
	pod := basePod()
	mutated, _, err := Apply(pod, &config.Variant{
		Name: "v",
		Containers: map[string]config.ContainerOverride{
			"main": {
				Requests: map[string]string{"nvidia.com/gpu": "1"},
				Limits:   map[string]string{"nvidia.com/gpu": "1", "cpu": "2"},
			},
			"sidecar": {
				Requests: map[string]string{"memory": "64Mi"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Apply 失败: %v", err)
	}
	main := mutated.Spec.Containers[0]
	if got := quantityString(main.Resources.Limits["cpu"]); got != "2" {
		t.Fatalf("limits.cpu 应被覆盖为 2: %v", main.Resources.Limits)
	}
	if got := quantityString(main.Resources.Limits["nvidia.com/gpu"]); got != "1" {
		t.Fatalf("扩展资源 limits 错误: %s", got)
	}
	if got := quantityString(main.Resources.Requests["nvidia.com/gpu"]); got != "1" {
		t.Fatalf("扩展资源 requests 错误: %s", got)
	}
	if _, exists := main.Resources.Requests["cpu"]; exists {
		t.Fatalf("未提及的 requests 不应被设置: %+v", main.Resources.Requests)
	}
	sidecar := mutated.Spec.Containers[1]
	if got := quantityString(sidecar.Resources.Requests["memory"]); got != "64Mi" {
		t.Fatalf("原始无 resources 的容器应正确写入: %+v (got %s)", sidecar.Resources, got)
	}
	if _, exists := sidecar.Resources.Limits["memory"]; exists {
		t.Fatalf("非扩展资源 limits 不应自动补齐: %+v", sidecar.Resources.Limits)
	}
}

func quantityString(q resource.Quantity) string {
	return q.String()
}

func TestApplyRejectsRequestsGreaterThanLimits(t *testing.T) {
	cases := []struct {
		name      string
		podReqs   corev1.ResourceList
		podLimits corev1.ResourceList
		override  config.ContainerOverride
	}{
		{
			name:     "变体 limits 小于 Pod 已有 requests",
			podReqs:  corev1.ResourceList{"cpu": resource.MustParse("2")},
			override: config.ContainerOverride{Limits: map[string]string{"cpu": "1"}},
		},
		{
			name:      "变体 requests 大于 Pod 已有 limits",
			podLimits: corev1.ResourceList{"cpu": resource.MustParse("1")},
			override:  config.ContainerOverride{Requests: map[string]string{"cpu": "2"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := basePod()
			pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
				Requests: tc.podReqs,
				Limits:   tc.podLimits,
			}
			_, _, err := Apply(pod, &config.Variant{
				Name:       "v",
				Containers: map[string]config.ContainerOverride{"main": tc.override},
			})
			if err == nil {
				t.Fatal("合并后 requests 大于 limits 应返回错误")
			}
		})
	}
}

func TestApplyDedupesTolerationWithDefaultedOperator(t *testing.T) {
	cases := []struct {
		name            string
		podOperator     corev1.TolerationOperator
		variantOperator corev1.TolerationOperator
	}{
		{name: "Pod 已默认 Equal，变体省略 operator", podOperator: corev1.TolerationOpEqual, variantOperator: ""},
		{name: "Pod 省略 operator，变体显式 Equal", podOperator: "", variantOperator: corev1.TolerationOpEqual},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := basePod()
			pod.Spec.Tolerations = []corev1.Toleration{{
				Key: "gpu", Operator: tc.podOperator, Effect: corev1.TaintEffectNoSchedule,
			}}
			mutated, _, err := Apply(pod, &config.Variant{
				Name: "v",
				Tolerations: []corev1.Toleration{{
					Key: "gpu", Operator: tc.variantOperator, Effect: corev1.TaintEffectNoSchedule,
				}},
			})
			if err != nil {
				t.Fatalf("Apply 失败: %v", err)
			}
			if len(mutated.Spec.Tolerations) != 1 {
				t.Fatalf("省略的 operator 应视为 Equal 去重，得到 %+v", mutated.Spec.Tolerations)
			}
		})
	}
}

func TestApplyMissingContainerAndInitContainers(t *testing.T) {
	pod := basePod()
	variant := &config.Variant{
		Name: "v",
		Containers: map[string]config.ContainerOverride{
			"main":    {Env: map[string]string{"X": "1"}},
			"missing": {Env: map[string]string{"Y": "2"}},
			"init":    {Image: "should-not-apply:1"},
			"sidecar": {ImageSuffix: "-x"},
		},
	}
	mutated, warnings, err := Apply(pod, variant)
	if err != nil {
		t.Fatalf("Apply 失败: %v", err)
	}
	if len(warnings) != 2 {
		t.Fatalf("期望 2 个容器不存在警告，得到 %v", warnings)
	}
	if mutated.Spec.InitContainers[0].Image != "busybox:1" {
		t.Fatalf("initContainers 不应被改写: %s", mutated.Spec.InitContainers[0].Image)
	}
	if mutated.Spec.Containers[1].Image != "ghcr.io/example/sidecar:v1-x" {
		t.Fatalf("普通容器应正常改写: %s", mutated.Spec.Containers[1].Image)
	}
}

func TestApplyNodeSelectorAndTolerations(t *testing.T) {
	seconds := int64(30)
	pod := basePod()
	pod.Spec.Tolerations = append(pod.Spec.Tolerations, corev1.Toleration{
		Key: "dedup", Operator: corev1.TolerationOpEqual, Value: "v", Effect: corev1.TaintEffectNoExecute,
		TolerationSeconds: &seconds,
	})
	variant := &config.Variant{
		Name: "v",
		NodeSelector: map[string]string{
			"override": "new",
			"added":    "yes",
		},
		Tolerations: []corev1.Toleration{
			{Key: "existing", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			{Key: "dedup", Operator: corev1.TolerationOpEqual, Value: "v", Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &seconds},
			{Key: "new", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			{Key: "new", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		},
	}
	mutated, _, err := Apply(pod, variant)
	if err != nil {
		t.Fatalf("Apply 失败: %v", err)
	}
	wantSelector := map[string]string{"existing": "keep", "override": "new", "added": "yes"}
	if !reflect.DeepEqual(mutated.Spec.NodeSelector, wantSelector) {
		t.Fatalf("nodeSelector 合并错误: %v", mutated.Spec.NodeSelector)
	}
	if len(mutated.Spec.Tolerations) != 3 {
		t.Fatalf("tolerations 去重后应为 3 条，得到 %d: %+v", len(mutated.Spec.Tolerations), mutated.Spec.Tolerations)
	}
	if mutated.Spec.Tolerations[2].Key != "new" {
		t.Fatalf("新 toleration 应追加在末尾: %+v", mutated.Spec.Tolerations)
	}
	if mutated.Spec.Tolerations[1].TolerationSeconds == nil || *mutated.Spec.Tolerations[1].TolerationSeconds != seconds {
		t.Fatalf("已有 toleration 不应改变: %+v", mutated.Spec.Tolerations[1])
	}
}

func TestApplyIdempotentOnSameInput(t *testing.T) {
	pod := basePod()
	variant := &config.Variant{
		Name: "v",
		Containers: map[string]config.ContainerOverride{
			"main": {ImageSuffix: "-cuda", Env: map[string]string{"A": "x", "NEW": "y"}, Limits: map[string]string{"nvidia.com/gpu": "1"}, Requests: map[string]string{"nvidia.com/gpu": "1"}},
		},
		NodeSelector: map[string]string{"added": "yes"},
		Tolerations:  []corev1.Toleration{{Key: "new", Operator: corev1.TolerationOpExists}},
	}
	first, _, err := Apply(pod, variant)
	if err != nil {
		t.Fatalf("第一次 Apply 失败: %v", err)
	}
	second, _, err := Apply(pod, variant)
	if err != nil {
		t.Fatalf("第二次 Apply 失败: %v", err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatal("对相同输入多次 Apply 应产生相同结果")
	}
}

func TestJSONPatchRoundTrip(t *testing.T) {
	original := basePod()
	variant := &config.Variant{
		Name: "cuda",
		Containers: map[string]config.ContainerOverride{
			"main": {
				ImageSuffix: "-cuda",
				Env:         map[string]string{"A": "new-a", "NEW": "n"},
				Requests:    map[string]string{"nvidia.com/gpu": "1"},
				Limits:      map[string]string{"nvidia.com/gpu": "1"},
			},
		},
		NodeSelector: map[string]string{"added": "yes"},
		Tolerations:  []corev1.Toleration{{Key: "new", Operator: corev1.TolerationOpExists}},
	}
	mutated, _, err := Apply(original, variant)
	if err != nil {
		t.Fatalf("Apply 失败: %v", err)
	}
	mutated.Annotations[config.AppliedVariantAnnotationKey] = "cuda"
	mutated.Annotations[config.AppliedHashAnnotationKey] = "hash"

	patch, err := JSONPatch(original, mutated)
	if err != nil {
		t.Fatalf("JSONPatch 失败: %v", err)
	}
	var ops []Operation
	if err := json.Unmarshal(patch, &ops); err != nil {
		t.Fatalf("patch 不是合法 JSON: %v\n%s", err, patch)
	}
	if len(ops) == 0 {
		t.Fatal("应有非空 patch")
	}

	result := applyOperations(t, original, patch)
	if !reflect.DeepEqual(result, mutated) {
		t.Fatalf("应用 patch 后与期望对象不一致\nresult=%+v\nwant=%+v", result, mutated)
	}
}

// applyOperations 用最小的 JSON Patch 实现校验生成的 patch 是否可正确应用到对象上。
func applyOperations(t *testing.T, original any, patch []byte) *corev1.Pod {
	t.Helper()
	origJSON, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(origJSON))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		t.Fatal(err)
	}
	var ops []Operation
	if err := json.Unmarshal(patch, &ops); err != nil {
		t.Fatalf("解析 patch 失败: %v", err)
	}
	for _, op := range ops {
		segments := parsePointer(op.Path)
		switch op.Op {
		case "add":
			root = modify(root, segments, func(parent any, key string) any {
				return op.Value
			}, true)
		case "replace":
			root = modify(root, segments, func(parent any, key string) any {
				return op.Value
			}, false)
		case "remove":
			root = removePointer(root, segments, t)
		default:
			t.Fatalf("未知 op: %s", op.Op)
		}
	}
	data, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	var result corev1.Pod
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("patch 结果无法反序列化为 Pod: %v", err)
	}
	return &result
}

func parsePointer(path string) []string {
	if path == "" || path == "/" {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i := range parts {
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(parts[i], "~1", "/"), "~0", "~")
	}
	return parts
}

func decodeRaw(raw json.RawMessage) any {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&v)
	return v
}

func modify(node any, segments []string, makeValue func(parent any, key string) any, isAdd bool) any {
	if len(segments) == 0 {
		return decodeRaw(makeValue(nil, "").(json.RawMessage))
	}
	seg := segments[0]
	rest := segments[1:]
	switch n := node.(type) {
	case map[string]any:
		if len(rest) == 0 {
			n[seg] = decodeRaw(makeValue(n, seg).(json.RawMessage))
			return n
		}
		n[seg] = modify(n[seg], rest, makeValue, isAdd)
		return n
	case []any:
		idx, err := strconv.Atoi(seg)
		if err != nil {
			panic(err)
		}
		if len(rest) == 0 {
			val := decodeRaw(makeValue(n, seg).(json.RawMessage))
			if isAdd && idx == len(n) {
				return append(n, val)
			}
			n[idx] = val
			return n
		}
		n[idx] = modify(n[idx], rest, makeValue, isAdd)
		return n
	default:
		panic("不支持修改路径")
	}
}

func removePointer(node any, segments []string, t *testing.T) any {
	t.Helper()
	if len(segments) == 0 {
		return node
	}
	seg := segments[0]
	rest := segments[1:]
	switch n := node.(type) {
	case map[string]any:
		if len(rest) == 0 {
			delete(n, seg)
			return n
		}
		n[seg] = removePointer(n[seg], rest, t)
		return n
	case []any:
		idx, err := strconv.Atoi(seg)
		if err != nil {
			t.Fatal(err)
		}
		if len(rest) == 0 {
			return append(n[:idx], n[idx+1:]...)
		}
		n[idx] = removePointer(n[idx], rest, t)
		return n
	default:
		t.Fatal("不支持删除路径")
		return node
	}
}
