# 企业版配置与 CRD 对照

基准为 [Solo Helm](https://docs.solo.io/agentgateway/kubernetes/latest/reference/helm/agentgateway/) v2026.12.2、[CRD Chart](https://docs.solo.io/agentgateway/kubernetes/latest/reference/helm/agentgateway-crds/) 和 [Standalone schema](https://docs.solo.io/agentgateway/standalone/latest/reference/configuration/config.json)。使用 Python 3、PyYAML 6（含 libyaml）、Helm 3.18.6 和项目 Go 工具链。从仓库根目录执行以下命令。

```bash
export AGW_CONTRACTS="$(mktemp -d)/reference"
export KUBEBUILDER_ASSETS="$(setup-envtest use -p path 1.37.x)"
python3 deploy/enterprise/contracts/verify.py "$AGW_CONTRACTS" --cache "$HOME/.cache/agw-contracts"
python3 -m unittest discover -s deploy/enterprise/contracts
go test -v -count=1 ./deploy/enterprise/contracts
```

如已有 envtest 的 kube-apiserver 和 etcd，可直接使用其目录作为 KUBEBUILDER_ASSETS。测试强制使用新建的临时集群。脚本首次拉取 3 个官方包和 config.json，后续可离线复用缓存。包、schema、渲染结果或四种完整 CRD spec 的摘要发生变化都会失败。latest 变更时请用已核验的缓存复现，并单独评审升级。使用新的输出目录，保留先前的基准。

- 原始 values.yaml 按 Chart 路径保存，包含 UI 子 Chart。仅渲染测试文件里的占位值，无真实凭据。主 Chart 两种场景都引用外部授权 Secret，未启动商业版或安装控制器。
- kubernetes 和 standalone 保存默认清单。kubernetes-oidc 使用[双客户端](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/identity-providers/generic-oidc/)及 [Postgres 预算配置](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/setup/)并开启成本管理。standalone-oidc 挂载[独立 UI 配置](https://docs.solo.io/agentgateway/standalone/latest/documentation/setup/ui/secure-ui/)。JSON 保留挂载、环境变量和配置内容，Secret 的 data、stringData 仅保留键。禁止将生产输入放进样例。
- samples 来自 [RBACPolicy](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/about/)、[RoleBinding](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/security/authorization/role-based/about/)、[Budget](https://docs.solo.io/agentgateway/kubernetes/latest/documentation/llm/cost-controls/budget-limits/) 和上述预算安装教程。Go 测试在 envtest 中只安装这四类 CRD，使用严格 server-side apply dry-run 验收正反例。

默认运行只验证上游基线。对照本地候选时，在生成新目录的命令后追加以下参数，首个差异路径会显示在错误消息中。

- `--compare candidate-crds.yaml` 输入渲染出的多文档 CRD 文件。四种资源必须齐全且唯一，旧的 enterprise.agentgateway.dev 组会失败。
- `--render kubernetes-oidc candidate.yaml` 输入等价的完整 Helm 清单。使用相同 release enterprise-agentgateway、Namespace agentgateway-system 与样例覆盖，顺序也参与对照。Secret 值不参与比较。

验证器不写入现有集群，不会迁移或接管已安装的资源。删除本次创建的本地基准目录即可清理。
