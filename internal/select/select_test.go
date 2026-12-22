package selector

import (
	"testing"

	"github.com/little-sparkleeesss/variant-controller/internal/config"
)

func TestSelectOrderAndRequires(t *testing.T) {
	cuda := &config.Variant{Name: "cuda", Requires: []string{"nvidia", "cuda-runtime"}}
	openvino := &config.Variant{Name: "openvino", Requires: []string{"intel"}}
	cpu := &config.Variant{Name: "cpu"}
	profile := &config.Profile{Variants: []*config.Variant{cuda, openvino, cpu}}

	tests := []struct {
		name string
		caps map[string]bool
		want *config.Variant
	}{
		{
			name: "首选变体全部能力满足",
			caps: map[string]bool{"nvidia": true, "cuda-runtime": true, "intel": true},
			want: cuda,
		},
		{
			name: "多能力 AND 缺一不可，回退到第二个",
			caps: map[string]bool{"nvidia": true, "intel": true},
			want: openvino,
		},
		{
			name: "无 GPU 能力回退到 requires 为空的兜底变体",
			caps: map[string]bool{},
			want: cpu,
		},
		{
			name: "只有 nvidia 但缺 cuda-runtime 时回退到兜底",
			caps: map[string]bool{"nvidia": true},
			want: cpu,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Select(profile, tc.caps)
			if got != tc.want {
				t.Fatalf("期望变体 %v，得到 %v", tc.want, got)
			}
		})
	}
}

func TestSelectNoMatchAndNil(t *testing.T) {
	profile := &config.Profile{Variants: []*config.Variant{
		{Name: "cuda", Requires: []string{"nvidia"}},
	}}
	if got := Select(profile, map[string]bool{"nvidia": false}); got != nil {
		t.Fatalf("没有匹配变体时应返回 nil，得到 %+v", got)
	}
	if got := Select(nil, nil); got != nil {
		t.Fatalf("profile 为 nil 时应返回 nil")
	}
}
