package reconcile

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/little-sparkleeesss/variant-controller/internal/config"
	"github.com/little-sparkleeesss/variant-controller/internal/state"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func enabledNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{config.EnabledLabelKey: config.EnabledLabelValue},
		},
	}
}

func capabilitiesConfigMap(yaml string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "variant-capabilities",
			Namespace: "variant-controller",
		},
		Data: map[string]string{"capabilities.yaml": yaml},
	}
}

func profilesConfigMap(namespace string, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "variant-profiles",
			Namespace: namespace,
		},
		Data: data,
	}
}

func readyNode(name string, labels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

const testCapabilitiesYAML = `
arm64:
  anyOf:
    - nodeLabel:
        kubernetes.io/arch: arm64
`

const testProfilesYAML = `
variants:
  - name: arm
    requires: [arm64]
    containers:
      main:
        image: ghcr.io/example/app:arm64
`

func newTestRefresher(client *fake.Clientset) (*Refresher, *state.Store) {
	store := state.NewStore()
	refresher := NewRefresher(client, store, Options{
		CapabilitiesNamespace: "variant-controller",
		CapabilitiesName:      "variant-capabilities",
		CapabilitiesKey:       "capabilities.yaml",
		ProfilesConfigMapName: "variant-profiles",
	}, discardLogger())
	return refresher, store
}

func TestRefresherMultiNamespaceIsolationAndRetention(t *testing.T) {
	nsAProfile := `
variants:
  - name: a-variant
    requires: []
`
	nsBProfile := `
variants:
  - name: b-variant
    requires: []
`
	client := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "plain"}},
		enabledNamespace("ns-a"),
		enabledNamespace("ns-b"),
		capabilitiesConfigMap(testCapabilitiesYAML),
		profilesConfigMap("ns-a", map[string]string{"app": nsAProfile}),
		profilesConfigMap("ns-b", map[string]string{"app": nsBProfile, "bad": "variants: [oops"}),
		readyNode("node1", map[string]string{"kubernetes.io/arch": "arm64"}),
	)
	refresher, store := newTestRefresher(client)

	ctx := context.Background()
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("首次 Refresh 失败: %v", err)
	}
	snap := store.Load()
	if !snap.Ready || !snap.CapabilitiesLoaded {
		t.Fatal("首次刷新后应已就绪")
	}
	if !snap.CapabilityValues["arm64"] {
		t.Fatalf("arm64 能力应为 true: %v", snap.CapabilityValues)
	}
	if _, ok := snap.EnabledNamespaces["plain"]; ok || len(snap.EnabledNamespaces) != 2 {
		t.Fatalf("只应枚举启用命名空间: %v", snap.EnabledNamespaces)
	}
	if got := snap.Profiles["ns-a"]["app"].Variants[0].Name; got != "a-variant" {
		t.Fatalf("ns-a profile 解析错误: %s", got)
	}
	if got := snap.Profiles["ns-b"]["app"].Variants[0].Name; got != "b-variant" {
		t.Fatalf("ns-b profile 解析错误: %s", got)
	}
	if _, ok := snap.Profiles["ns-b"]["bad"]; ok {
		t.Fatal("非法 profile 应被跳过且不影响其他 profile")
	}

	// ns-a 的 ConfigMap 增加一个非法 profile：只跳过非法项，ns-b 不受影响。
	cmA, err := client.CoreV1().ConfigMaps("ns-a").Get(ctx, "variant-profiles", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cmA.Data = map[string]string{"app": nsAProfile, "bad": "variants: [invalid"}
	if _, err := client.CoreV1().ConfigMaps("ns-a").Update(ctx, cmA, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("第二次 Refresh 失败: %v", err)
	}
	snap = store.Load()
	if got := snap.Profiles["ns-a"]["app"].Variants[0].Name; got != "a-variant" {
		t.Fatalf("合法 profile 不应被非法项影响: %s", got)
	}
	if _, ok := snap.Profiles["ns-a"]["bad"]; ok {
		t.Fatal("非法 profile 应被跳过")
	}
	if got := snap.Profiles["ns-b"]["app"].Variants[0].Name; got != "b-variant" {
		t.Fatalf("ns-b profile 不应受影响: %s", got)
	}

	// ns-a 的 ConfigMap 内容全部非法，逐个跳过。
	cmA.Data = map[string]string{"app": "variants: [invalid"}
	if _, err := client.CoreV1().ConfigMaps("ns-a").Update(ctx, cmA, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("内容非法 Refresh 失败: %v", err)
	}
	snap = store.Load()
	if !snap.ProfilesLoaded["ns-a"] {
		t.Fatal("ns-a 应保持已加载标记")
	}
	if _, ok := snap.Profiles["ns-a"]["app"]; ok {
		t.Fatal("全部 profile 非法时不应保留旧的 ns-a profile")
	}
	if got := snap.Profiles["ns-b"]["app"].Variants[0].Name; got != "b-variant" {
		t.Fatalf("ns-b profile 不应受影响: %s", got)
	}

	// 恢复合法配置后再验证 ConfigMap 不存在时按空配置处理。
	cmA.Data = map[string]string{"app": nsAProfile}
	if _, err := client.CoreV1().ConfigMaps("ns-a").Update(ctx, cmA, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("恢复配置 Refresh 失败: %v", err)
	}
	snap = store.Load()
	if got := snap.Profiles["ns-a"]["app"].Variants[0].Name; got != "a-variant" {
		t.Fatalf("ns-a 恢复合法配置后应重新加载: %s", got)
	}

	// ConfigMap 不存在（NotFound）：视为该命名空间没有 profile，不保留旧配置。
	if err := client.CoreV1().ConfigMaps("ns-a").Delete(ctx, "variant-profiles", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("第三次 Refresh 失败: %v", err)
	}
	snap = store.Load()
	if !snap.ProfilesLoaded["ns-a"] {
		t.Fatal("ns-a 应保持已加载标记")
	}
	if _, ok := snap.Profiles["ns-a"]["app"]; ok {
		t.Fatal("ConfigMap 不存在后不应保留旧的 ns-a profile")
	}

	// 重新创建 ConfigMap 以继续后续用例。
	if _, err := client.CoreV1().ConfigMaps("ns-a").Create(ctx, profilesConfigMap("ns-a", map[string]string{"app": nsAProfile}), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("重新创建 ConfigMap 后 Refresh 失败: %v", err)
	}
	snap = store.Load()
	if got := snap.Profiles["ns-a"]["app"].Variants[0].Name; got != "a-variant" {
		t.Fatalf("重新创建 ConfigMap 后应重新加载: %s", got)
	}

	// capabilities 整体解析失败：保留上一次有效配置，仍保持就绪。
	capCM, err := client.CoreV1().ConfigMaps("variant-controller").Get(ctx, "variant-capabilities", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	capCM.Data["capabilities.yaml"] = "not: [valid"
	if _, err := client.CoreV1().ConfigMaps("variant-controller").Update(ctx, capCM, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("第四次 Refresh 失败: %v", err)
	}
	snap = store.Load()
	if !snap.Ready || !snap.CapabilityValues["arm64"] {
		t.Fatalf("capabilities 解析失败后应保留上一次有效结果: ready=%v values=%v", snap.Ready, snap.CapabilityValues)
	}

	// 单个 capability 非法只影响该能力。
	capCM.Data["capabilities.yaml"] = `
arm64:
  anyOf: []
other:
  anyOf:
    - nodeLabel:
        kubernetes.io/arch: arm64
`
	if _, err := client.CoreV1().ConfigMaps("variant-controller").Update(ctx, capCM, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("第五次 Refresh 失败: %v", err)
	}
	snap = store.Load()
	if snap.CapabilityValues["arm64"] {
		t.Fatal("非法 capability 应视为 false")
	}
	if !snap.CapabilityValues["other"] {
		t.Fatal("其他 capability 不应受影响")
	}

	// 移除 ns-b 的启用标签后，不再处理该命名空间。
	nsB, err := client.CoreV1().Namespaces().Get(ctx, "ns-b", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	nsB.Labels = map[string]string{}
	if _, err := client.CoreV1().Namespaces().Update(ctx, nsB, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("第六次 Refresh 失败: %v", err)
	}
	snap = store.Load()
	if _, ok := snap.EnabledNamespaces["ns-b"]; ok {
		t.Fatal("移除标签的命名空间不应继续在启用集合中")
	}
	if _, ok := snap.Profiles["ns-b"]; ok {
		t.Fatal("禁用命名空间的 profile 缓存应被移除")
	}
	if got := snap.Profiles["ns-a"]["app"].Variants[0].Name; got != "a-variant" {
		t.Fatalf("ns-a 不应受影响: %s", got)
	}
}

func TestRefresherReadyWithoutAnyProfiles(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "plain"}},
		capabilitiesConfigMap(testCapabilitiesYAML),
		readyNode("node1", map[string]string{"kubernetes.io/arch": "arm64"}),
	)
	refresher, store := newTestRefresher(client)
	if err := refresher.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	snap := store.Load()
	if !snap.Ready || !snap.CapabilitiesLoaded {
		t.Fatal("只要 capabilities 与能力快照成功就应就绪，不依赖 profile ConfigMap")
	}
	if len(snap.Profiles) != 0 {
		t.Fatalf("不应有 profile: %v", snap.Profiles)
	}
}

func TestRefresherAPIErrorKeepsPreviousSnapshot(t *testing.T) {
	client := fake.NewSimpleClientset(
		capabilitiesConfigMap(testCapabilitiesYAML),
		readyNode("node1", map[string]string{"kubernetes.io/arch": "arm64"}),
	)
	refresher, store := newTestRefresher(client)
	if err := refresher.Refresh(context.Background()); err != nil {
		t.Fatalf("首次 Refresh 失败: %v", err)
	}
	before := store.Load()
	if !before.Ready {
		t.Fatal("首次刷新后应就绪")
	}

	client.PrependReactor("list", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, io.ErrUnexpectedEOF
	})
	if err := refresher.Refresh(context.Background()); err == nil {
		t.Fatal("Node 列表失败时应返回错误")
	}
	after := store.Load()
	if after != before {
		t.Fatal("刷新失败时应保留上一次快照")
	}
	if !after.Ready || !after.CapabilityValues["arm64"] {
		t.Fatal("保留的快照内容不应变化")
	}
}

func TestRefresherEnabledNamespaceWithoutConfigMap(t *testing.T) {
	client := fake.NewSimpleClientset(
		enabledNamespace("ns-empty"),
		capabilitiesConfigMap(testCapabilitiesYAML),
		readyNode("node1", map[string]string{"kubernetes.io/arch": "arm64"}),
	)
	refresher, store := newTestRefresher(client)
	if err := refresher.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	snap := store.Load()
	if snap.ProfilesLoaded["ns-empty"] {
		t.Fatal("从未成功加载过 profile 的命名空间不应标记为已加载")
	}
	if len(snap.Profiles["ns-empty"]) != 0 {
		t.Fatalf("不应有 profile: %v", snap.Profiles["ns-empty"])
	}
}

func TestRefresherProfileTransientErrorRetainsPrevious(t *testing.T) {
	client := fake.NewSimpleClientset(
		enabledNamespace("ns-a"),
		capabilitiesConfigMap(testCapabilitiesYAML),
		profilesConfigMap("ns-a", map[string]string{"app": testProfilesYAML}),
		readyNode("node1", map[string]string{"kubernetes.io/arch": "arm64"}),
	)
	refresher, store := newTestRefresher(client)
	ctx := context.Background()
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("首次 Refresh 失败: %v", err)
	}
	client.PrependReactor("get", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		get := action.(k8stesting.GetAction)
		if get.GetNamespace() == "ns-a" && get.GetName() == "variant-profiles" {
			return true, nil, io.ErrUnexpectedEOF
		}
		return false, nil, nil
	})
	if err := refresher.Refresh(ctx); err != nil {
		t.Fatalf("第二次 Refresh 失败: %v", err)
	}
	snap := store.Load()
	if !snap.ProfilesLoaded["ns-a"] {
		t.Fatal("读取失败后 ns-a 应保持已加载标记")
	}
	if snap.Profiles["ns-a"]["app"] == nil {
		t.Fatal("瞬时读取失败应保留上一次有效 profile")
	}
}

func makeOwner(uid string) []metav1.OwnerReference {
	controller := true
	return []metav1.OwnerReference{{
		APIVersion: "apps/v1",
		Kind:       "ReplicaSet",
		Name:       "app-rs",
		UID:        types.UID(uid),
		Controller: &controller,
	}}
}

func makePod(ns, name, image string, annotations map[string]string, owners []metav1.OwnerReference) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       ns,
			Annotations:     annotations,
			OwnerReferences: owners,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: image}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

const reconcilerProfileYAML = `
variants:
  - name: cuda
    requires: [nvidia]
    containers:
      main:
        imageSuffix: "-cuda"
        limits:
          nvidia.com/gpu: "1"
  - name: cpu
    requires: []
`

func newReconcilerSnapshot(t *testing.T, caps map[string]bool, profileYAML string, enabled map[string]struct{}) (*state.Store, *config.Profile) {
	t.Helper()
	capsConfig := config.Capabilities{}
	for name := range caps {
		capsConfig[name] = &config.Capability{}
	}
	profile, err := config.ParseProfile([]byte(profileYAML), capsConfig)
	if err != nil {
		t.Fatalf("解析测试 profile 失败: %v", err)
	}
	profiles := map[string]map[string]*config.Profile{}
	profilesLoaded := map[string]bool{}
	if enabled == nil {
		enabled = map[string]struct{}{"ns": {}}
	}
	for ns := range enabled {
		profiles[ns] = map[string]*config.Profile{"app": profile}
		profilesLoaded[ns] = true
	}
	store := state.NewStore()
	store.Store(&state.Snapshot{
		CapabilitiesLoaded: true,
		CapabilityValues:   caps,
		Ready:              true,
		EnabledNamespaces:  enabled,
		Profiles:           profiles,
		ProfilesLoaded:     profilesLoaded,
	})
	return store, profile
}

func podDeleted(t *testing.T, client *fake.Clientset, ns, name string) bool {
	t.Helper()
	_, err := client.CoreV1().Pods(ns).Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		t.Fatalf("查询 Pod 失败: %v", err)
	}
	return false
}

func TestReconcilerStaleDecision(t *testing.T) {
	caps := map[string]bool{"nvidia": true}
	store, profile := newReconcilerSnapshot(t, caps, reconcilerProfileYAML, nil)
	cudaHash := profile.Variants[0].Hash()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	deletingTime := metav1.NewTime(now)

	annotations := func(extra map[string]string) map[string]string {
		m := map[string]string{config.ProfileAnnotationKey: "app"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	match := makePod("ns", "match", "repo:v1", annotations(map[string]string{
		config.AppliedVariantAnnotationKey: "cuda",
		config.AppliedHashAnnotationKey:    cudaHash,
	}), makeOwner("owner-match"))
	missing := makePod("ns", "missing", "repo:v1", annotations(nil), makeOwner("owner-missing"))
	variantMismatch := makePod("ns", "variant-mismatch", "repo:v1", annotations(map[string]string{
		config.AppliedVariantAnnotationKey: "cpu",
		config.AppliedHashAnnotationKey:    "somehash",
	}), makeOwner("owner-variant-mismatch"))
	hashMismatch := makePod("ns", "hash-mismatch", "repo:v1", annotations(map[string]string{
		config.AppliedVariantAnnotationKey: "cuda",
		config.AppliedHashAnnotationKey:    "oldhash",
	}), makeOwner("owner-hash-mismatch"))
	noOwner := makePod("ns", "no-owner", "repo:v1", annotations(nil), nil)
	succeeded := makePod("ns", "succeeded", "repo:v1", annotations(nil), makeOwner("owner-succeeded"))
	succeeded.Status.Phase = corev1.PodSucceeded
	failed := makePod("ns", "failed", "repo:v1", annotations(nil), makeOwner("owner-failed"))
	failed.Status.Phase = corev1.PodFailed
	deleting := makePod("ns", "deleting", "repo:v1", annotations(nil), makeOwner("owner-deleting"))
	deleting.DeletionTimestamp = &deletingTime
	deleting.Finalizers = []string{"test/finalizer"}
	noProfileAnn := makePod("ns", "no-profile-ann", "repo:v1", map[string]string{"other": "x"}, makeOwner("owner-no-profile-ann"))
	unknownProfile := makePod("ns", "unknown-profile", "repo:v1", map[string]string{config.ProfileAnnotationKey: "missing"}, makeOwner("owner-unknown-profile"))
	disabledNS := makePod("disabled", "disabled-pod", "repo:v1", annotations(nil), makeOwner("owner-disabled"))

	client := fake.NewSimpleClientset(
		match, missing, variantMismatch, hashMismatch, noOwner, succeeded, failed, deleting, noProfileAnn, unknownProfile, disabledNS,
	)
	reconciler := NewReconciler(client, store, ReconcilerOptions{
		MaxDeletionsPerRound:   10,
		BaselineDeleteCooldown: 5 * time.Minute,
	}, discardLogger())
	reconciler.now = func() time.Time { return now }

	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce 失败: %v", err)
	}

	if podDeleted(t, client, "ns", "match") {
		t.Fatal("注解一致的 Pod 不应被删除")
	}
	if !podDeleted(t, client, "ns", "missing") {
		t.Fatal("缺失注解且可应用的基线 Pod 应被删除")
	}
	if !podDeleted(t, client, "ns", "variant-mismatch") {
		t.Fatal("变体不匹配的 Pod 应被删除")
	}
	if !podDeleted(t, client, "ns", "hash-mismatch") {
		t.Fatal("hash 不匹配的 Pod 应被删除")
	}
	for _, name := range []string{"no-owner", "succeeded", "failed", "deleting", "no-profile-ann", "unknown-profile"} {
		if podDeleted(t, client, "ns", name) {
			t.Fatalf("Pod %s 应被跳过，不应删除", name)
		}
	}
	if podDeleted(t, client, "disabled", "disabled-pod") {
		t.Fatal("未启用命名空间的 Pod 不应被处理")
	}
}

func TestReconcilerNoMatchAndInapplicableBaseline(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("无匹配变体跳过", func(t *testing.T) {
		noMatchProfile := `
variants:
  - name: cuda
    requires: [nvidia]
`
		store, _ := newReconcilerSnapshot(t, map[string]bool{"nvidia": false}, noMatchProfile, nil)
		pod := makePod("ns", "p", "repo:v1", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-1"))
		client := fake.NewSimpleClientset(pod)
		reconciler := NewReconciler(client, store, ReconcilerOptions{MaxDeletionsPerRound: 10, BaselineDeleteCooldown: 5 * time.Minute}, discardLogger())
		reconciler.now = func() time.Time { return now }
		if err := reconciler.ReconcileOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if podDeleted(t, client, "ns", "p") {
			t.Fatal("没有匹配变体时不应删除 Pod")
		}
	})

	t.Run("基线 Pod 不可应用跳过", func(t *testing.T) {
		suffixProfile := `
variants:
  - name: cuda
    requires: []
    containers:
      main:
        imageSuffix: "-cuda"
`
		store, _ := newReconcilerSnapshot(t, map[string]bool{}, suffixProfile, nil)
		pod := makePod("ns", "p", "repo@sha256:abcdef", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-1"))
		client := fake.NewSimpleClientset(pod)
		reconciler := NewReconciler(client, store, ReconcilerOptions{MaxDeletionsPerRound: 10, BaselineDeleteCooldown: 5 * time.Minute}, discardLogger())
		reconciler.now = func() time.Time { return now }
		if err := reconciler.ReconcileOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if podDeleted(t, client, "ns", "p") {
			t.Fatal("imageSuffix 无法应用到基线镜像时不应删除 Pod")
		}
	})
}

func TestReconcilerDirectDeleteWhenAppliedPodHasDigestImage(t *testing.T) {
	profileYAML := `
variants:
  - name: cuda
    requires: []
    containers:
      main:
        imageSuffix: "-cuda"
`
	store, _ := newReconcilerSnapshot(t, map[string]bool{}, profileYAML, nil)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Pod 已被旧变体改成 digest 镜像，但 applied-variant 存在：应直接删除，不检查新变体能否应用到当前镜像。
	appliedPod := makePod("ns", "applied", "repo@sha256:abcdef", map[string]string{
		config.ProfileAnnotationKey:        "app",
		config.AppliedVariantAnnotationKey: "old",
		config.AppliedHashAnnotationKey:    "old-hash",
	}, makeOwner("owner-1"))
	client := fake.NewSimpleClientset(appliedPod)
	reconciler := NewReconciler(client, store, ReconcilerOptions{MaxDeletionsPerRound: 10, BaselineDeleteCooldown: 5 * time.Minute}, discardLogger())
	reconciler.now = func() time.Time { return now }
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !podDeleted(t, client, "ns", "applied") {
		t.Fatal("已有 applied-variant 的过期 Pod 应直接删除")
	}

	// 重建后的无注解基线 Pod 同样不可应用，应跳过且不能触发死循环。
	baselinePod := makePod("ns", "baseline", "repo@sha256:abcdef", map[string]string{
		config.ProfileAnnotationKey: "app",
	}, makeOwner("owner-1"))
	if _, err := client.CoreV1().Pods("ns").Create(context.Background(), baselinePod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconciler.now = func() time.Time { return now.Add(time.Second) }
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if podDeleted(t, client, "ns", "baseline") {
		t.Fatal("不可应用的基线 Pod 应跳过，避免死循环")
	}
}

func TestReconcilerMaxDeletionsPerRound(t *testing.T) {
	store, _ := newReconcilerSnapshot(t, map[string]bool{"nvidia": true}, reconcilerProfileYAML, nil)
	client := fake.NewSimpleClientset(
		makePod("ns", "a", "repo:v1", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-a")),
		makePod("ns", "b", "repo:v1", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-b")),
		makePod("ns", "c", "repo:v1", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-c")),
	)
	reconciler := NewReconciler(client, store, ReconcilerOptions{MaxDeletionsPerRound: 1, BaselineDeleteCooldown: 5 * time.Minute}, discardLogger())
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	deleted := 0
	for _, name := range []string{"a", "b", "c"} {
		if podDeleted(t, client, "ns", name) {
			deleted++
		}
	}
	if deleted != 1 {
		t.Fatalf("单轮最多删除 1 个 Pod，实际删除 %d 个", deleted)
	}
}

func TestReconcilerFailedDeleteDoesNotConsumeLimit(t *testing.T) {
	store, _ := newReconcilerSnapshot(t, map[string]bool{"nvidia": true}, reconcilerProfileYAML, nil)

	cases := []struct {
		name  string
		error error
	}{
		{name: "删除失败", error: apierrors.NewInternalError(io.ErrUnexpectedEOF)},
		{name: "Pod 不存在", error: apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "a")},
		{name: "同名 Pod 已被替换", error: apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, "a", io.ErrUnexpectedEOF)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(
				makePod("ns", "a", "repo:v1", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-a")),
				makePod("ns", "b", "repo:v1", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-b")),
				makePod("ns", "c", "repo:v1", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-c")),
			)
			client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				deleteAction := action.(k8stesting.DeleteAction)
				if deleteAction.GetName() == "a" {
					return true, nil, tc.error
				}
				return false, nil, nil
			})

			reconciler := NewReconciler(client, store, ReconcilerOptions{MaxDeletionsPerRound: 1, BaselineDeleteCooldown: 5 * time.Minute}, discardLogger())
			if err := reconciler.ReconcileOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			// a 的删除未成功不应计入上限，b 应在本轮被成功删除，c 受上限限制保留。
			if podDeleted(t, client, "ns", "a") {
				t.Fatal("a 的删除请求被模拟失败，不应从 fake client 中删除")
			}
			if !podDeleted(t, client, "ns", "b") {
				t.Fatal("删除失败不应消耗单轮删除上限，b 应被删除")
			}
			if podDeleted(t, client, "ns", "c") {
				t.Fatal("达到单轮删除上限后 c 应保留")
			}
		})
	}
}

func TestReconcilerDeleteUsesUIDPreconditionAndSkipsConflict(t *testing.T) {
	store, _ := newReconcilerSnapshot(t, map[string]bool{"nvidia": true}, reconcilerProfileYAML, nil)
	pod := makePod("ns", "p", "repo:v1", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-1"))
	pod.UID = types.UID("uid-old")
	client := fake.NewSimpleClientset(pod)
	var got metav1.DeleteOptions
	client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		got = action.(k8stesting.DeleteAction).GetDeleteOptions()
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, "p", io.ErrUnexpectedEOF)
	})
	reconciler := NewReconciler(client, store, ReconcilerOptions{MaxDeletionsPerRound: 10, BaselineDeleteCooldown: 5 * time.Minute}, discardLogger())
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce 失败: %v", err)
	}
	if got.Preconditions == nil || got.Preconditions.UID == nil || *got.Preconditions.UID != types.UID("uid-old") {
		t.Fatalf("删除请求应带 Pod UID 前置条件，得到 %+v", got.Preconditions)
	}
	if podDeleted(t, client, "ns", "p") {
		t.Fatal("删除冲突时不应删除 Pod")
	}
}

func TestReconcilerEmptyAppliedVariantTreatedAsBaseline(t *testing.T) {
	profileYAML := `
variants:
  - name: cuda
    requires: []
    containers:
      main:
        imageSuffix: "-cuda"
`
	store, _ := newReconcilerSnapshot(t, map[string]bool{}, profileYAML, nil)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pod := makePod("ns", "empty-applied", "repo@sha256:abcdef", map[string]string{
		config.ProfileAnnotationKey:        "app",
		config.AppliedVariantAnnotationKey: "",
		config.AppliedHashAnnotationKey:    "old-hash",
	}, makeOwner("owner-1"))
	client := fake.NewSimpleClientset(pod)
	reconciler := NewReconciler(client, store, ReconcilerOptions{MaxDeletionsPerRound: 10, BaselineDeleteCooldown: 5 * time.Minute}, discardLogger())
	reconciler.now = func() time.Time { return now }
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if podDeleted(t, client, "ns", "empty-applied") {
		t.Fatal("空 variant-applied 应视为基线 Pod，不可应用时不应删除")
	}
}

func TestReconcilerBaselineCooldown(t *testing.T) {
	store, _ := newReconcilerSnapshot(t, map[string]bool{"nvidia": true}, reconcilerProfileYAML, nil)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	pod1 := makePod("ns", "p1", "repo:v1", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-1"))
	client := fake.NewSimpleClientset(pod1)
	reconciler := NewReconciler(client, store, ReconcilerOptions{MaxDeletionsPerRound: 10, BaselineDeleteCooldown: 5 * time.Minute}, discardLogger())
	reconciler.now = func() time.Time { return now }
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !podDeleted(t, client, "ns", "p1") {
		t.Fatal("第一轮应删除适用变体的基线 Pod")
	}

	// 同一 owner 重建出的无注解 Pod 仍在冷却期内，应跳过。
	pod2 := makePod("ns", "p2", "repo:v1", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-1"))
	if _, err := client.CoreV1().Pods("ns").Create(context.Background(), pod2, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconciler.now = func() time.Time { return now.Add(time.Minute) }
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if podDeleted(t, client, "ns", "p2") {
		t.Fatal("冷却期内应跳过同一 owner 的无注解基线 Pod")
	}

	// 冷却期结束后允许再次尝试删除。
	reconciler.now = func() time.Time { return now.Add(6 * time.Minute) }
	if err := reconciler.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !podDeleted(t, client, "ns", "p2") {
		t.Fatal("冷却期结束后应再次删除基线 Pod")
	}
}

func TestReconcilerSkipsWhenNotReadyOrProfilesUnloaded(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pod := makePod("ns", "p", "repo:v1", map[string]string{config.ProfileAnnotationKey: "app"}, makeOwner("owner-1"))

	t.Run("未就绪", func(t *testing.T) {
		store, _ := newReconcilerSnapshot(t, map[string]bool{"nvidia": true}, reconcilerProfileYAML, nil)
		store.Store(&state.Snapshot{
			CapabilitiesLoaded: false,
			Ready:              false,
		})
		client := fake.NewSimpleClientset(pod)
		reconciler := NewReconciler(client, store, ReconcilerOptions{MaxDeletionsPerRound: 10, BaselineDeleteCooldown: 5 * time.Minute}, discardLogger())
		reconciler.now = func() time.Time { return now }
		if err := reconciler.ReconcileOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if podDeleted(t, client, "ns", "p") {
			t.Fatal("未就绪时不应删除 Pod")
		}
	})

	t.Run("profile 未加载", func(t *testing.T) {
		store, _ := newReconcilerSnapshot(t, map[string]bool{"nvidia": true}, reconcilerProfileYAML, nil)
		snap := *store.Load()
		snap.ProfilesLoaded = map[string]bool{}
		store.Store(&snap)
		client := fake.NewSimpleClientset(pod)
		reconciler := NewReconciler(client, store, ReconcilerOptions{MaxDeletionsPerRound: 10, BaselineDeleteCooldown: 5 * time.Minute}, discardLogger())
		reconciler.now = func() time.Time { return now }
		if err := reconciler.ReconcileOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if podDeleted(t, client, "ns", "p") {
			t.Fatal("命名空间 profile 未加载时不应删除 Pod")
		}
	})
}
