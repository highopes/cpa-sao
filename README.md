# cpa-sao：AI 网关 CPA，以原生插件接入 Splunk AO

用 [CPA（CLIProxyAPI）](https://github.com/router-for-me/CLIProxyAPI)作为集群内的模型网关，并为它开发原生插件 `splunk-ao`，让经过网关的 AI 应用不改代码、不加 SDK，就能在 Splunk Agent Observability（AO）中：

- **被观测**：Session → Trace → Agent / 子 Agent → 模型调用 / 工具的完整层级；
- **被控制**：用 AO Agent Control 的 Controls 做访问控制和护栏。

## 架构

```mermaid
flowchart LR
  subgraph client["客户端主机（集群外）"]
    cb["CodeBuddy CLI"]
  end
  subgraph K8S["Kubernetes 集群"]
    bank["multi-agent-bank"]
    ing["ingress-nginx<br/>NodePort，仅内网主机名"]
    subgraph NS["命名空间 cpa"]
      cpa["CPA 官方镜像，1 副本<br/>+ splunk-ao 插件"]
    end
    subgraph AO["Splunk AO（只读使用）"]
      ingest["ingest-service"]
      ac["agent-control"]
    end
  end
  cb -->|"HTTPS + 客户端 Key"| ing --> cpa
  bank -->|"集群内 HTTP + 客户端 Key"| cpa
  bank -->|"直连"| pc["Pinecone"]
  cpa -->|"上游 Key"| ali["百炼<br/>qwen3.7-flash"]
  cpa -->|"上游 Key"| oai["OpenAI<br/>gpt-6-luna"]
  cpa -.->|"异步 OTLP/JSON"| ingest
  cpa -.->|"同步评估"| ac
```

- 两个应用使用不同的模型提供商：CodeBuddy 用百炼，multi-agent-bank 用 OpenAI。
- 上游模型的 Key 只保存在 CPA。每个应用有自己的客户端 Key，网关据此识别应用。
- 只在内网提供服务，不发布到公网。
- 官方镜像不改动。插件是一个 `.so` 文件，关掉它就回到原版 CPA。

## 当前状态

| 部分 | 状态 |
| --- | --- |
| CPA 部署（不带插件） | ✅ 已部署并验证 |
| multi-agent-bank 接入 | ✅ 已接入，使用 OpenAI `gpt-6-luna` |
| CodeBuddy 接入 | ✅ 已接入，使用百炼模型 |
| Splunk AO 项目与 span 结构 | ✅ 已建立，已用手工 trace 验证 |
| `splunk-ao` 插件：观测 | 未开始 |
| `splunk-ao` 插件：控制 | 未开始 |

## 文档

| 文档 | 内容 |
| --- | --- |
| [docs/install-cpa.md](docs/install-cpa.md) | CPA 的安装、配置、升级、回退、更换 Key、卸载 |
| [docs/integrate-multi-agent-bank.md](docs/integrate-multi-agent-bank.md) | multi-agent-bank 的接入、会话请求头、恢复直连 |
| [docs/integrate-codebuddy.md](docs/integrate-codebuddy.md) | CodeBuddy 的安装、配置、登录、外部连接、卸载 |
| [docs/ao-setup.md](docs/ao-setup.md) | Splunk AO 的项目、Agent Stream、API Key、评估器，以及写入前的检查 |

## Roadmap（以后待解决）

v1 有意不做的事都记在这里，其他文档只链接到本节。不承诺时间。

| # | 待解决 | v1 的情况 | 做之前要先具备 |
| --- | --- | --- | --- |
| R1 | 对 Codex 只补查模型回答 | DefenseClaw 不检查 Codex 的回答，网关补查不会重复。但 Codex 用 Responses 格式，v1 只记录基本信息，不能检查和暂扣它的回答 | R2；Codex 已接入 CPA（R4） |
| R2 | 完整支持 Responses 和 Anthropic 格式 | 只记录基本的 LLM span，没有工具配对、层级和内容拦截 | 两种格式的流式样本，以及对应的解析和暂扣 |
| R3 | 对 Codex 的工具结果在模型读到之前拦截 | DefenseClaw 只能在工具执行后告警。网关直接检查会与它经桥接做的评估重复 | R2；先在 AO 中解绑桥接消息步骤上的 Luna 控制 |
| R4 | 把真实的 Codex 接入 CPA | 只用模拟请求验证豁免，Codex 仍直连厂商 | 确定 Codex 用什么上游模型；抓包确认它实际发送的请求头 |
| R5 | 网关与 DefenseClaw 对账，发现端侧插桩被绕过或停用 | `usage_only` 能提供会话记录，没有自动比对；豁免是静态声明 | 确认两边的会话 ID 一致 |
| R6 | 真正的 steer | 按 deny 处理，只把引导内容放进回答 | 确定怎样把引导内容交还给模型，并避免循环 |
| R7 | 多个工具调用时，只拦下有问题的那个 | 任何一个被拒绝就整体替换 | 验证各客户端能否接受部分调用被移除 |
| R8 | 只对某个子 Agent 关闭观测 | 只能按应用设置，否则层级会断 | 设计被跳过的 Agent 在 trace 树中怎样占位 |
| R9 | 长任务边执行边显示 | 一轮结束后才整体发送 | 已验证乱序到达和重发都不会产生重复的 span；还要确认评估不会重复计算 |
| R10 | 识别到具体的人 | 只能识别到应用 | 按人发放 Key，或接入统一身份认证 |
| R11 | CPA 多副本与高可用 | 只有 1 个副本，重启会丢失未发送的一轮 | 把插件的会话状态移到共享存储 |
| R12 | 插件改用 CPA 的新版 ABI，并考虑提交到官方插件商店 | 使用 ABI 1，当前版本仍支持 | 关注 CPA 何时停止支持 ABI 1 |
| R13 | 为网关使用独立的 AO Key | 与 DefenseClaw 的 demo 共用一个组织级 Key，轮换时两边都要更新 | 新建组织级 Key |
