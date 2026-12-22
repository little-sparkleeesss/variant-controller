// Package selector 按 profile 中定义的顺序和当前能力选择变体。
package selector

import "github.com/little-sparkleeesss/variant-controller/internal/config"

// Select 按 variants 列表顺序选择第一个 requires 全部满足的变体。
// requires 为空表示永远匹配。没有匹配时返回 nil。
func Select(profile *config.Profile, capabilityValues map[string]bool) *config.Variant {
	return SelectVariant(profile, func(name string) bool {
		return capabilityValues[name]
	})
}

// SelectVariant 使用自定义能力谓词选择变体，便于测试和复用。
func SelectVariant(profile *config.Profile, capabilityTrue func(string) bool) *config.Variant {
	if profile == nil {
		return nil
	}
	for _, variant := range profile.Variants {
		if variant == nil {
			continue
		}
		matched := true
		for _, capability := range variant.Requires {
			if !capabilityTrue(capability) {
				matched = false
				break
			}
		}
		if matched {
			return variant
		}
	}
	return nil
}
