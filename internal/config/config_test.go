package config

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

const validCapabilitiesYAML = `
nvidia-gpu:
  anyOf:
    - dra:
        driver: gpu.nvidia.com
        extendedResource: nvidia.com/gpu
        deviceAttributes:
          type: gpu
    - nodeResource:
        name: nvidia.com/gpu
        min: "1"
intel-gpu:
  anyOf:
    - nodeResource:
        name: gpu.intel.com/i915
arm64:
  anyOf:
    - nodeLabel:
        kubernetes.io/arch: arm64
`

func TestParseCapabilitiesValid(t *testing.T) {
	caps, partialErrs, err := ParseCapabilities([]byte(validCapabilitiesYAML))
	if err != nil {
		t.Fatalf("ParseCapabilities 返回错误: %v", err)
	}
	if len(partialErrs) != 0 {
		t.Fatalf("不应有部分错误: %v", partialErrs)
	}
	if len(caps) != 3 {
		t.Fatalf("期望 3 个 capability，得到 %d", len(caps))
	}
	if caps["nvidia-gpu"] == nil || len(caps["nvidia-gpu"].AnyOf) != 2 {
		t.Fatalf("nvidia-gpu 解析错误: %+v", caps["nvidia-gpu"])
	}
	dra := caps["nvidia-gpu"].AnyOf[0].DRA
	if dra == nil || dra.Driver != "gpu.nvidia.com" || dra.ExtendedResource != "nvidia.com/gpu" || dra.DeviceAttributes["type"] != "gpu" {
		t.Fatalf("DRA 谓词解析错误: %+v", dra)
	}
	nr := caps["intel-gpu"].AnyOf[0].NodeResource
	if nr == nil || nr.Name != "gpu.intel.com/i915" || nr.Min.String() != "1" {
		t.Fatalf("nodeResource 默认 min=1 解析错误: %+v", nr)
	}
	if caps["arm64"].AnyOf[0].NodeLabel["kubernetes.io/arch"] != "arm64" {
		t.Fatalf("nodeLabel 解析错误: %+v", caps["arm64"].AnyOf[0])
	}
}

func TestParseCapabilitiesPartialInvalid(t *testing.T) {
	yaml := `
valid:
  anyOf:
    - nodeLabel:
        kubernetes.io/arch: arm64
bad-quantity:
  anyOf:
    - nodeResource:
        name: nvidia.com/gpu
        min: "not-a-quantity"
empty-anyof:
  anyOf: []
unknown-field:
  anyOf:
    - nodeLabel:
        kubernetes.io/arch: amd64
  extra: true
mixed-predicate:
  anyOf:
    - nodeLabel:
        a: b
      nodeResource:
        name: cpu
`
	caps, partialErrs, err := ParseCapabilities([]byte(yaml))
	if err != nil {
		t.Fatalf("顶层不应失败: %v", err)
	}
	if len(partialErrs) != 4 {
		t.Fatalf("期望 4 个部分错误，得到 %d: %v", len(partialErrs), partialErrs)
	}
	if len(caps["valid"].AnyOf) != 1 {
		t.Fatalf("合法 capability 不应受影响: %+v", caps["valid"])
	}
	for _, name := range []string{"bad-quantity", "empty-anyof", "unknown-field", "mixed-predicate"} {
		capability, ok := caps[name]
		if !ok {
			t.Fatalf("非法 capability %s 的名称应保留在结果中", name)
		}
		if capability == nil || len(capability.AnyOf) != 0 {
			t.Fatalf("非法 capability %s 应被标记为不可用: %+v", name, capability)
		}
	}
}

func TestParseCapabilitiesTopLevelErrors(t *testing.T) {
	cases := []string{
		"not: [valid",
		"- a\n- b\n",
		"",
	}
	for _, input := range cases {
		if _, _, err := ParseCapabilities([]byte(input)); err == nil {
			t.Fatalf("输入 %q 应返回顶层解析错误", input)
		}
	}
}

func TestParseProfileValidAndNormalization(t *testing.T) {
	caps := Capabilities{"nvidia-gpu": {AnyOf: []Predicate{{}}}, "intel-gpu": {AnyOf: []Predicate{{}}}}
	yaml := `
variants:
  - name: cuda
    requires: [intel-gpu, nvidia-gpu]
    containers:
      main:
        imageSuffix: "-cuda"
        env:
          B: b
          A: a
        limits:
          nvidia.com/gpu: "1000m"
          cpu: "500m"
      sidecar:
        requests:
          memory: "128Mi"
    nodeSelector:
      kubernetes.io/arch: amd64
    tolerations:
      - key: gpu
        operator: Exists
        effect: NoSchedule
  - name: cpu
    requires: []
    containers: {}
`
	profile, err := ParseProfile([]byte(yaml), caps)
	if err != nil {
		t.Fatalf("ParseProfile 失败: %v", err)
	}
	if len(profile.Variants) != 2 {
		t.Fatalf("期望 2 个变体，得到 %d", len(profile.Variants))
	}
	cuda := profile.Variants[0]
	expectedRequires := []string{"intel-gpu", "nvidia-gpu"}
	for i, want := range expectedRequires {
		if cuda.Requires[i] != want {
			t.Fatalf("requires 应排序为 %v，得到 %v", expectedRequires, cuda.Requires)
		}
	}
	main := cuda.Containers["main"]
	if main.ImageSuffix != "-cuda" {
		t.Fatalf("imageSuffix 解析错误: %+v", main)
	}
	if main.Limits["nvidia.com/gpu"] != "1" {
		t.Fatalf("扩展资源 limits 应规范化为 1，得到 %q", main.Limits["nvidia.com/gpu"])
	}
	if main.Requests["nvidia.com/gpu"] != "1" {
		t.Fatalf("扩展资源应自动补齐 requests: %+v", main.Requests)
	}
	if main.Limits["cpu"] != "500m" || main.Requests["cpu"] != "" {
		t.Fatalf("非扩展资源不应互相补齐: req=%v lim=%v", main.Requests, main.Limits)
	}
	sidecar := cuda.Containers["sidecar"]
	if sidecar.Requests["memory"] != "128Mi" || sidecar.Limits != nil {
		t.Fatalf("非扩展资源 limits 不应补齐: %+v", sidecar)
	}
	if cuda.NodeSelector["kubernetes.io/arch"] != "amd64" {
		t.Fatalf("nodeSelector 解析错误: %v", cuda.NodeSelector)
	}
	if len(cuda.Tolerations) != 1 || cuda.Tolerations[0].Key != "gpu" {
		t.Fatalf("tolerations 解析错误: %+v", cuda.Tolerations)
	}
	if cuda.Hash() == "" {
		t.Fatal("Hash 不应为空")
	}
}

func TestParseProfileNonExtendedResources(t *testing.T) {
	profile, err := ParseProfile([]byte(`
variants:
  - name: v1
    containers:
      main:
        limits:
          hugepages-2Mi: "512Mi"
`), nil)
	if err != nil {
		t.Fatalf("hugepages 资源应合法: %v", err)
	}
	main := profile.Variants[0].Containers["main"]
	if main.Limits["hugepages-2Mi"] != "512Mi" || main.Requests != nil {
		t.Fatalf("hugepages 不应作为扩展资源补齐 requests: %+v", main)
	}
}

func TestParseProfileValidationErrors(t *testing.T) {
	caps := Capabilities{"gpu": {AnyOf: []Predicate{{}}}}
	base := `
variants:
  - name: v1
    requires: [gpu]
    containers:
      main:
        limits:
          nvidia.com/gpu: "1"
`
	cases := map[string]struct {
		yaml string
		want string
	}{
		"非法变体名": {
			yaml: strings.Replace(base, "name: v1", "name: V1", 1),
			want: "name",
		},
		"重复变体名": {
			yaml: base + `
  - name: v1
    requires: []
`,
			want: "重复",
		},
		"未知 capability": {
			yaml: strings.Replace(base, "requires: [gpu]", "requires: [unknown]", 1),
			want: "未定义",
		},
		"image 与 imageSuffix 同时设置": {
			yaml: strings.Replace(base, `limits:
          nvidia.com/gpu: "1"`, `image: repo:v1
        imageSuffix: "-cuda"`, 1),
			want: "不能同时设置",
		},
		"非法 Quantity": {
			yaml: strings.Replace(base, `"1"`, `"abc"`, 1),
			want: "Quantity",
		},
		"requests 为负数": {
			yaml: `
variants:
  - name: v1
    containers:
      main:
        requests:
          cpu: "-1"
`,
			want: "不能为负数",
		},
		"limits 为负数": {
			yaml: `
variants:
  - name: v1
    containers:
      main:
        limits:
          memory: "-128Mi"
`,
			want: "不能为负数",
		},
		"扩展资源 requests 与 limits 不同": {
			yaml: strings.Replace(base, `limits:
          nvidia.com/gpu: "1"`, `requests:
          nvidia.com/gpu: "1"
        limits:
          nvidia.com/gpu: "2"`, 1),
			want: "必须相等",
		},
		"未知字段": {
			yaml: strings.Replace(base, `    requires: [gpu]`, `    requires: [gpu]
    foo: bar`, 1),
			want: "unknown field",
		},
		"非法 toleration operator": {
			yaml: base + `
    tolerations:
      - key: gpu
        operator: Bad
`,
			want: "operator",
		},
		"非法 toleration effect": {
			yaml: base + `
    tolerations:
      - key: gpu
        effect: Bad
`,
			want: "effect",
		},
		"标准资源 requests 大于 limits": {
			yaml: `
variants:
  - name: v1
    containers:
      main:
        requests:
          cpu: "2"
        limits:
          cpu: "1"
`,
			want: "不能大于",
		},
		"非法资源名": {
			yaml: `
variants:
  - name: v1
    containers:
      main:
        limits:
          "bad resource": "1"
`,
			want: "资源名",
		},
		"非标准裸资源名": {
			yaml: `
variants:
  - name: v1
    containers:
      main:
        limits:
          gpu: "1"
`,
			want: "标准资源",
		},
		"requests 前缀伪装扩展资源": {
			yaml: `
variants:
  - name: v1
    containers:
      main:
        limits:
          requests.nvidia.com/gpu: "1"
`,
			want: "扩展资源",
		},
		"扩展资源非整数": {
			yaml: `
variants:
  - name: v1
    containers:
      main:
        limits:
          nvidia.com/gpu: "500m"
`,
			want: "整数",
		},
		"非法 env 名": {
			yaml: `
variants:
  - name: v1
    containers:
      main:
        env:
          "A B": "x"
`,
			want: "变量名",
		},
		"非法 nodeSelector key": {
			yaml: `
variants:
  - name: v1
    nodeSelector:
      "bad key": "v"
`,
			want: "nodeSelector 的 key",
		},
		"非法 nodeSelector value": {
			yaml: `
variants:
  - name: v1
    nodeSelector:
      foo: "bad value"
`,
			want: "nodeSelector",
		},
		"toleration Exists 带 value": {
			yaml: `
variants:
  - name: v1
    tolerations:
      - key: gpu
        operator: Exists
        value: x
`,
			want: "value 必须为空",
		},
		"toleration Equal 空 key": {
			yaml: `
variants:
  - name: v1
    tolerations:
      - operator: Equal
`,
			want: "key 不能为空",
		},
		"toleration 非法 key": {
			yaml: `
variants:
  - name: v1
    tolerations:
      - key: "bad key"
        operator: Exists
`,
			want: "key",
		},
		"tolerationSeconds 非 NoExecute": {
			yaml: `
variants:
  - name: v1
    tolerations:
      - key: gpu
        operator: Exists
        effect: NoSchedule
        tolerationSeconds: 30
`,
			want: "NoExecute",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseProfile([]byte(tc.yaml), caps); err == nil {
				t.Fatalf("期望配置非法，但解析成功")
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误信息应包含 %q，得到 %v", tc.want, err)
			}
		})
	}
}

func TestParseProfilesSkipInvalidOnly(t *testing.T) {
	caps := Capabilities{"gpu": {AnyOf: []Predicate{{}}}}
	profiles, errs := ParseProfiles(map[string]string{
		"good": `
variants:
  - name: cpu
    requires: []
`,
		"bad": `
variants:
  - name: bad
    requires: [missing-cap]
`,
	}, caps)

	if len(errs) != 1 {
		t.Fatalf("期望 1 个错误，得到 %d", len(errs))
	}
	if profiles["good"] == nil {
		t.Fatal("合法 profile 应保留")
	}
	if _, ok := profiles["bad"]; ok {
		t.Fatal("非法 profile 应被跳过")
	}
}

func TestHashNormalization(t *testing.T) {
	caps := Capabilities{"gpu": {AnyOf: []Predicate{{}}}, "intel": {AnyOf: []Predicate{{}}}}

	parse := func(yaml string) *Variant {
		t.Helper()
		profile, err := ParseProfile([]byte(yaml), caps)
		if err != nil {
			t.Fatalf("ParseProfile 失败: %v", err)
		}
		return profile.Variants[0]
	}

	requiresAB := parse(`
variants:
  - name: v
    requires: [gpu, intel]
`)
	requiresBA := parse(`
variants:
  - name: v
    requires: [intel, gpu]
`)
	if requiresAB.Hash() != requiresBA.Hash() {
		t.Fatalf("requires 顺序不应影响 hash: %s != %s", requiresAB.Hash(), requiresBA.Hash())
	}

	limitsOnly := parse(`
variants:
  - name: v
    containers:
      main:
        limits:
          nvidia.com/gpu: "1"
`)
	bothEqual := parse(`
variants:
  - name: v
    containers:
      main:
        requests:
          nvidia.com/gpu: "1000m"
        limits:
          nvidia.com/gpu: "1"
`)
	if limitsOnly.Hash() != bothEqual.Hash() {
		t.Fatalf("扩展资源补齐后等价配置应得到相同 hash: %s != %s", limitsOnly.Hash(), bothEqual.Hash())
	}

	tolOrder1 := parse(`
variants:
  - name: v
    tolerations:
      - key: a
      - key: b
`)
	tolOrder2 := parse(`
variants:
  - name: v
    tolerations:
      - key: b
      - key: a
`)
	if tolOrder1.Hash() == tolOrder2.Hash() {
		t.Fatal("tolerations 顺序应影响 hash")
	}

	tolOmittedOp := parse(`
variants:
  - name: v
    tolerations:
      - key: a
`)
	tolExplicitOp := parse(`
variants:
  - name: v
    tolerations:
      - key: a
        operator: Equal
`)
	if tolOmittedOp.Tolerations[0].Operator != corev1.TolerationOpEqual {
		t.Fatalf("省略的 operator 应规范化为 Equal，得到 %q", tolOmittedOp.Tolerations[0].Operator)
	}
	if tolOmittedOp.Hash() != tolExplicitOp.Hash() {
		t.Fatal("省略 operator 与显式 Equal 应得到相同 hash")
	}

	differentImage := parse(`
variants:
  - name: v
    containers:
      main:
        image: repo:v2
`)
	otherImage := parse(`
variants:
  - name: v
    containers:
      main:
        image: repo:v3
`)
	if differentImage.Hash() == otherImage.Hash() {
		t.Fatal("不同配置应得到不同 hash")
	}
}
