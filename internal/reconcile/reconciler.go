package reconcile

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/little-sparkleeesss/variant-controller/internal/config"
	"github.com/little-sparkleeesss/variant-controller/internal/mutate"
	selector "github.com/little-sparkleeesss/variant-controller/internal/select"
	"github.com/little-sparkleeesss/variant-controller/internal/state"
)

// ReconcilerOptions 控制 reconciler 的删除行为。
type ReconcilerOptions struct {
	MaxDeletionsPerRound   int
	BaselineDeleteCooldown time.Duration
}

// Reconciler 检查 Pod 上的 applied-* 注解是否与期望一致，并删除过期 Pod。
type Reconciler struct {
	client   kubernetes.Interface
	store    *state.Store
	logger   *slog.Logger
	opts     ReconcilerOptions
	now      func() time.Time
	lastBase map[string]time.Time
}

// NewReconciler 创建 Reconciler。
func NewReconciler(client kubernetes.Interface, store *state.Store, opts ReconcilerOptions, logger *slog.Logger) *Reconciler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Reconciler{
		client:   client,
		store:    store,
		logger:   logger,
		opts:     opts,
		now:      time.Now,
		lastBase: map[string]time.Time{},
	}
}

// ReconcileOnce 执行一轮过期 Pod 检查与删除。
func (r *Reconciler) ReconcileOnce(ctx context.Context) error {
	snap := r.store.Load()
	if snap == nil || !snap.CapabilitiesLoaded || !snap.Ready {
		r.logger.Debug("能力快照未初始化，跳过本轮 reconcile")
		return nil
	}

	namespaces := make([]string, 0, len(snap.EnabledNamespaces))
	for ns := range snap.EnabledNamespaces {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)

	var pods []corev1.Pod
	for _, ns := range namespaces {
		list, err := r.client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			r.logger.Error("列出命名空间 Pod 失败，跳过本轮 reconcile", "namespace", ns, "error", err)
			return fmt.Errorf("列出命名空间 %s 的 Pod 失败: %w", ns, err)
		}
		pods = append(pods, list.Items...)
	}

	// 保证处理顺序确定，配合单轮删除上限使行为可预期。
	sort.Slice(pods, func(i, j int) bool {
		if pods[i].Namespace != pods[j].Namespace {
			return pods[i].Namespace < pods[j].Namespace
		}
		return pods[i].Name < pods[j].Name
	})

	now := r.now()
	deleted := 0

	for i := range pods {
		pod := &pods[i]
		if pod.Annotations == nil {
			continue
		}
		profileName, hasProfile := pod.Annotations[config.ProfileAnnotationKey]
		if !hasProfile {
			continue
		}

		if pod.DeletionTimestamp != nil {
			r.logger.Debug("Pod 正在删除，跳过", "namespace", pod.Namespace, "pod", pod.Name)
			continue
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			r.logger.Debug("Pod 已处于终态，跳过", "namespace", pod.Namespace, "pod", pod.Name, "phase", pod.Status.Phase)
			continue
		}
		owner := controllerOwner(pod)
		if owner == nil {
			r.logger.Debug("Pod 没有 controller ownerReference，跳过", "namespace", pod.Namespace, "pod", pod.Name)
			continue
		}

		log := r.logger.With("namespace", pod.Namespace, "pod", pod.Name, "profile", profileName)

		if !snap.ProfilesLoaded[pod.Namespace] {
			log.Debug("命名空间 profile 配置未成功加载，跳过")
			continue
		}
		profile := snap.Profiles[pod.Namespace][profileName]
		if profile == nil {
			log.Warn("Pod 引用的 profile 不存在，跳过")
			continue
		}
		variant := selector.Select(profile, snap.CapabilityValues)
		if variant == nil {
			log.Warn("profile 当前没有匹配的变体，跳过")
			continue
		}

		expectedVariant := variant.Name
		expectedHash := variant.Hash()
		appliedVariant := pod.Annotations[config.AppliedVariantAnnotationKey]
		appliedHash := pod.Annotations[config.AppliedHashAnnotationKey]
		// 空值注解不能视为曾被变体成功改写，否则模板误写空注解时会绕过基线检查与冷却。
		hasAppliedVariant := appliedVariant != ""

		if hasAppliedVariant && appliedVariant == expectedVariant && appliedHash == expectedHash {
			continue
		}

		baseline := !hasAppliedVariant
		ownerKey := ownerCooldownKey(pod.Namespace, owner)
		if baseline {
			if last, ok := r.lastBase[ownerKey]; ok && r.opts.BaselineDeleteCooldown > 0 {
				if now.Sub(last) < r.opts.BaselineDeleteCooldown {
					log.Warn("无注解基线 Pod 处于删除冷却期，跳过",
						"owner", ownerKey,
						"cooldown", r.opts.BaselineDeleteCooldown.String(),
					)
					continue
				}
			}

			// 基线 Pod 的镜像来自模板，需要确认新变体确实可以应用，避免删除后 webhook 无法改写。
			if _, _, err := mutate.Apply(pod, variant); err != nil {
				log.Warn("变体无法应用到基线 Pod，跳过", "variant", expectedVariant, "error", err)
				continue
			}
		}

		if deleted >= r.opts.MaxDeletionsPerRound {
			r.logger.Debug("达到单轮删除上限，停止本轮删除", "limit", r.opts.MaxDeletionsPerRound)
			break
		}

		log = log.With("expected-variant", expectedVariant, "expected-hash", expectedHash)
		deleteOpts := metav1.DeleteOptions{}
		if pod.UID != "" {
			uid := pod.UID
			deleteOpts.Preconditions = &metav1.Preconditions{UID: &uid}
		}
		if err := r.client.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, deleteOpts); err != nil {
			if apierrors.IsNotFound(err) {
				log.Debug("Pod 已不存在，无需删除")
				continue
			}
			if apierrors.IsConflict(err) {
				log.Debug("Pod 已被同名新实例替换，跳过删除")
				continue
			}
			log.Error("删除过期 Pod 失败", "error", err)
			continue
		}
		deleted++

		if baseline {
			r.lastBase[ownerKey] = now
			log.Info("已删除无注解基线 Pod，等待重建后重新应用变体", "owner", ownerKey)
		} else {
			log.Info("已删除过期 Pod，等待所属控制器重建",
				"applied-variant", appliedVariant,
				"applied-hash", appliedHash,
			)
		}
	}

	// 清理已过期的冷却记录。
	for key, deletedAt := range r.lastBase {
		if r.opts.BaselineDeleteCooldown <= 0 || now.Sub(deletedAt) >= r.opts.BaselineDeleteCooldown {
			delete(r.lastBase, key)
		}
	}
	return nil
}

func controllerOwner(pod *corev1.Pod) *metav1.OwnerReference {
	for i := range pod.OwnerReferences {
		ref := &pod.OwnerReferences[i]
		if ref.Controller != nil && *ref.Controller {
			return ref
		}
	}
	return nil
}

func ownerCooldownKey(namespace string, owner *metav1.OwnerReference) string {
	if owner.UID != "" {
		return namespace + "/" + string(owner.UID)
	}
	return fmt.Sprintf("%s/%s/%s/%s", namespace, owner.APIVersion, owner.Kind, owner.Name)
}
