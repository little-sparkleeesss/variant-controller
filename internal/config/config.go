// Package config 负责定义配置模型、解析校验 ConfigMap 中的配置以及计算变体哈希。
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"
)

const (
	// EnabledLabelKey 标记需要由本控制器管理的命名空间。
	EnabledLabelKey   = "variant-enabled"
	EnabledLabelValue = "true"

	// ProfileAnnotationKey 由工作负载模板携带，用于选择 profile。
	ProfileAnnotationKey = "variant-profile"

	// AppliedVariantAnnotationKey webhook 写入的已应用变体名。
	AppliedVariantAnnotationKey = "variant-applied"
	// AppliedHashAnnotationKey webhook 写入的已应用变体配置哈希。
	AppliedHashAnnotationKey = "variant-hash"
)

// Capabilities 保存能力定义，key 为能力名。
// 值为 nil 或 AnyOf 为空时表示该能力配置非法、恒为 false，但能力名仍然被视为“已定义”。
type Capabilities map[string]*Capability

// Capability 表示一个命名布尔条件，任一谓词成立即为 true。
type Capability struct {
	AnyOf []Predicate
}

// Predicate 是能力谓词；解析后只会设置其中一种类型。
type Predicate struct {
	NodeLabel    map[string]string
	NodeResource *NodeResource
	DRA          *DRA
}

// NodeResource 判断合格节点的 allocatable 中是否存在足够数量的资源。
type NodeResource struct {
	Name string
	Min  resource.Quantity
}

// DRA 判断集群中是否存在满足条件的 DRA ResourceSlice 设备以及必要的 DeviceClass。
type DRA struct {
	Driver           string
	ExtendedResource string
	DeviceAttributes map[string]string
}

// Profile 表示一个 profile 及其有序变体列表。
type Profile struct {
	Variants []*Variant
}

// Variant 表示一个可应用的变体配置。
type Variant struct {
	Name         string                       `json:"name"`
	Requires     []string                     `json:"requires"`
	Containers   map[string]ContainerOverride `json:"containers"`
	NodeSelector map[string]string            `json:"nodeSelector"`
	Tolerations  []corev1.Toleration          `json:"tolerations"`

	hash string
}

// ContainerOverride 表示对单个普通容器的覆盖项。
type ContainerOverride struct {
	Image       string            `json:"image,omitempty"`
	ImageSuffix string            `json:"imageSuffix,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Requests    map[string]string `json:"requests,omitempty"`
	Limits      map[string]string `json:"limits,omitempty"`
}

type rawCapability struct {
	AnyOf []rawPredicate `json:"anyOf"`
}

type rawPredicate struct {
	NodeLabel    *map[string]string `json:"nodeLabel,omitempty"`
	NodeResource *rawNodeResource   `json:"nodeResource,omitempty"`
	DRA          *rawDRA            `json:"dra,omitempty"`
}

type rawNodeResource struct {
	Name string  `json:"name"`
	Min  *string `json:"min,omitempty"`
}

type rawDRA struct {
	Driver           string            `json:"driver"`
	ExtendedResource string            `json:"extendedResource,omitempty"`
	DeviceAttributes map[string]string `json:"deviceAttributes,omitempty"`
}

// ParseCapabilities 解析 capabilities ConfigMap 中的 YAML 内容。
// 返回 error 表示整体 YAML/顶层结构解析失败，调用方应保留上一次有效配置；
// 返回的 []error 表示单个 capability 配置非法（已放入结果并标记为不可用），不影响其他 capability。
func ParseCapabilities(data []byte) (Capabilities, []error, error) {
	jsonData, err := yamlToJSONObject(data)
	if err != nil {
		return nil, nil, fmt.Errorf("capabilities 顶层解析失败: %w", err)
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(jsonData, &rawMap); err != nil {
		return nil, nil, fmt.Errorf("capabilities 顶层结构非法: %w", err)
	}

	result := make(Capabilities, len(rawMap))
	var partialErrs []error
	for _, name := range sortedStringKeys(rawMap) {
		capability, err := parseCapability(rawMap[name])
		if err != nil {
			partialErrs = append(partialErrs, fmt.Errorf("capability %q 配置非法: %w", name, err))
			// 保留 capability 名称，但视为恒为 false。
			result[name] = &Capability{}
			continue
		}
		result[name] = capability
	}
	return result, partialErrs, nil
}

func parseCapability(data []byte) (*Capability, error) {
	var raw rawCapability
	if err := decodeStrictJSON(data, &raw); err != nil {
		return nil, err
	}
	if len(raw.AnyOf) == 0 {
		return nil, errors.New("anyOf 不能为空")
	}

	capability := &Capability{AnyOf: make([]Predicate, 0, len(raw.AnyOf))}
	for i, rp := range raw.AnyOf {
		pred, err := parsePredicate(rp)
		if err != nil {
			return nil, fmt.Errorf("anyOf[%d]: %w", i, err)
		}
		capability.AnyOf = append(capability.AnyOf, pred)
	}
	return capability, nil
}

func parsePredicate(rp rawPredicate) (Predicate, error) {
	count := 0
	if rp.NodeLabel != nil {
		count++
	}
	if rp.NodeResource != nil {
		count++
	}
	if rp.DRA != nil {
		count++
	}
	if count != 1 {
		return Predicate{}, errors.New("谓词必须且只能设置 nodeLabel、nodeResource、dra 中的一种")
	}

	switch {
	case rp.NodeLabel != nil:
		if len(*rp.NodeLabel) == 0 {
			return Predicate{}, errors.New("nodeLabel 不能为空")
		}
		labels := make(map[string]string, len(*rp.NodeLabel))
		for k, v := range *rp.NodeLabel {
			if k == "" {
				return Predicate{}, errors.New("nodeLabel 的 key 不能为空")
			}
			labels[k] = v
		}
		return Predicate{NodeLabel: labels}, nil

	case rp.NodeResource != nil:
		if rp.NodeResource.Name == "" {
			return Predicate{}, errors.New("nodeResource.name 不能为空")
		}
		minStr := "1"
		if rp.NodeResource.Min != nil && *rp.NodeResource.Min != "" {
			minStr = *rp.NodeResource.Min
		}
		qty, err := resource.ParseQuantity(minStr)
		if err != nil {
			return Predicate{}, fmt.Errorf("nodeResource.min %q 不是合法 Quantity: %w", minStr, err)
		}
		if qty.Sign() < 0 {
			return Predicate{}, fmt.Errorf("nodeResource.min %q 不能为负数", minStr)
		}
		return Predicate{NodeResource: &NodeResource{Name: rp.NodeResource.Name, Min: qty}}, nil

	default:
		if rp.DRA.Driver == "" {
			return Predicate{}, errors.New("dra.driver 不能为空")
		}
		attrs := make(map[string]string, len(rp.DRA.DeviceAttributes))
		for k, v := range rp.DRA.DeviceAttributes {
			if k == "" {
				return Predicate{}, errors.New("dra.deviceAttributes 的 key 不能为空")
			}
			attrs[k] = v
		}
		if len(attrs) == 0 {
			attrs = nil
		}
		return Predicate{DRA: &DRA{
			Driver:           rp.DRA.Driver,
			ExtendedResource: rp.DRA.ExtendedResource,
			DeviceAttributes: attrs,
		}}, nil
	}
}

func yamlToJSONObject(data []byte) ([]byte, error) {
	jsonData, err := yaml.YAMLToJSON(data)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(jsonData)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("顶层必须是 YAML 映射")
	}
	return trimmed, nil
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("存在多余内容")
		}
		return err
	}
	return nil
}
