package main

import (
	"errors"
	"flag"
	"testing"
	"time"
)

func envMap(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func TestParseOptionsDefaults(t *testing.T) {
	opts, err := parseOptions(nil, envMap(nil))
	if err != nil {
		t.Fatalf("默认参数解析失败: %v", err)
	}
	if opts.ListenAddr != ":8443" || opts.HealthAddr != ":8081" {
		t.Fatalf("默认监听地址错误: %+v", opts)
	}
	if opts.ResyncPeriod != 15*time.Second {
		t.Fatalf("默认 resync-period 错误: %s", opts.ResyncPeriod)
	}
	if opts.MaxDeletionsPerRound != 10 {
		t.Fatalf("默认 max-deletions-per-round 错误: %d", opts.MaxDeletionsPerRound)
	}
	if opts.BaselineDeleteCooldown != 5*time.Minute {
		t.Fatalf("默认 baseline-delete-cooldown 错误: %s", opts.BaselineDeleteCooldown)
	}
}

func TestParseOptionsEnvAndFlagPriority(t *testing.T) {
	env := envMap(map[string]string{
		"VARIANT_CONTROLLER_LISTEN_ADDR":              ":9443",
		"VARIANT_CONTROLLER_RESYNC_PERIOD":            "30s",
		"VARIANT_CONTROLLER_MAX_DELETIONS_PER_ROUND":  "3",
		"VARIANT_CONTROLLER_BASELINE_DELETE_COOLDOWN": "2m",
		"VARIANT_CONTROLLER_LOG_LEVEL":                "debug",
	})

	opts, err := parseOptions(nil, env)
	if err != nil {
		t.Fatalf("环境变量解析失败: %v", err)
	}
	if opts.ListenAddr != ":9443" || opts.ResyncPeriod != 30*time.Second || opts.MaxDeletionsPerRound != 3 || opts.BaselineDeleteCooldown != 2*time.Minute || opts.LogLevel != "debug" {
		t.Fatalf("环境变量未生效: %+v", opts)
	}

	// flag 优先于环境变量。
	opts, err = parseOptions([]string{"--listen-addr=:10443", "--resync-period=1m", "--max-deletions-per-round=7", "--log-level=warn"}, env)
	if err != nil {
		t.Fatalf("flag 解析失败: %v", err)
	}
	if opts.ListenAddr != ":10443" || opts.ResyncPeriod != time.Minute || opts.MaxDeletionsPerRound != 7 || opts.LogLevel != "warn" {
		t.Fatalf("flag 应覆盖环境变量: %+v", opts)
	}
}

func TestParseOptionsInvalidEnvOverriddenByFlag(t *testing.T) {
	env := envMap(map[string]string{
		"VARIANT_CONTROLLER_RESYNC_PERIOD":            "bad",
		"VARIANT_CONTROLLER_MAX_DELETIONS_PER_ROUND":  "bad",
		"VARIANT_CONTROLLER_BASELINE_DELETE_COOLDOWN": "bad",
	})
	opts, err := parseOptions([]string{
		"--resync-period=30s",
		"--max-deletions-per-round=5",
		"--baseline-delete-cooldown=1m",
	}, env)
	if err != nil {
		t.Fatalf("flag 显式覆盖非法环境变量时应成功: %v", err)
	}
	if opts.ResyncPeriod != 30*time.Second || opts.MaxDeletionsPerRound != 5 || opts.BaselineDeleteCooldown != time.Minute {
		t.Fatalf("flag 值未生效: %+v", opts)
	}

	if _, err := parseOptions([]string{"--resync-period=30s"}, envMap(map[string]string{
		"VARIANT_CONTROLLER_MAX_DELETIONS_PER_ROUND": "bad",
	})); err == nil {
		t.Fatal("未被 flag 覆盖的非法环境变量仍应报错")
	}
}

func TestParseOptionsHelpIgnoresInvalidEnv(t *testing.T) {
	_, err := parseOptions([]string{"--help"}, envMap(map[string]string{
		"VARIANT_CONTROLLER_RESYNC_PERIOD": "bad",
	}))
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("--help 应返回 flag.ErrHelp，得到 %v", err)
	}
}

func TestParseOptionsValidation(t *testing.T) {
	if _, err := parseOptions(nil, envMap(map[string]string{"VARIANT_CONTROLLER_RESYNC_PERIOD": "bad"})); err == nil {
		t.Fatal("非法时长环境变量应报错")
	}
	if _, err := parseOptions([]string{"--capabilities-configmap=invalid"}, envMap(nil)); err == nil {
		t.Fatal("非法 ConfigMap 引用应报错")
	}
	if _, err := parseOptions([]string{"--log-level=trace"}, envMap(nil)); err == nil {
		t.Fatal("非法日志级别应报错")
	}
	if _, err := parseOptions([]string{"--max-deletions-per-round=-1"}, envMap(nil)); err == nil {
		t.Fatal("负数删除上限应报错")
	}
	if _, err := parseOptions([]string{"--resync-period=0s"}, envMap(nil)); err == nil {
		t.Fatal("非正周期应报错")
	}
}
