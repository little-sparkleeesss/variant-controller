// variant-controller 根据集群能力在 Pod 创建时选择并应用变体，并在能力或配置变化时重建 Pod。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/little-sparkleeesss/variant-controller/internal/reconcile"
	"github.com/little-sparkleeesss/variant-controller/internal/state"
	"github.com/little-sparkleeesss/variant-controller/internal/webhook"
)

type options struct {
	ListenAddr             string
	HealthAddr             string
	TLSCertFile            string
	TLSKeyFile             string
	CapabilitiesConfigMap  string
	CapabilitiesKey        string
	ProfilesConfigMap      string
	ResyncPeriod           time.Duration
	MaxDeletionsPerRound   int
	BaselineDeleteCooldown time.Duration
	LogLevel               string
	Kubeconfig             string
}

func main() {
	if err := run(os.Args[1:], os.LookupEnv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func run(args []string, lookupEnv func(string) (string, bool)) error {
	opts, err := parseOptions(args, lookupEnv)
	if err != nil {
		return err
	}
	level, err := parseLogLevel(opts.LogLevel)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	capNS, capName, err := parseConfigMapRef(opts.CapabilitiesConfigMap)
	if err != nil {
		return err
	}

	restConfig, err := buildRestConfig(opts.Kubeconfig)
	if err != nil {
		return fmt.Errorf("构建 Kubernetes client 配置失败: %w", err)
	}
	restConfig.QPS = 50
	restConfig.Burst = 100
	client, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("创建 Kubernetes client 失败: %w", err)
	}

	store := state.NewStore()
	refresher := reconcile.NewRefresher(client, store, reconcile.Options{
		CapabilitiesNamespace: capNS,
		CapabilitiesName:      capName,
		CapabilitiesKey:       opts.CapabilitiesKey,
		ProfilesConfigMapName: opts.ProfilesConfigMap,
	}, logger)
	reconciler := reconcile.NewReconciler(client, store, reconcile.ReconcilerOptions{
		MaxDeletionsPerRound:   opts.MaxDeletionsPerRound,
		BaselineDeleteCooldown: opts.BaselineDeleteCooldown,
	}, logger)

	webhookHandler := webhook.NewHandler(store, logger)
	certReloader := webhook.NewCertReloader(opts.TLSCertFile, opts.TLSKeyFile, logger)
	if err := certReloader.Validate(); err != nil {
		return err
	}
	webhookServer := webhook.NewWebhookServer(opts.ListenAddr, webhookHandler, certReloader)
	healthServer := webhook.NewHealthServer(opts.HealthAddr, webhook.NewHealthHandler(store, logger))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	logger.Info("variant-controller 启动",
		"listenAddr", opts.ListenAddr,
		"healthAddr", opts.HealthAddr,
		"resyncPeriod", opts.ResyncPeriod.String(),
		"capabilitiesConfigMap", opts.CapabilitiesConfigMap,
		"profilesConfigMap", opts.ProfilesConfigMap,
	)

	serverErrCh := make(chan error, 2)
	go func() {
		logger.Info("webhook HTTPS 服务启动", "addr", opts.ListenAddr)
		if err := webhookServer.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrCh <- fmt.Errorf("webhook HTTPS 服务异常: %w", err)
		}
	}()
	go func() {
		logger.Info("健康检查 HTTP 服务启动", "addr", opts.HealthAddr)
		if err := healthServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrCh <- fmt.Errorf("健康检查服务异常: %w", err)
		}
	}()

	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		reconcile.RunLoop(ctx, refresher, reconciler, opts.ResyncPeriod, logger)
	}()

	var exitErr error
	select {
	case <-ctx.Done():
		logger.Info("收到退出信号，开始优雅退出")
	case exitErr = <-serverErrCh:
		logger.Error("HTTP 服务异常退出，开始优雅退出", "error", exitErr)
		stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := webhookServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("关闭 webhook 服务失败", "error", err)
	}
	if err := healthServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("关闭健康检查服务失败", "error", err)
	}
	<-loopDone
	logger.Info("variant-controller 已退出")
	return exitErr
}

func parseOptions(args []string, lookupEnv func(string) (string, bool)) (options, error) {
	var opts options
	opts.ListenAddr = envString(lookupEnv, "VARIANT_CONTROLLER_LISTEN_ADDR", ":8443")
	opts.HealthAddr = envString(lookupEnv, "VARIANT_CONTROLLER_HEALTH_ADDR", ":8081")
	opts.TLSCertFile = envString(lookupEnv, "VARIANT_CONTROLLER_TLS_CERT_FILE", "/tls/tls.crt")
	opts.TLSKeyFile = envString(lookupEnv, "VARIANT_CONTROLLER_TLS_KEY_FILE", "/tls/tls.key")
	opts.CapabilitiesConfigMap = envString(lookupEnv, "VARIANT_CONTROLLER_CAPABILITIES_CONFIGMAP", "variant-controller/variant-capabilities")
	opts.CapabilitiesKey = envString(lookupEnv, "VARIANT_CONTROLLER_CAPABILITIES_KEY", "capabilities.yaml")
	opts.ProfilesConfigMap = envString(lookupEnv, "VARIANT_CONTROLLER_PROFILES_CONFIGMAP", "variant-profiles")
	opts.ResyncPeriod = 15 * time.Second
	opts.MaxDeletionsPerRound = 10
	opts.BaselineDeleteCooldown = 5 * time.Minute
	// 环境变量解析失败时先记录，待 flag 解析后仅在对应 flag 未显式指定时报错（flag 优先，且不阻断 --help）。
	envErrs := map[string]error{}
	if d, err := envDuration(lookupEnv, "VARIANT_CONTROLLER_RESYNC_PERIOD", opts.ResyncPeriod); err != nil {
		envErrs["resync-period"] = err
	} else {
		opts.ResyncPeriod = d
	}
	if n, err := envInt(lookupEnv, "VARIANT_CONTROLLER_MAX_DELETIONS_PER_ROUND", opts.MaxDeletionsPerRound); err != nil {
		envErrs["max-deletions-per-round"] = err
	} else {
		opts.MaxDeletionsPerRound = n
	}
	if d, err := envDuration(lookupEnv, "VARIANT_CONTROLLER_BASELINE_DELETE_COOLDOWN", opts.BaselineDeleteCooldown); err != nil {
		envErrs["baseline-delete-cooldown"] = err
	} else {
		opts.BaselineDeleteCooldown = d
	}
	opts.LogLevel = envString(lookupEnv, "VARIANT_CONTROLLER_LOG_LEVEL", "info")
	opts.Kubeconfig = envString(lookupEnv, "VARIANT_CONTROLLER_KUBECONFIG", "")

	fs := flag.NewFlagSet("variant-controller", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&opts.ListenAddr, "listen-addr", opts.ListenAddr, "webhook HTTPS 监听地址")
	fs.StringVar(&opts.HealthAddr, "health-addr", opts.HealthAddr, "健康检查 HTTP 监听地址")
	fs.StringVar(&opts.TLSCertFile, "tls-cert-file", opts.TLSCertFile, "服务端证书路径")
	fs.StringVar(&opts.TLSKeyFile, "tls-key-file", opts.TLSKeyFile, "服务端私钥路径")
	fs.StringVar(&opts.CapabilitiesConfigMap, "capabilities-configmap", opts.CapabilitiesConfigMap, "能力定义 ConfigMap，格式 <namespace>/<name>")
	fs.StringVar(&opts.CapabilitiesKey, "capabilities-key", opts.CapabilitiesKey, "能力定义 ConfigMap 内的 key")
	fs.StringVar(&opts.ProfilesConfigMap, "profiles-configmap", opts.ProfilesConfigMap, "各启用命名空间内的 profile ConfigMap 名称")
	fs.DurationVar(&opts.ResyncPeriod, "resync-period", opts.ResyncPeriod, "能力/配置/Pod 检查周期")
	fs.IntVar(&opts.MaxDeletionsPerRound, "max-deletions-per-round", opts.MaxDeletionsPerRound, "reconciler 单轮最多删除的 Pod 数")
	fs.DurationVar(&opts.BaselineDeleteCooldown, "baseline-delete-cooldown", opts.BaselineDeleteCooldown, "同一 owner 无注解基线 Pod 重复删除的冷却时间")
	fs.StringVar(&opts.LogLevel, "log-level", opts.LogLevel, "日志级别：debug/info/warn/error")
	fs.StringVar(&opts.Kubeconfig, "kubeconfig", opts.Kubeconfig, "可选 kubeconfig 路径；为空时使用 in-cluster 配置")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}

	setFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})
	for _, name := range []string{"resync-period", "max-deletions-per-round", "baseline-delete-cooldown"} {
		if err, ok := envErrs[name]; ok && !setFlags[name] {
			return options{}, err
		}
	}

	if opts.ListenAddr == "" {
		return options{}, errors.New("--listen-addr 不能为空")
	}
	if opts.HealthAddr == "" {
		return options{}, errors.New("--health-addr 不能为空")
	}
	if opts.TLSCertFile == "" || opts.TLSKeyFile == "" {
		return options{}, errors.New("--tls-cert-file 和 --tls-key-file 不能为空")
	}
	if _, _, err := parseConfigMapRef(opts.CapabilitiesConfigMap); err != nil {
		return options{}, err
	}
	if opts.CapabilitiesKey == "" {
		return options{}, errors.New("--capabilities-key 不能为空")
	}
	if opts.ProfilesConfigMap == "" {
		return options{}, errors.New("--profiles-configmap 不能为空")
	}
	if opts.ResyncPeriod <= 0 {
		return options{}, errors.New("--resync-period 必须大于 0")
	}
	if opts.MaxDeletionsPerRound < 0 {
		return options{}, errors.New("--max-deletions-per-round 不能为负数")
	}
	if opts.BaselineDeleteCooldown < 0 {
		return options{}, errors.New("--baseline-delete-cooldown 不能为负数")
	}
	if _, err := parseLogLevel(opts.LogLevel); err != nil {
		return options{}, err
	}
	return opts, nil
}

func envString(lookup func(string) (string, bool), key, def string) string {
	if v, ok := lookup(key); ok && v != "" {
		return v
	}
	return def
}

func envDuration(lookup func(string) (string, bool), key string, def time.Duration) (time.Duration, error) {
	v, ok := lookup(key)
	if !ok || v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("环境变量 %s=%q 不是合法时长: %w", key, v, err)
	}
	return d, nil
}

func envInt(lookup func(string) (string, bool), key string, def int) (int, error) {
	v, ok := lookup(key)
	if !ok || v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("环境变量 %s=%q 不是合法整数: %w", key, v, err)
	}
	return n, nil
}

func parseLogLevel(s string) (slog.Level, error) {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("非法日志级别 %q，可选 debug/info/warn/error", s)
	}
}

func parseConfigMapRef(ref string) (string, string, error) {
	parts := strings.Split(ref, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("ConfigMap 引用 %q 非法，格式应为 <namespace>/<name>", ref)
	}
	return parts[0], parts[1], nil
}

func buildRestConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}
