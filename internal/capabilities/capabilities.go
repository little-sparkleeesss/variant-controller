// Package capabilities 根据集群当前的 Node、ResourceSlice、DeviceClass 计算各项能力布尔值。
package capabilities

import (
	"log/slog"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"

	"github.com/little-sparkleeesss/variant-controller/internal/config"
)

// Inputs 是能力判定所需的集群资源快照。
type Inputs struct {
	Nodes          []corev1.Node
	ResourceSlices []resourcev1.ResourceSlice
	DeviceClasses  []resourcev1.DeviceClass
}

// Evaluate 计算所有已定义 capability 的布尔值。
// 配置非法（AnyOf 为空）的 capability 恒为 false。
func Evaluate(caps config.Capabilities, in Inputs, logger *slog.Logger) map[string]bool {
	if logger == nil {
		logger = slog.Default()
	}
	qualifiedNodes := make(map[string]*corev1.Node, len(in.Nodes))
	for i := range in.Nodes {
		node := &in.Nodes[i]
		if isQualifiedNode(node) {
			qualifiedNodes[node.Name] = node
		}
	}

	result := make(map[string]bool, len(caps))
	for name, capability := range caps {
		value := false
		if capability != nil {
			for _, predicate := range capability.AnyOf {
				if evaluatePredicate(name, predicate, qualifiedNodes, in, logger) {
					value = true
					break
				}
			}
		}
		result[name] = value
	}
	return result
}

// isQualifiedNode 判断节点是否为 Ready 且未标记不可调度。
func isQualifiedNode(node *corev1.Node) bool {
	if node.Spec.Unschedulable {
		return false
	}
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

func evaluatePredicate(capName string, pred config.Predicate, qualifiedNodes map[string]*corev1.Node, in Inputs, logger *slog.Logger) bool {
	switch {
	case pred.NodeLabel != nil:
		for _, node := range qualifiedNodes {
			if labelsMatch(node.Labels, pred.NodeLabel) {
				return true
			}
		}
		return false

	case pred.NodeResource != nil:
		for _, node := range qualifiedNodes {
			qty, ok := node.Status.Allocatable[corev1.ResourceName(pred.NodeResource.Name)]
			if !ok {
				continue
			}
			if qty.Cmp(pred.NodeResource.Min) >= 0 {
				return true
			}
		}
		return false

	case pred.DRA != nil:
		return evaluateDRA(capName, pred.DRA, qualifiedNodes, in, logger)

	default:
		return false
	}
}

func labelsMatch(nodeLabels, required map[string]string) bool {
	if len(required) == 0 {
		return false
	}
	for k, want := range required {
		if got, ok := nodeLabels[k]; !ok || got != want {
			return false
		}
	}
	return true
}

func evaluateDRA(capName string, pred *config.DRA, qualifiedNodes map[string]*corev1.Node, in Inputs, logger *slog.Logger) bool {
	if pred.ExtendedResource != "" {
		foundClass := false
		for i := range in.DeviceClasses {
			name := in.DeviceClasses[i].Spec.ExtendedResourceName
			if name != nil && *name == pred.ExtendedResource {
				foundClass = true
				break
			}
		}
		if !foundClass {
			return false
		}
	}

	for i := range in.ResourceSlices {
		slice := &in.ResourceSlices[i]
		if slice.Spec.Driver != pred.Driver {
			continue
		}
		// allNodes: true 的 ResourceSlice 忽略。
		if slice.Spec.AllNodes != nil && *slice.Spec.AllNodes {
			continue
		}
		if slice.Spec.NodeName == nil || *slice.Spec.NodeName == "" {
			continue
		}
		if _, ok := qualifiedNodes[*slice.Spec.NodeName]; !ok {
			continue
		}
		for j := range slice.Spec.Devices {
			if len(pred.DeviceAttributes) == 0 {
				return true
			}
			if deviceMatches(capName, slice.Spec.Devices[j], pred.DeviceAttributes, logger) {
				return true
			}
		}
	}
	return false
}

func deviceMatches(capName string, device resourcev1.Device, required map[string]string, logger *slog.Logger) bool {
	for k, want := range required {
		attr, ok := device.Attributes[resourcev1.QualifiedName(k)]
		if !ok {
			return false
		}
		actual, supported := attributeToString(attr)
		if !supported {
			logger.Debug("DRA 设备属性类型不受支持，视为不匹配",
				"capability", capName,
				"device", device.Name,
				"attribute", k,
			)
			return false
		}
		if actual != want {
			return false
		}
	}
	return true
}

// attributeToString 将 DRA 设备属性按 string/bool/int 转成字符串；其他类型返回 false。
func attributeToString(attr resourcev1.DeviceAttribute) (string, bool) {
	switch {
	case attr.StringValue != nil:
		return *attr.StringValue, true
	case attr.BoolValue != nil:
		return strconv.FormatBool(*attr.BoolValue), true
	case attr.IntValue != nil:
		return strconv.FormatInt(*attr.IntValue, 10), true
	default:
		return "", false
	}
}
