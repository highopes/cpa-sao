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
| `splunk-ao` 插件：观测 | ✅ 两个应用都已启用，与 AO SDK 的数据一致 |
| `splunk-ao` 插件：控制 | ✅ 已启用，四个检查点都实测能拦截 |

## 快速了解

| 想知道 | 看这里 |
| --- | --- |
| 插件怎样工作 | [plugin-guide.md 第 1 节](docs/plugin-guide.md#1-实现原理) |
| 与应用内 AO SDK 有什么差别 | [sdk-vs-gateway.md](docs/sdk-vs-gateway.md) |
| 怎样演示 | [demo-and-verification.md](docs/demo-and-verification.md) |

![AO 中 bank 的一轮对话](docs/images/bank-gateway.png)

## 文档

| 文档 | 内容 |
| --- | --- |
| [docs/install-cpa.md](docs/install-cpa.md) | CPA 的安装、配置、升级、回退、更换 Key、卸载 |
| [docs/integrate-multi-agent-bank.md](docs/integrate-multi-agent-bank.md) | multi-agent-bank 的接入、会话请求头、恢复直连 |
| [docs/integrate-codebuddy.md](docs/integrate-codebuddy.md) | CodeBuddy 的安装、配置、登录、外部连接、卸载 |
| [docs/ao-setup.md](docs/ao-setup.md) | Splunk AO 的项目、Agent Stream、API Key、评估器、Controls 的创建步骤和阈值 |
| [docs/plugin-guide.md](docs/plugin-guide.md) | 插件的原理、开关、检查点、隐私，以及按应用决定是否介入 |
| [docs/sdk-vs-gateway.md](docs/sdk-vs-gateway.md) | 应用内 AO SDK 与网关插件在 AO 上的差异，观测和控制分别对比 |
| [docs/demo-and-verification.md](docs/demo-and-verification.md) | 演示步骤、自动验证、验证结果、开销、已知局限 |
| [docs/troubleshooting.md](docs/troubleshooting.md) | 排错 |
| [docs/plugin-development.md](docs/plugin-development.md) | 插件的代码结构、必须守住的规则、测试、构建发布 |
| [docs/records/2026-12-27-deployment.md](docs/records/2026-12-27-deployment.md) | 执行记录、发现的问题、与最初设计的差异 |

## Roadmap（以后待解决）

v1 有意不做的事都记在这里，其他文档只链接到本节。不承诺时间。

| # | 待解决 | v1 的情况 | 做之前要先具备 |
| --- | --- | --- | --- |
| R1 | 对 Codex 只补查模型回答 | DefenseClaw 不检查 Codex 的回答，网关补查不会重复。但 Codex 用 Responses 格式，v1 只记录基本信息，不能检查和暂扣它的回答 | R2；Codex 已接入 CPA（R4） |
| R2 | 完整支持 Responses 和 Anthropic 格式，以及旧式 `function_call` | 只记录基本的 LLM span，做 `access` 检查，没有工具配对、层级和内容拦截 | 两种格式的流式样本，以及对应的解析和暂扣 |
| R3 | 对 Codex 的工具结果在模型读到之前拦截 | DefenseClaw 只能在工具执行后告警。网关直接检查会与它经桥接做的评估重复 | R2；先在 AO 中解绑桥接消息步骤上的 Luna 控制 |
| R4 | 把真实的 Codex 接入 CPA | 只用模拟请求验证豁免，Codex 仍直连厂商 | 确定 Codex 用什么上游模型；抓包确认它实际发送的请求头 |
| R5 | 网关与 DefenseClaw 对账，发现端侧插桩被绕过或停用 | `usage_only` 能提供会话记录，没有自动比对；豁免是静态声明 | 确认两边的会话 ID 一致 |
| R6 | 真正的 steer | 按 deny 处理，只把引导内容放进回答 | 确定怎样把引导内容交还给模型，并避免循环 |
| R7 | 多个工具调用时，只拦下有问题的那个 | 任何一个被拒绝就整体替换 | 验证各客户端能否接受部分调用被移除 |
| R8 | 只对某个子 Agent 关闭观测 | 只能按应用设置，否则层级会断 | 设计被跳过的 Agent 在 trace 树中怎样占位 |
| R9 | 长任务边执行边显示 | 一轮结束后才整体发送 | 已验证乱序到达和重发都不会产生重复的 span；还要确认评估不会重复计算 |
| R10 | 识别到具体的人 | 只能识别到应用 | 按人发放 Key，或接入统一身份认证 |
| R11 | CPA 多副本与高可用 | 只有 1 个副本。正常停止时会先把没发完的 trace 发出去，崩溃时会丢失 | 把插件的会话状态移到共享存储 |
| R12 | 插件改用 CPA 的新版 ABI，并考虑提交到官方插件商店 | 使用 ABI 1，当前版本仍支持 | 关注 CPA 何时停止支持 ABI 1 |
| R13 | 为网关使用独立的 AO Key | 与 DefenseClaw 的 demo 共用一个组织级 Key，轮换时两边都要更新 | 新建组织级 Key |
| R14 | 降低提示词注入对编程助手的误判 | 只能调阈值或改为只观察。正常的命令式要求与攻击的分数有重叠 | 收集真实流量样本，比较其他评估器或微调的 Luna 模型 |
| R15 | 检查流式的最终回答又不失去逐字显示 | 默认不检查；打开 `stream_output` 后整段暂扣 | 分段评估的方法，并确认 Luna 对片段的判断可靠 |
| R16 | 防止应用伪造身份请求头 | 持有应用 Key 的人可以伪造 Agent、会话和 `<user_query>` 标签，影响归属和“用户原文”的判断 | 由可信的一方签发身份，见 R10 |
