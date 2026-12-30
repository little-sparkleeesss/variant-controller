package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

var variantNamePattern = regexp.MustCompile(`^[a-z0-9-]+$`)

type rawProfile struct {
	Variants []rawVariant `json:"variants"`
}

type rawVariant struct {
	Name         string                  `json:"name"`
	Requires     []string                `json:"requires,omitempty"`
	Containers   map[string]rawContainer `json:"containers,omitempty"`
	NodeSelector map[string]string       `json:"nodeSelector,omitempty"`
	Tolerations  []corev1.Toleration     `json:"tolerations,omitempty"`
}

type rawContainer struct {
	Image       string            `json:"image,omitempty"`
	ImageSuffix string            `json:"imageSuffix,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Requests    map[string]string `json:"requests,omitempty"`
	Limits      map[string]string `json:"limits,omitempty"`
}

// ParseProfile 解析单个 profile 的 YAML 内容并做完整校验。
// 返回错误表示该 profile 非法，调用方应跳过它而不影响其他 profile。
func ParseProfile(data []byte, caps Capabilities) (*Profile, error) {
	jsonData, err := yamlToJSONObject(data)
	if err != nil {
		return nil, fmt.Errorf("profile 顶层解析失败: %w", err)
	}

	var raw rawProfile
	if err := decodeStrictJSON(jsonData, &raw); err != nil {
		return nil, fmt.Errorf("profile 结构非法: %w", err)
	}

	profile := &Profile{Variants: make([]*Variant, 0, len(raw.Variants))}
	seenNames := make(map[string]struct{}, len(raw.Variants))

	for i, rv := range raw.Variants {
		variant, err := parseVariant(rv, caps)
		if err != nil {
			return nil, fmt.Errorf("variants[%d]: %w", i, err)
		}
		if _, exists := seenNames[variant.Name]; exists {
			return nil, fmt.Errorf("变体名 %q 重复", variant.Name)
		}
		seenNames[variant.Name] = struct{}{}
		variant.hash = variant.ComputeHash()
		profile.Variants = append(profile.Variants, variant)
	}
	return profile, nil
}

// ParseProfiles 解析一个 ConfigMap data 中的所有 profile。
// 每个 key 独立解析，单个非法只跳过该 profile；返回每个非法 profile 的错误供调用方记录日志。
func ParseProfiles(data map[string]string, caps Capabilities) (map[string]*Profile, []error) {
	profiles := make(map[string]*Profile, len(data))
	var errs []error
	for _, name := range sortedStringKeys(data) {
		profile, err := ParseProfile([]byte(data[name]), caps)
		if err != nil {
			errs = append(errs, fmt.Errorf("profile %q 配置非法: %w", name, err))
			continue
		}
		profiles[name] = profile
	}
	return profiles, errs
}

func parseVariant(rv rawVariant, caps Capabilities) (*Variant, error) {
	if rv.Name == "" {
		return nil, errors.New("name 不能为空")
	}
	if !variantNamePattern.MatchString(rv.Name) {
		return nil, fmt.Errorf("name %q 必须匹配 [a-z0-9-]+", rv.Name)
	}

	requires := make([]string, len(rv.Requires))
	copy(requires, rv.Requires)
	sort.Strings(requires)
	for _, capabilityName := range requires {
		if capabilityName == "" {
			return nil, errors.New("requires 中存在空能力名")
		}
		if _, ok := caps[capabilityName]; !ok {
			return nil, fmt.Errorf("引用了未定义的 capability %q", capabilityName)
		}
	}

	containers, err := normalizeContainers(rv.Containers)
	if err != nil {
		return nil, err
	}

	var nodeSelector map[string]string
	if len(rv.NodeSelector) > 0 {
		nodeSelector = make(map[string]string, len(rv.NodeSelector))
		for _, k := range sortedStringKeys(rv.NodeSelector) {
			v := rv.NodeSelector[k]
			if k == "" {
				return nil, errors.New("nodeSelector 的 key 不能为空")
			}
			if errs := validation.IsQualifiedName(k); len(errs) > 0 {
				return nil, fmt.Errorf("nodeSelector 的 key %q 非法: %s", k, strings.Join(errs, "; "))
			}
			if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
				return nil, fmt.Errorf("nodeSelector[%q] 的 value %q 非法: %s", k, v, strings.Join(errs, "; "))
			}
			nodeSelector[k] = v
		}
	}

	var tolerations []corev1.Toleration
	if len(rv.Tolerations) > 0 {
		tolerations = make([]corev1.Toleration, 0, len(rv.Tolerations))
		for i, t := range rv.Tolerations {
			if err := validateToleration(t); err != nil {
				return nil, fmt.Errorf("tolerations[%d]: %w", i, err)
			}
			normalized := *t.DeepCopy()
			// Kubernetes 默认将省略的 operator 视为 Equal，统一规范化以便去重和 hash 一致。
			if normalized.Operator == "" {
				normalized.Operator = corev1.TolerationOpEqual
			}
			tolerations = append(tolerations, normalized)
		}
	}

	return &Variant{
		Name:         rv.Name,
		Requires:     requires,
		Containers:   containers,
		NodeSelector: nodeSelector,
		Tolerations:  tolerations,
	}, nil
}

func normalizeContainers(raw map[string]rawContainer) (map[string]ContainerOverride, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	result := make(map[string]ContainerOverride, len(raw))
	for _, name := range sortedStringKeys(raw) {
		if name == "" {
			return nil, errors.New("containers 中的容器名不能为空")
		}
		rc := raw[name]
		if rc.Image != "" && rc.ImageSuffix != "" {
			return nil, fmt.Errorf("容器 %q 不能同时设置 image 和 imageSuffix", name)
		}

		var env map[string]string
		if len(rc.Env) > 0 {
			env = make(map[string]string, len(rc.Env))
			for _, k := range sortedStringKeys(rc.Env) {
				if k == "" {
					return nil, fmt.Errorf("容器 %q 的 env 中存在空变量名", name)
				}
				if errs := validation.IsEnvVarName(k); len(errs) > 0 {
					return nil, fmt.Errorf("容器 %q 的 env 变量名 %q 非法: %s", name, k, strings.Join(errs, "; "))
				}
				env[k] = rc.Env[k]
			}
		}

		requests, limits, err := normalizeResources(rc.Requests, rc.Limits)
		if err != nil {
			return nil, fmt.Errorf("容器 %q: %w", name, err)
		}

		result[name] = ContainerOverride{
			Image:       rc.Image,
			ImageSuffix: rc.ImageSuffix,
			Env:         env,
			Requests:    requests,
			Limits:      limits,
		}
	}
	return result, nil
}

// normalizeResources 校验并规范化 requests/limits。
// 扩展资源（非 kubernetes.io/ 前缀且不以 requests. 开头的限定名）要求 requests 与 limits 相等且为整数，只写一边时自动补齐另一边；
// 其他资源只按配置保留对应字段，不互相补齐，但两边都配置时必须满足 requests <= limits。
func normalizeResources(rawRequests, rawLimits map[string]string) (map[string]string, map[string]string, error) {
	reqQty, err := parseResourceList(rawRequests, "requests")
	if err != nil {
		return nil, nil, err
	}
	limQty, err := parseResourceList(rawLimits, "limits")
	if err != nil {
		return nil, nil, err
	}

	keysSet := make(map[string]struct{}, len(reqQty)+len(limQty))
	for k := range reqQty {
		keysSet[k] = struct{}{}
	}
	for k := range limQty {
		keysSet[k] = struct{}{}
	}
	keys := make([]string, 0, len(keysSet))
	for k := range keysSet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var requests, limits map[string]string
	for _, name := range keys {
		rq, hasReq := reqQty[name]
		lq, hasLim := limQty[name]

		if isExtendedResource(name) {
			if hasReq && hasLim && rq.Cmp(lq) != 0 {
				return nil, nil, fmt.Errorf("扩展资源 %q 的 requests(%s) 与 limits(%s) 必须相等", name, rq.String(), lq.String())
			}
			chosen := rq
			if !hasReq {
				chosen = lq
			}
			if requests == nil {
				requests = make(map[string]string)
			}
			if limits == nil {
				limits = make(map[string]string)
			}
			canonical := chosen.String()
			requests[name] = canonical
			limits[name] = canonical
			continue
		}

		if hasReq && hasLim && rq.Cmp(lq) > 0 {
			return nil, nil, fmt.Errorf("资源 %q 的 requests(%s) 不能大于 limits(%s)", name, rq.String(), lq.String())
		}

		if hasReq {
			if requests == nil {
				requests = make(map[string]string)
			}
			requests[name] = rq.String()
		}
		if hasLim {
			if limits == nil {
				limits = make(map[string]string)
			}
			limits[name] = lq.String()
		}
	}
	return requests, limits, nil
}

func parseResourceList(raw map[string]string, field string) (map[string]resource.Quantity, error) {
	quantities := make(map[string]resource.Quantity, len(raw))
	for _, k := range sortedStringKeys(raw) {
		if k == "" {
			return nil, fmt.Errorf("%s 中的资源名不能为空", field)
		}
		if errs := validateContainerResourceName(k); len(errs) > 0 {
			return nil, fmt.Errorf("%s 中的资源名 %q 非法: %s", field, k, strings.Join(errs, "; "))
		}
		q, err := resource.ParseQuantity(raw[k])
		if err != nil {
			return nil, fmt.Errorf("%s[%q] 不是合法 Quantity: %w", field, k, err)
		}
		if q.Sign() < 0 {
			return nil, fmt.Errorf("%s[%q] 不能为负数: %s", field, k, raw[k])
		}
		if isExtendedResource(k) && !isIntegerQuantity(q) {
			return nil, fmt.Errorf("%s[%q] 扩展资源的值必须是整数: %s", field, k, raw[k])
		}
		quantities[k] = q
	}
	return quantities, nil
}

// validateContainerResourceName 与上游 K8s validateContainerResourceName 校验口径一致。
func validateContainerResourceName(name string) []string {
	if errs := validation.IsQualifiedName(name); len(errs) > 0 {
		return errs
	}
	if !strings.Contains(name, "/") {
		if !isStandardContainerResource(name) {
			return []string{"必须是容器支持的标准资源类型 (cpu, memory, ephemeral-storage, hugepages-*) 或带域名前缀的完整限定名"}
		}
		return nil
	}
	if !isNativeResource(name) && !isExtendedResource(name) {
		return []string{"不符合扩展资源命名规范 (不能以 requests. 开头)"}
	}
	return nil
}

// isNativeResource 与上游 helper.IsNativeResource 一致: 不含 "/" 或带 "kubernetes.io/" 命名空间前缀。
func isNativeResource(name string) bool {
	return !strings.Contains(name, "/") || strings.Contains(name, corev1.ResourceDefaultNamespacePrefix)
}

// isStandardContainerResource 与上游 helper.IsStandardContainerResourceName 一致。
func isStandardContainerResource(name string) bool {
	switch corev1.ResourceName(name) {
	case corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage:
		return true
	}
	return strings.HasPrefix(name, corev1.ResourceHugePagesPrefix)
}

// isExtendedResource 与上游 helper.IsExtendedResourceName 一致: 非原生资源, 不以 "requests." 开头且满足限定名规则。
func isExtendedResource(name string) bool {
	if isNativeResource(name) || strings.HasPrefix(name, corev1.DefaultResourceRequestsPrefix) {
		return false
	}
	return len(validation.IsQualifiedName(corev1.DefaultResourceRequestsPrefix+name)) == 0
}

// isIntegerQuantity 判断 Quantity 是否为整数（与 Kubernetes 对扩展资源 "must be an integer" 的校验口径一致）。
func isIntegerQuantity(q resource.Quantity) bool {
	return q.MilliValue()%1000 == 0
}

func validateToleration(t corev1.Toleration) error {
	switch t.Operator {
	case "", corev1.TolerationOpEqual, corev1.TolerationOpExists:
	default:
		return fmt.Errorf("operator %q 非法", t.Operator)
	}
	switch t.Effect {
	case "", corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute:
	default:
		return fmt.Errorf("effect %q 非法", t.Effect)
	}
	if t.TolerationSeconds != nil {
		if *t.TolerationSeconds < 0 {
			return errors.New("tolerationSeconds 不能为负数")
		}
		if t.Effect != corev1.TaintEffectNoExecute {
			return errors.New("设置 tolerationSeconds 时 effect 必须为 NoExecute")
		}
	}
	if t.Key != "" {
		if errs := validation.IsQualifiedName(t.Key); len(errs) > 0 {
			return fmt.Errorf("key %q 非法: %s", t.Key, strings.Join(errs, "; "))
		}
	}
	if t.Value != "" {
		if errs := validation.IsValidLabelValue(t.Value); len(errs) > 0 {
			return fmt.Errorf("value %q 非法: %s", t.Value, strings.Join(errs, "; "))
		}
	}
	if t.Operator == corev1.TolerationOpExists {
		if t.Value != "" {
			return errors.New("operator 为 Exists 时 value 必须为空")
		}
	} else if t.Key == "" {
		return errors.New("operator 为 Equal 时 key 不能为空")
	}
	return nil
}

type canonicalVariant struct {
	Name         string                       `json:"name"`
	Requires     []string                     `json:"requires"`
	Containers   map[string]ContainerOverride `json:"containers"`
	NodeSelector map[string]string            `json:"nodeSelector"`
	Tolerations  []corev1.Toleration          `json:"tolerations"`
}

func (v *Variant) canonicalJSON() []byte {
	requires := make([]string, len(v.Requires))
	copy(requires, v.Requires)
	sort.Strings(requires)

	containers := v.Containers
	if containers == nil {
		containers = map[string]ContainerOverride{}
	}
	nodeSelector := v.NodeSelector
	if nodeSelector == nil {
		nodeSelector = map[string]string{}
	}
	tolerations := v.Tolerations
	if tolerations == nil {
		tolerations = []corev1.Toleration{}
	}

	canonical := canonicalVariant{
		Name:         v.Name,
		Requires:     requires,
		Containers:   containers,
		NodeSelector: nodeSelector,
		Tolerations:  tolerations,
	}
	data, err := json.Marshal(canonical)
	if err != nil {
		// 结构体仅包含基础类型与 JSON 友好的 k8s 类型，正常不会失败。
		panic(fmt.Sprintf("序列化规范化变体失败: %v", err))
	}
	return data
}

// ComputeHash 返回变体规范化 JSON 的 SHA-256 十六进制字符串。
func (v *Variant) ComputeHash() string {
	sum := sha256.Sum256(v.canonicalJSON())
	return hex.EncodeToString(sum[:])
}

// Hash 返回解析时计算的哈希；若变体不是通过解析构建的则即时计算。
func (v *Variant) Hash() string {
	if v.hash != "" {
		return v.hash
	}
	return v.ComputeHash()
}

func sortedStringKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
