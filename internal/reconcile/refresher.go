// Package reconcile 包含配置/能力刷新器与过期 Pod 的检查、删除逻辑。
package reconcile

import (
	"context"
	"fmt"
	"log/slog"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/little-sparkleeesss/variant-controller/internal/capabilities"
	"github.com/little-sparkleeesss/variant-controller/internal/config"
	"github.com/little-sparkleeesss/variant-controller/internal/state"
)

// Options 是 Refresher 所需的配置位置参数。
type Options struct {
	CapabilitiesNamespace string
	CapabilitiesName      string
	CapabilitiesKey       string
	ProfilesConfigMapName string
}

// Refresher 周期读取配置和集群资源并发布新的内存快照。
type Refresher struct {
	client kubernetes.Interface
	store  *state.Store
	opts   Options
	logger *slog.Logger

	// 以下字段只由刷新循环（单 goroutine）访问，保存上一次有效配置用于失败时保留。
	capsConfig     config.Capabilities
	capsLoaded     bool
	profiles       map[string]map[string]*config.Profile
	profilesLoaded map[string]bool
}

// NewRefresher 创建 Refresher。
func NewRefresher(client kubernetes.Interface, store *state.Store, opts Options, logger *slog.Logger) *Refresher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Refresher{
		client:         client,
		store:          store,
		opts:           opts,
		logger:         logger,
		profiles:       map[string]map[string]*config.Profile{},
		profilesLoaded: map[string]bool{},
	}
}

// Refresh 执行一轮刷新；发生关键 API 错误时直接返回错误并保留上一次快照。
func (r *Refresher) Refresh(ctx context.Context) error {
	// 1. 枚举启用命名空间。
	nsList, err := r.client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		r.logger.Error("列出命名空间失败", "error", err)
		return fmt.Errorf("列出命名空间失败: %w", err)
	}
	enabled := make(map[string]struct{})
	for i := range nsList.Items {
		ns := &nsList.Items[i]
		if ns.Labels[config.EnabledLabelKey] == config.EnabledLabelValue {
			enabled[ns.Name] = struct{}{}
		}
	}

	// 2. 拉取集群能力判定所需资源；任一步失败则放弃本轮刷新，避免基于不完整数据发布快照。
	nodes, err := r.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		r.logger.Error("列出 Node 失败", "error", err)
		return fmt.Errorf("列出 Node 失败: %w", err)
	}
	slices, err := r.client.ResourceV1().ResourceSlices().List(ctx, metav1.ListOptions{})
	if err != nil {
		r.logger.Error("列出 ResourceSlice 失败", "error", err)
		return fmt.Errorf("列出 ResourceSlice 失败: %w", err)
	}
	deviceClasses, err := r.client.ResourceV1().DeviceClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		r.logger.Error("列出 DeviceClass 失败", "error", err)
		return fmt.Errorf("列出 DeviceClass 失败: %w", err)
	}

	// 3. 加载 capabilities 配置；解析失败时保留上一次有效配置。
	capsConfig := r.capsConfig
	capsLoaded := r.capsLoaded
	capCM, err := r.client.CoreV1().ConfigMaps(r.opts.CapabilitiesNamespace).Get(ctx, r.opts.CapabilitiesName, metav1.GetOptions{})
	if err != nil {
		r.logger.Error("加载 capabilities ConfigMap 失败，保留上一次有效配置",
			"configmap", r.opts.CapabilitiesNamespace+"/"+r.opts.CapabilitiesName,
			"error", err,
		)
	} else if raw, ok := capCM.Data[r.opts.CapabilitiesKey]; !ok {
		r.logger.Error("capabilities ConfigMap 缺少指定 key，保留上一次有效配置",
			"configmap", r.opts.CapabilitiesNamespace+"/"+r.opts.CapabilitiesName,
			"key", r.opts.CapabilitiesKey,
		)
	} else {
		parsed, partialErrs, parseErr := config.ParseCapabilities([]byte(raw))
		if parseErr != nil {
			r.logger.Error("解析 capabilities 配置失败，保留上一次有效配置", "error", parseErr)
		} else {
			for _, perr := range partialErrs {
				r.logger.Error("capability 配置非法，视为不可用", "error", perr)
			}
			capsConfig = parsed
			capsLoaded = true
		}
	}

	// 4. 加载各启用命名空间的 variant-profiles；ConfigMap 不存在时视为空配置，读取失败时保留该命名空间上一次有效配置。
	profiles := make(map[string]map[string]*config.Profile, len(enabled))
	profilesLoaded := make(map[string]bool, len(enabled))
	namespaces := make([]string, 0, len(enabled))
	for ns := range enabled {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)

	for _, ns := range namespaces {
		profileCM, err := r.client.CoreV1().ConfigMaps(ns).Get(ctx, r.opts.ProfilesConfigMapName, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				r.logger.Warn("命名空间 profile ConfigMap 不存在，按空配置处理",
					"namespace", ns,
					"configmap", r.opts.ProfilesConfigMapName,
				)
				if r.profilesLoaded[ns] {
					profiles[ns] = map[string]*config.Profile{}
					profilesLoaded[ns] = true
				}
				continue
			}
			r.logger.Error("加载命名空间 profile ConfigMap 失败，保留上一次有效配置",
				"namespace", ns,
				"configmap", r.opts.ProfilesConfigMapName,
				"error", err,
			)
			retainProfiles(ns, r, profiles, profilesLoaded)
			continue
		}

		nsProfiles, profileErrs := config.ParseProfiles(profileCM.Data, capsConfig)
		for _, perr := range profileErrs {
			r.logger.Error("profile 配置非法，跳过该 profile", "namespace", ns, "error", perr)
		}
		profiles[ns] = nsProfiles
		profilesLoaded[ns] = true
	}

	// 5. 计算能力快照。
	values := map[string]bool{}
	ready := false
	if capsLoaded {
		values = capabilities.Evaluate(capsConfig, capabilities.Inputs{
			Nodes:          nodes.Items,
			ResourceSlices: slices.Items,
			DeviceClasses:  deviceClasses.Items,
		}, r.logger)
		ready = true
	}

	// 6. 提交保留状态并发布新快照。
	r.capsConfig = capsConfig
	r.capsLoaded = capsLoaded
	r.profiles = profiles
	r.profilesLoaded = profilesLoaded
	r.store.Store(&state.Snapshot{
		CapabilitiesLoaded: capsLoaded,
		CapabilityValues:   values,
		Ready:              ready,
		EnabledNamespaces:  enabled,
		Profiles:           profiles,
		ProfilesLoaded:     profilesLoaded,
	})
	return nil
}

// retainProfiles 在某命名空间配置文件读取失败（非 NotFound）时保留上一次有效配置。
func retainProfiles(ns string, r *Refresher, profiles map[string]map[string]*config.Profile, profilesLoaded map[string]bool) {
	if !r.profilesLoaded[ns] {
		return
	}
	if prev, ok := r.profiles[ns]; ok {
		profiles[ns] = prev
	} else {
		profiles[ns] = map[string]*config.Profile{}
	}
	profilesLoaded[ns] = true
}
