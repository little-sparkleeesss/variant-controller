// Package mutate 负责把选中的变体应用到 Pod，并生成 JSON Patch。
package mutate

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/little-sparkleeesss/variant-controller/internal/config"
)

// ErrInapplicable 表示变体无法应用到当前 Pod（例如 imageSuffix 无法解析当前镜像）。
var ErrInapplicable = errors.New("变体无法应用到当前 Pod")

// Apply 深拷贝 Pod 并应用变体覆盖项。
// 返回 warnings 表示不致命的问题（例如容器不存在）；返回 error 时调用方应放弃整个 Pod 改写。
func Apply(pod *corev1.Pod, variant *config.Variant) (*corev1.Pod, []string, error) {
	if pod == nil {
		return nil, nil, errors.New("pod 不能为空")
	}
	if variant == nil {
		return nil, nil, errors.New("variant 不能为空")
	}

	mutated := pod.DeepCopy()
	var warnings []string

	containersByName := make(map[string]int, len(mutated.Spec.Containers))
	for i := range mutated.Spec.Containers {
		name := mutated.Spec.Containers[i].Name
		if _, exists := containersByName[name]; !exists {
			containersByName[name] = i
		}
	}

	containerNames := make([]string, 0, len(variant.Containers))
	for name := range variant.Containers {
		containerNames = append(containerNames, name)
	}
	sort.Strings(containerNames)
	for _, name := range containerNames {
		idx, ok := containersByName[name]
		if !ok {
			warnings = append(warnings, fmt.Sprintf("容器 %q 不存在于 Pod spec.containers，跳过该容器", name))
			continue
		}
		if err := applyContainer(&mutated.Spec.Containers[idx], variant.Containers[name]); err != nil {
			return nil, warnings, err
		}
	}

	if len(variant.NodeSelector) > 0 {
		if mutated.Spec.NodeSelector == nil {
			mutated.Spec.NodeSelector = make(map[string]string, len(variant.NodeSelector))
		}
		for k, v := range variant.NodeSelector {
			mutated.Spec.NodeSelector[k] = v
		}
	}

	for i := range variant.Tolerations {
		tol := &variant.Tolerations[i]
		if !containsToleration(mutated.Spec.Tolerations, tol) {
			mutated.Spec.Tolerations = append(mutated.Spec.Tolerations, *tol.DeepCopy())
		}
	}

	return mutated, warnings, nil
}

func applyContainer(container *corev1.Container, override config.ContainerOverride) error {
	if override.Image != "" {
		container.Image = override.Image
	}
	if override.ImageSuffix != "" {
		newImage, err := appendImageSuffix(container.Image, override.ImageSuffix)
		if err != nil {
			return fmt.Errorf("%w: 容器 %q 镜像 %q: %v", ErrInapplicable, container.Name, container.Image, err)
		}
		container.Image = newImage
	}

	if len(override.Env) > 0 {
		applyEnv(container, override.Env)
	}

	if len(override.Requests) > 0 {
		if container.Resources.Requests == nil {
			container.Resources.Requests = make(corev1.ResourceList, len(override.Requests))
		}
		for resourceName, rawQty := range override.Requests {
			qty, err := resource.ParseQuantity(rawQty)
			if err != nil {
				return fmt.Errorf("容器 %q requests[%q] 解析失败: %w", container.Name, resourceName, err)
			}
			container.Resources.Requests[corev1.ResourceName(resourceName)] = qty
		}
	}
	if len(override.Limits) > 0 {
		if container.Resources.Limits == nil {
			container.Resources.Limits = make(corev1.ResourceList, len(override.Limits))
		}
		for resourceName, rawQty := range override.Limits {
			qty, err := resource.ParseQuantity(rawQty)
			if err != nil {
				return fmt.Errorf("容器 %q limits[%q] 解析失败: %w", container.Name, resourceName, err)
			}
			container.Resources.Limits[corev1.ResourceName(resourceName)] = qty
		}
	}
	if err := validateRequestsLimits(container); err != nil {
		return err
	}
	return nil
}

// validateRequestsLimits 校验合并后的容器资源满足 requests <= limits（Kubernetes 的要求）。
func validateRequestsLimits(container *corev1.Container) error {
	names := make([]string, 0, len(container.Resources.Requests))
	for name := range container.Resources.Requests {
		names = append(names, string(name))
	}
	sort.Strings(names)
	for _, raw := range names {
		name := corev1.ResourceName(raw)
		limit, ok := container.Resources.Limits[name]
		if !ok {
			continue
		}
		request := container.Resources.Requests[name]
		if request.Cmp(limit) > 0 {
			return fmt.Errorf("容器 %q 资源 %q 的 requests(%s) 不能大于 limits(%s)",
				container.Name, name, request.String(), limit.String())
		}
	}
	return nil
}

func applyEnv(container *corev1.Container, overrides map[string]string) {
	existingIdx := make(map[string]int, len(container.Env))
	for i := range container.Env {
		name := container.Env[i].Name
		if _, exists := existingIdx[name]; !exists {
			existingIdx[name] = i
		}
	}

	names := make([]string, 0, len(overrides))
	for name := range overrides {
		names = append(names, name)
	}
	sort.Strings(names)

	var appended []corev1.EnvVar
	for _, name := range names {
		value := overrides[name]
		if idx, ok := existingIdx[name]; ok {
			container.Env[idx].Value = value
			container.Env[idx].ValueFrom = nil
			continue
		}
		appended = append(appended, corev1.EnvVar{Name: name, Value: value})
	}
	container.Env = append(container.Env, appended...)
}

// appendImageSuffix 在镜像 tag 末尾追加后缀，正确处理带端口 registry 与 digest。
func appendImageSuffix(image, suffix string) (string, error) {
	if strings.Contains(image, "@") {
		return "", errors.New("镜像使用 digest，无法追加 tag 后缀")
	}
	lastSlash := strings.LastIndex(image, "/")
	lastColon := strings.LastIndex(image, ":")
	if lastColon <= lastSlash {
		return "", errors.New("镜像没有 tag")
	}
	if lastColon == len(image)-1 {
		return "", errors.New("镜像 tag 为空")
	}
	return image + suffix, nil
}

func containsToleration(existing []corev1.Toleration, target *corev1.Toleration) bool {
	for i := range existing {
		if tolerationsEqual(&existing[i], target) {
			return true
		}
	}
	return false
}

func tolerationsEqual(a, b *corev1.Toleration) bool {
	// 比较所有字段（包括指向 tolerationSeconds 的值）；省略的 operator 视为 Kubernetes 默认的 Equal。
	return reflect.DeepEqual(normalizeToleration(*a), normalizeToleration(*b))
}

func normalizeToleration(t corev1.Toleration) corev1.Toleration {
	if t.Operator == "" {
		t.Operator = corev1.TolerationOpEqual
	}
	return t
}
