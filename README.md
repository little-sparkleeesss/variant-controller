# variant-controller

用 Go 编写的 Kubernetes 控制器：根据集群当前具备的能力（GPU/DRA、CPU 架构、节点池等），在 Pod 创建时通过 Mutating Admission Webhook 自动选择并应用工作负载变体（variant）；当集群能力或变体配置发生变化时，由 Reconciler 删除过期 Pod，触发所属控制器重建并应用新变体。

## 工作原理

- **Mutating Admission Webhook（`/mutate`，HTTPS 8443）**：只处理带 `variant-profile` 注解的 Pod CREATE。根据内存中的能力快照与命名空间内 `variant-profiles` 选择第一个 `requires` 全部满足的变体，修改容器镜像、环境变量、requests/limits、`nodeSelector`、`tolerations`，并写入 `variant-applied` / `variant-hash` 注解。任何内部错误均 fail-open，绝不拒绝 Pod 创建。
- **Reconciler（默认每 15 秒）**：周期刷新 capabilities、各启用命名空间的 profiles、Node、ResourceSlice、DeviceClass，随后比较启用命名空间中带 profile 注解的 Pod 的 `variant-applied` / `variant-hash` 注解与期望值，不一致时删除 Pod 触发重建。
- **配置驱动**：能力谓词定义集中在 `variant-controller/variant-capabilities` ConfigMap；变体定义就近放在各启用命名空间的 `variant-profiles` ConfigMap（`data` 的每个 key 是一个 profile 名）。

## 配置示例

能力定义（`deploy/configmap-capabilities.yaml`）：

```yaml
nvidia-gpu:
  anyOf:
    - dra:
        driver: gpu.nvidia.com
        extendedResource: nvidia.com/gpu
        deviceAttributes:
          type: gpu
    - nodeResource:
        name: nvidia.com/gpu
        min: "1"
intel-gpu:
  anyOf:
    - nodeResource:
        name: gpu.intel.com/i915
        min: "1"
arm64:
  anyOf:
    - nodeLabel:
        kubernetes.io/arch: arm64
```

应用命名空间中的 `variant-profiles`：

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: variant-profiles
  namespace: apps
data:
  ml: |
    variants:
      - name: cuda
        requires: [nvidia-gpu]
        containers:
          main:
            imageSuffix: "-cuda"
            limits: {nvidia.com/gpu: "1"}
      - name: openvino
        requires: [intel-gpu]
        containers:
          main:
            imageSuffix: "-openvino"
            limits: {gpu.intel.com/i915: "1"}
      - name: cpu
        requires: []
        containers: {}
```

业务侧只需：

1. 给命名空间加标签 `variant-enabled: "true"`。
2. 在命名空间内创建 `variant-profiles` ConfigMap。
3. 给相关 Pod 模板加注解 `variant-profile: <profile-name>`，并移除模板中写死的 GPU 资源与镜像后缀。

## 运行参数

所有参数同时支持命令行 flag 与环境变量，flag 优先。环境变量统一使用 `VARIANT_CONTROLLER_` 前缀（将 flag 名转为大写下划线，例如 `--listen-addr` 对应 `VARIANT_CONTROLLER_LISTEN_ADDR`）。

| Flag | 默认值 | 说明 |
|---|---|---|
| `--listen-addr` | `:8443` | webhook HTTPS 监听地址 |
| `--health-addr` | `:8081` | 健康检查 HTTP 监听地址（`/healthz`、`/readyz`） |
| `--tls-cert-file` | `/tls/tls.crt` | 服务端证书路径 |
| `--tls-key-file` | `/tls/tls.key` | 服务端私钥路径 |
| `--capabilities-configmap` | `variant-controller/variant-capabilities` | 能力定义 ConfigMap，格式 `<namespace>/<name>` |
| `--capabilities-key` | `capabilities.yaml` | 能力定义 ConfigMap 内的 key |
| `--profiles-configmap` | `variant-profiles` | 各启用命名空间内的 profile ConfigMap 名称 |
| `--resync-period` | `15s` | 配置/能力/Pod 检查周期 |
| `--max-deletions-per-round` | `10` | 单轮最多删除的 Pod 数 |
| `--baseline-delete-cooldown` | `5m` | 同一 owner 无注解基线 Pod 的删除冷却时间 |
| `--log-level` | `info` | 日志级别：`debug`、`info`、`warn`、`error` |
| `--kubeconfig` | 空 | 本地调试用；为空时使用 in-cluster 配置 |

日志使用 `log/slog` 以 JSON 结构化输出到 stdout。

## 构建与测试

```bash
go build ./...
go vet ./...
go test ./...
```

容器镜像使用多阶段构建，最终镜像基于 `gcr.io/distroless/static-debian12:nonroot` 并以非 root 运行：

```bash
docker build -t variant-controller:local .
```

GitHub Actions 工作流（`.github/workflows/build.yml`）仅支持手动触发（`workflow_dispatch`），在 Actions 页面选择运行即可使用 `GITHUB_TOKEN` 构建并推送 `ghcr.io/little-sparkleeesss/variant-controller`，tag 包括当前分支名、`:sha-<short>` 以及从 `v*` tag 触发时的版本 tag。

## 部署

`deploy/` 目录包含可被 kustomize/kubectl 直接渲染部署的完整清单：

- `namespace.yaml`：`variant-controller` 命名空间
- `rbac.yaml`：ServiceAccount、ClusterRole、ClusterRoleBinding
- `configmap-capabilities.yaml`：能力定义示例
- `certificate.yaml`：cert-manager 自签名 Issuer 与 Certificate
- `service.yaml`：Service（443 → 8443）
- `deployment.yaml`：单副本 Deployment，非 root、只读根文件系统、丢弃所有 capabilities
- `webhook.yaml`：MutatingWebhookConfiguration（`failurePolicy: Ignore`，cert-manager 注入 CA）
- `networkpolicy.yaml`：放行 webhook 8443 与健康检查 8081

渲染与部署：

```bash
kubectl kustomize deploy/
kubectl apply -k deploy/
```

部署前请确保集群已安装 cert-manager 并启用 DRA（`resource.k8s.io/v1`）。

## 排查方式

```bash
# 查看 Pod 实际应用的变体与配置哈希
kubectl get pod <pod> -n <namespace> -o jsonpath='{.metadata.annotations}'

# 查看控制器日志
kubectl logs -n variant-controller deploy/variant-controller
```

`/readyz` 只在 capabilities 配置成功加载且至少完成一次能力快照计算后返回 200，不依赖任何 profile ConfigMap。
