// Package state 保存 webhook 与 reconciler 共享的只读内存快照。
package state

import (
	"sync/atomic"

	"github.com/little-sparkleeesss/variant-controller/internal/config"
)

// Snapshot 是一次刷新后发布的不可变快照；发布后其中的 map 不再被修改。
type Snapshot struct {
	// CapabilitiesLoaded 表示 capabilities 配置至少成功加载过一次。
	CapabilitiesLoaded bool
	// CapabilityValues 保存当前各 capability 的布尔值。
	CapabilityValues map[string]bool
	// Ready 表示 capabilities 已加载且至少完成过一次能力快照计算。
	Ready bool
	// EnabledNamespaces 是当前带 enabled 标签的命名空间集合。
	EnabledNamespaces map[string]struct{}
	// Profiles 保存各已加载命名空间中的 profile 配置：namespace -> profile 名 -> profile。
	Profiles map[string]map[string]*config.Profile
	// ProfilesLoaded 标记命名空间的 variant-profiles 是否至少成功加载过一次。
	ProfilesLoaded map[string]bool
}

func emptySnapshot() *Snapshot {
	return &Snapshot{
		CapabilityValues:  map[string]bool{},
		EnabledNamespaces: map[string]struct{}{},
		Profiles:          map[string]map[string]*config.Profile{},
		ProfilesLoaded:    map[string]bool{},
	}
}

// Store 通过原子指针提供无锁读取。
type Store struct {
	cur atomic.Pointer[Snapshot]
}

// NewStore 创建初始化为空的 Store。
func NewStore() *Store {
	s := &Store{}
	s.cur.Store(emptySnapshot())
	return s
}

// Load 返回当前快照；快照内容不可修改。
func (s *Store) Load() *Snapshot {
	return s.cur.Load()
}

// Store 发布新的快照。
func (s *Store) Store(snapshot *Snapshot) {
	if snapshot == nil {
		snapshot = emptySnapshot()
	}
	s.cur.Store(snapshot)
}
