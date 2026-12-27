# CPA 安装与维护

本文说明怎样把 CPA（CLIProxyAPI，v8.1.38）作为内部模型网关部署到 Kubernetes，以及日常维护。插件见后续文档，本文部署的是原版 CPA。

环境相关的值用占位符表示：

| 占位符 | 含义 |
| --- | --- |
| `<OPS_NODE>` | 能执行 `kubectl`、`helm` 的集群节点，本仓库的工作副本在 `/root/<WORKDIR>` |
| `<NODE_IP>` | 任一集群节点的内网 IP |
| `<FILE>`、`<NAME>` | 已保存上游地址或 Key 的私有文件，以及其中的变量名。支持 `KEY="值"` 和 TOML |

## 1. 部署后的样子

| 访问者 | 地址 | 说明 |
| --- | --- | --- |
| 集群内应用 | `http://cpa.cpa.svc.cluster.local:8317/v1` | 直接访问 Service |
| 集群外的内网主机 | `https://cpa.imlab.internal:31443/v1` | 经 ingress-nginx 的 NodePort，自签证书 |
| 管理员 | `kubectl port-forward` | 管理接口只接受本机连接 |

这是两个不同的入口，名字也分开：集群内用 Service 名；集群外的主机到不了 Service，用 Ingress 的内网主机名 `CPA_HOST`，在 `/etc/hosts` 中指向 `<NODE_IP>`。

**`CPA_HOST` 不能放在被公网通配转发的域名下**，否则 Ingress 一建立就能从公网访问。

安全边界：

- 没有客户端 Key 返回 401。
- Ingress 只放行 `/v1/models`、`/v1/chat/completions`、`/v1/responses`、`/v1/messages`，其他路径返回 404。
- 管理接口从集群内其他 Pod 访问返回 403，密钥正确也一样。
- 容器以 UID 10001 运行，根文件系统只读，不挂载 ServiceAccount 令牌。

## 2. 安装

在 `<OPS_NODE>` 上执行：

```bash
git clone https://github.com/highopes/cpa-sao.git /root/<WORKDIR> && chmod 700 /root/<WORKDIR>
cd /root/<WORKDIR>
bash deploy/scripts/00-init-config.sh \
  --import CPA_UPSTREAM_BAILIAN_BASE_URL <FILE> <NAME> \
  --import CPA_UPSTREAM_BAILIAN_API_KEY <FILE> <NAME> \
  --import CPA_UPSTREAM_OPENAI_API_KEY <FILE> <NAME>
bash deploy/scripts/10-prepare-namespace.sh
bash deploy/scripts/20-deploy.sh
bash deploy/scripts/40-verify.sh --compare-direct
```

| 脚本 | 做什么 |
| --- | --- |
| `00-init-config.sh` | 生成私有配置 `cpa.conf`：写入集群 UID，生成客户端 Key 和管理密钥，用 `--import` 从其他私有文件导入上游地址和 Key。已有的值保留，屏幕上只显示变量名 |
| `10-prepare-namespace.sh` | 创建命名空间、自签证书（3 年）和 CPA 配置 Secret。可重复执行 |
| `20-deploy.sh` | 安装或升级 Helm release |
| `40-verify.sh` | 检查认证、模型列表、流式和非流式对话、工具调用、管理接口。`--compare-direct` 再把同样的请求直接发给上游，对比输入 token、思考、工具调用和结束原因。会调用模型 |

到这一步是不带插件的 CPA。要接入 Splunk AO，再按 [ao-setup.md](ao-setup.md) 准备 Key 和 Agent Stream，然后运行 `30-switch-ao.sh`，见 [plugin-guide.md](plugin-guide.md) 第 3 节。

最后一行应为 `ALL PASS`。日志在 `.work/logs/`，不进 Git。

脚本会核对集群 UID，连错集群时不做任何修改就退出。

### 从公网确认访问不到

在公网上的机器执行，`<PUBLIC_HOST>` 是任一由公网入口转发到本集群的主机名：

```bash
curl -sk -H 'Host: cpa.imlab.internal' https://<PUBLIC_HOST>/v1/models/public-check
kubectl -n cpa logs deploy/cpa -c cpa --since=5m | grep public-check     # 在 <OPS_NODE> 上，应无输出
```

不要只看状态码，公网入口上的其他站点也可能返回 401 或 404。以 CPA 日志中没有这个请求为准。

## 3. 配置

所有设置都在 `cpa.conf`，各项含义见 [`cpa.conf.example`](../cpa.conf.example)。默认配置了两个模型提供商，每个应用用不同的一个：

| 应用 | 提供商 | 模型 |
| --- | --- | --- |
| multi-agent-bank | OpenAI | `gpt-6-luna` |
| CodeBuddy | 百炼 | `qwen3.7-flash` |

`qwen3.7-flash` 也是 multi-agent-bank 恢复直连时使用的模型。

修改后执行：

```bash
bash deploy/scripts/10-prepare-namespace.sh && bash deploy/scripts/20-deploy.sh
```

配置有变化时 Pod 会自动替换，没有变化时不会重启。

由脚本固定写入、与 CPA 默认值不同的设置（在 `deploy/scripts/cpa_conf.py`）：

| 设置 | 值 | 原因 |
| --- | --- | --- |
| `routing.retry.request-retry` | 0（默认 3） | 客户端自己会重试，两边相乘会放大请求 |
| `routing.cooldown.disable-cooling` | true（默认 false） | 每个模型只有一个上游 Key。默认情况下，上游报一次 5xx，这个 Key 会停用约 1 分钟，所有请求都失败 |
| `server.shutdown-timeout` | 20 秒（默认 0） | 默认会立即切断正在处理的请求 |
| `server.commercial-mode` | true（默认 false） | 默认情况下，上游每次报错，CPA 都会把**完整请求（含提示词）写入日志文件**。打开后不再写 |
| `management.*` | 只存 bcrypt 哈希，`allow-remote: false`，关闭网页面板 | 管理接口会明文返回客户端 Key 和上游 Key |

**推理档位**（`CPA_REASONING`）：`gpt-6-luna` 在 Chat Completions 接口上，只有 `reasoning_effort` 为 `none` 时才能调用工具，而 OpenAI 的默认值是 `medium`。网关在客户端没有指定时补上 `none`，应用不用修改。要列出模型支持的全部档位，否则 CPA 会把客户端发来的 `none` 改成 `low`。

> **不要设置环境变量 `MANAGEMENT_PASSWORD`。** 它会让 `allow-remote: false` 失效，管理接口随之对整个集群开放。

CPA 运行时会改写自己的配置文件，所以 Pod 用的是一份副本。通过管理接口做的修改在重启后丢失，请始终修改 `cpa.conf`。

只运行 1 个副本，见 [Roadmap R11](../README.md#roadmap以后待解决)。

## 4. 增加应用和模型

- **应用**：在 `CPA_CLIENTS` 中加上名字，设置 `CPA_CLIENT_MODEL_…`，再运行 `00-init-config.sh`（不带参数），它只为缺少 Key 的应用生成新 Key。然后按第 3 节部署。每个应用用自己的 Key，不要共用。
- **模型**：在对应提供商的 `CPA_UPSTREAM_…_MODELS` 中加上模型名，然后按第 3 节部署。
- **提供商**：在 `CPA_UPSTREAMS` 中加上名字，并设置它的 `…_BASE_URL`、`…_API_KEY`、`…_MODELS`。必须兼容 OpenAI 的 Chat Completions 接口。

所有应用都能使用全部模型；按应用限制由插件负责。

客户端需要自己的 Key 时，用管道传递，不要显示在屏幕上。

## 5. 更换 Key

| 要换什么 | 步骤 |
| --- | --- |
| 上游 Key | 修改 `CPA_UPSTREAM_…_API_KEY`，按第 3 节部署 |
| 某个应用的 Key | 把它的 `CPA_CLIENT_KEY_…` 改回 `ReplaceMe`，运行 `00-init-config.sh`，按第 3 节部署，再更新该应用。中间这段时间该应用会收到 401 |
| 管理密钥 | 同上，变量为 `CPA_MANAGEMENT_KEY` |
| 自签证书 | `kubectl -n cpa delete secret cpa-tls`，运行 `10-prepare-namespace.sh`（修改 `CPA_HOST` 时会自动重签，不用先删除），再把新的 `.work/cpa-ca.crt` 发给集群外的客户端 |

## 6. 使用管理接口

```bash
kubectl -n cpa port-forward deploy/cpa 18317:8317 &
( . ./cpa.conf; printf 'header = "Authorization: Bearer %s"\n' "$CPA_MANAGEMENT_KEY" ) \
  | curl -s -K - http://127.0.0.1:18317/v0/management/plugins
```

不要把 `/v0/management/config` 的结果显示在有录像的终端上，它包含全部 Key。

连续 5 次密钥错误，来源地址会被封禁 30 分钟。

## 7. 升级与回退

升级 CPA：

1. 看新版本的发布说明，尤其是插件接口和配置项的变化。
2. 把 `CPA_IMAGE_REF` 改为新版本的 digest，不接受标签。
3. 运行 `20-deploy.sh` 和 `40-verify.sh --compare-direct`。

回退：

```bash
bash deploy/scripts/90-rollback.sh              # 上一个版本
bash deploy/scripts/90-rollback.sh <revision>   # 指定版本
```

回退只涉及镜像和 chart，`cpa.conf` 对应的 Secret 保持现状。要停用插件，用 `30-switch-ao.sh off`，不要用回退：回退到没有插件的版本后，配置里仍然声明了插件，两者不一致。

## 8. 卸载

> 会中断所有经过网关的应用。先让它们恢复直连上游。

```bash
helm -n cpa uninstall cpa
kubectl delete namespace cpa
```

## 9. 对外连接

除上游模型外，CPA 启动后还会定时查询 `registry.npmjs.org` 等地址，获取 Grok、Antigravity 客户端的版本号。这些功能没有使用，访问失败也不影响服务。模型目录使用内置版本（`--local-model`），不从外网下载。
