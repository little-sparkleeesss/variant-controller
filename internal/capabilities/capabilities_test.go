package capabilities

import (
	"context"
	"io"
	"log/slog"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/little-sparkleeesss/variant-controller/internal/config"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func makeNode(name string, ready bool, unschedulable bool, labels map[string]string, allocatable corev1.ResourceList) corev1.Node {
	readyStatus := corev1.ConditionFalse
	if ready {
		readyStatus = corev1.ConditionTrue
	}
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{Unschedulable: unschedulable},
		Status: corev1.NodeStatus{
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: readyStatus}},
			Allocatable: allocatable,
		},
	}
}

func TestNodeLabelPredicate(t *testing.T) {
	caps := config.Capabilities{
		"arm64": {AnyOf: []config.Predicate{{NodeLabel: map[string]string{"kubernetes.io/arch": "arm64"}}}},
	}

	tests := []struct {
		name string
		node corev1.Node
		want bool
	}{
		{"匹配", makeNode("n1", true, false, map[string]string{"kubernetes.io/arch": "arm64"}, nil), true},
		{"标签不匹配", makeNode("n1", true, false, map[string]string{"kubernetes.io/arch": "amd64"}, nil), false},
		{"NotReady", makeNode("n1", false, false, map[string]string{"kubernetes.io/arch": "arm64"}, nil), false},
		{"unschedulable", makeNode("n1", true, true, map[string]string{"kubernetes.io/arch": "arm64"}, nil), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(caps, Inputs{Nodes: []corev1.Node{tc.node}}, discardLogger())
			if got["arm64"] != tc.want {
				t.Fatalf("期望 %v，得到 %v", tc.want, got["arm64"])
			}
		})
	}
}

func TestNodeResourcePredicate(t *testing.T) {
	caps := config.Capabilities{
		"nvidia": {AnyOf: []config.Predicate{{NodeResource: &config.NodeResource{
			Name: "nvidia.com/gpu",
			Min:  resource.MustParse("1"),
		}}}},
		"two-gpu": {AnyOf: []config.Predicate{{NodeResource: &config.NodeResource{
			Name: "nvidia.com/gpu",
			Min:  resource.MustParse("2"),
		}}}},
		"intel": {AnyOf: []config.Predicate{{NodeResource: &config.NodeResource{
			Name: "gpu.intel.com/i915",
			Min:  resource.MustParse("1"),
		}}}},
	}

	node := makeNode("gpu-node", true, false, nil, corev1.ResourceList{
		"nvidia.com/gpu": resource.MustParse("1"),
		"cpu":            resource.MustParse("8"),
	})
	got := Evaluate(caps, Inputs{Nodes: []corev1.Node{node}}, discardLogger())
	if !got["nvidia"] {
		t.Fatal("allocatable >= min 应判定为 true")
	}
	if got["two-gpu"] {
		t.Fatal("allocatable < min 应判定为 false")
	}
	if got["intel"] {
		t.Fatal("缺少资源应判定为 false")
	}
}

func TestAnyOfAndInvalidCapability(t *testing.T) {
	caps := config.Capabilities{
		"either": {AnyOf: []config.Predicate{
			{NodeLabel: map[string]string{"pool": "a"}},
			{NodeLabel: map[string]string{"pool": "b"}},
		}},
		"invalid": {},
		"nil":     nil,
	}
	nodes := []corev1.Node{
		makeNode("n1", true, false, map[string]string{"pool": "b"}, nil),
	}
	got := Evaluate(caps, Inputs{Nodes: nodes}, discardLogger())
	if !got["either"] {
		t.Fatal("anyOf 任一谓词成立应为 true")
	}
	if got["invalid"] || got["nil"] {
		t.Fatal("非法 capability 应恒为 false")
	}
}

func makeSlice(driver, nodeName string, allNodes bool, devices ...resourcev1.Device) resourcev1.ResourceSlice {
	slice := resourcev1.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "slice"},
		Spec: resourcev1.ResourceSliceSpec{
			Driver:  driver,
			Devices: devices,
		},
	}
	if nodeName != "" {
		slice.Spec.NodeName = &nodeName
	}
	if allNodes {
		v := true
		slice.Spec.AllNodes = &v
	}
	return slice
}

func strAttr(s string) resourcev1.DeviceAttribute {
	return resourcev1.DeviceAttribute{StringValue: &s}
}

func boolAttr(b bool) resourcev1.DeviceAttribute {
	return resourcev1.DeviceAttribute{BoolValue: &b}
}

func intAttr(i int64) resourcev1.DeviceAttribute {
	return resourcev1.DeviceAttribute{IntValue: &i}
}

func versionAttr(s string) resourcev1.DeviceAttribute {
	return resourcev1.DeviceAttribute{VersionValue: &s}
}

func TestDRAPredicates(t *testing.T) {
	nodeReady := makeNode("gpu-node", true, false, nil, nil)
	nodeNotReady := makeNode("bad-node", false, false, nil, nil)

	nvidiaCap := config.Capabilities{
		"nvidia-gpu": {AnyOf: []config.Predicate{{DRA: &config.DRA{
			Driver:           "gpu.nvidia.com",
			ExtendedResource: "nvidia.com/gpu",
			DeviceAttributes: map[string]string{"type": "gpu"},
		}}}},
	}
	makeClass := func(name string) resourcev1.DeviceClass {
		ext := name
		return resourcev1.DeviceClass{
			ObjectMeta: metav1.ObjectMeta{Name: "class"},
			Spec:       resourcev1.DeviceClassSpec{ExtendedResourceName: &ext},
		}
	}

	tests := []struct {
		name   string
		inputs Inputs
		want   bool
	}{
		{
			name: "匹配 driver、节点、属性与 DeviceClass",
			inputs: Inputs{
				Nodes: []corev1.Node{nodeReady},
				ResourceSlices: []resourcev1.ResourceSlice{makeSlice("gpu.nvidia.com", "gpu-node", false, resourcev1.Device{
					Name: "gpu0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": strAttr("gpu")},
				})},
				DeviceClasses: []resourcev1.DeviceClass{makeClass("nvidia.com/gpu")},
			},
			want: true,
		},
		{
			name: "缺少匹配 DeviceClass",
			inputs: Inputs{
				Nodes: []corev1.Node{nodeReady},
				ResourceSlices: []resourcev1.ResourceSlice{makeSlice("gpu.nvidia.com", "gpu-node", false, resourcev1.Device{
					Name: "gpu0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": strAttr("gpu")},
				})},
			},
			want: false,
		},
		{
			name: "DeviceClass extendedResourceName 不匹配",
			inputs: Inputs{
				Nodes: []corev1.Node{nodeReady},
				ResourceSlices: []resourcev1.ResourceSlice{makeSlice("gpu.nvidia.com", "gpu-node", false, resourcev1.Device{
					Name: "gpu0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": strAttr("gpu")},
				})},
				DeviceClasses: []resourcev1.DeviceClass{makeClass("other/gpu")},
			},
			want: false,
		},
		{
			name: "driver 不匹配",
			inputs: Inputs{
				Nodes:          []corev1.Node{nodeReady},
				ResourceSlices: []resourcev1.ResourceSlice{makeSlice("other.driver", "gpu-node", false, resourcev1.Device{Name: "gpu0"})},
				DeviceClasses:  []resourcev1.DeviceClass{makeClass("nvidia.com/gpu")},
			},
			want: false,
		},
		{
			name: "节点 NotReady",
			inputs: Inputs{
				Nodes:          []corev1.Node{nodeNotReady},
				ResourceSlices: []resourcev1.ResourceSlice{makeSlice("gpu.nvidia.com", "bad-node", false, resourcev1.Device{Name: "gpu0"})},
				DeviceClasses:  []resourcev1.DeviceClass{makeClass("nvidia.com/gpu")},
			},
			want: false,
		},
		{
			name: "allNodes slice 忽略",
			inputs: Inputs{
				Nodes:          []corev1.Node{nodeReady},
				ResourceSlices: []resourcev1.ResourceSlice{makeSlice("gpu.nvidia.com", "", true, resourcev1.Device{Name: "gpu0"})},
				DeviceClasses:  []resourcev1.DeviceClass{makeClass("nvidia.com/gpu")},
			},
			want: false,
		},
		{
			name: "没有设备",
			inputs: Inputs{
				Nodes:          []corev1.Node{nodeReady},
				ResourceSlices: []resourcev1.ResourceSlice{makeSlice("gpu.nvidia.com", "gpu-node", false)},
				DeviceClasses:  []resourcev1.DeviceClass{makeClass("nvidia.com/gpu")},
			},
			want: false,
		},
		{
			name: "属性不匹配",
			inputs: Inputs{
				Nodes: []corev1.Node{nodeReady},
				ResourceSlices: []resourcev1.ResourceSlice{makeSlice("gpu.nvidia.com", "gpu-node", false, resourcev1.Device{
					Name: "gpu0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": strAttr("compute")},
				})},
				DeviceClasses: []resourcev1.DeviceClass{makeClass("nvidia.com/gpu")},
			},
			want: false,
		},
		{
			name: "属性类型 version 不受支持",
			inputs: Inputs{
				Nodes: []corev1.Node{nodeReady},
				ResourceSlices: []resourcev1.ResourceSlice{makeSlice("gpu.nvidia.com", "gpu-node", false, resourcev1.Device{
					Name: "gpu0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": versionAttr("gpu")},
				})},
				DeviceClasses: []resourcev1.DeviceClass{makeClass("nvidia.com/gpu")},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(nvidiaCap, tc.inputs, discardLogger())
			if got["nvidia-gpu"] != tc.want {
				t.Fatalf("期望 %v，得到 %v", tc.want, got["nvidia-gpu"])
			}
		})
	}
}

func TestDRABoolAndIntAttributes(t *testing.T) {
	caps := config.Capabilities{
		"c": {AnyOf: []config.Predicate{{DRA: &config.DRA{
			Driver: "d",
			DeviceAttributes: map[string]string{
				"integrated": "true",
				"generation": "12",
			},
		}}}},
	}
	inputs := Inputs{
		Nodes: []corev1.Node{makeNode("n1", true, false, nil, nil)},
		ResourceSlices: []resourcev1.ResourceSlice{makeSlice("d", "n1", false, resourcev1.Device{
			Name: "dev",
			Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
				"integrated": boolAttr(true),
				"generation": intAttr(12),
			},
		})},
	}
	got := Evaluate(caps, inputs, discardLogger())
	if !got["c"] {
		t.Fatal("bool/int 属性转换后应能匹配")
	}
}

type captureHandler struct {
	records []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r.Clone())
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *captureHandler) WithGroup(string) slog.Handler { return h }

func TestUnsupportedDRAAttributeLoggedAtDebugOnly(t *testing.T) {
	handler := &captureHandler{}
	logger := slog.New(handler)
	caps := config.Capabilities{
		"c": {AnyOf: []config.Predicate{{DRA: &config.DRA{
			Driver:           "d",
			DeviceAttributes: map[string]string{"type": "gpu"},
		}}}},
	}
	inputs := Inputs{
		Nodes: []corev1.Node{makeNode("n1", true, false, nil, nil)},
		ResourceSlices: []resourcev1.ResourceSlice{makeSlice("d", "n1", false, resourcev1.Device{
			Name:       "dev",
			Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": versionAttr("gpu")},
		})},
	}
	got := Evaluate(caps, inputs, logger)
	if got["c"] {
		t.Fatal("不支持的属性类型应视为不匹配")
	}
	if len(handler.records) == 0 {
		t.Fatal("应记录一条 debug 日志")
	}
	for _, record := range handler.records {
		if record.Level != slog.LevelDebug {
			t.Fatalf("不支持的 DRA 属性类型只应记录 debug 日志，得到 %s", record.Level)
		}
	}
}
