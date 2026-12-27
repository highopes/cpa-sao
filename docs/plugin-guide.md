# splunk-ao 插件

让经过 CPA 的 AI 应用不改代码、不加 SDK，就能在 Splunk AO 中被观测和控制。

- 准备 AO 项目和 Key：[ao-setup.md](ao-setup.md)
- 构建和修改插件：[plugin-development.md](plugin-development.md)
- 出了问题：[troubleshooting.md](troubleshooting.md)

## 1. 实现原理

### 1.1 一句话

应用每次调用模型都要经过 CPA，插件在这个必经之路上做两件事：**放行之前先问 AO 能不能过，一轮对话结束后再把全过程写成一条 trace 交给 AO**。

```mermaid
sequenceDiagram
  participant App as AI 应用
  participant CPA as CPA + 插件
  participant AC as AO Agent Control
  participant LLM as 模型
  participant IN as AO ingest
  App->>CPA: 请求（问题、历史、可用工具）
  CPA->>AC: 这个应用能用这个模型吗？用户的话有问题吗？
  AC-->>CPA: 可以 / 拒绝
  CPA->>LLM: 转发
  LLM-->>CPA: 回答，或“我要调用工具 X”
  CPA->>AC: 工具 X 和它的参数可以吗？
  AC-->>CPA: 可以 / 拒绝
  CPA-->>App: 原样返回；被拒绝时换成说明原因的回答
  Note over App,CPA: 应用执行工具，带着结果再次请求，如此往复
  CPA-)IN: 一轮结束后，异步发送整棵 trace
```

### 1.2 怎么从零散的请求还原出一棵树

网关看到的只是一次次互不相干的模型请求，AO 里却要显示“哪个 Agent 调了哪个工具，又交给了哪个子 Agent”。线索都在请求里：

| 想知道 | 线索 |
| --- | --- |
| 是哪个应用 | 每个应用有自己的 CPA Key |
| 属于哪一轮对话 | 先看请求头（CodeBuddy 会带这一轮的 ID）。没有时看**工具调用 ID**：模型说“调用工具，编号 abc”，应用执行后的下一个请求里会带着“abc 的结果”，两次请求就连上了 |
| 是哪个 Agent | 请求头里的 Agent 名；没有时比较系统提示词和工具列表，不同就是另一个 Agent |
| 子 Agent 的上级是谁 | 它收到的最近一个工具调用是谁发出的，谁就是上级 |
| 工具做了什么 | 名称和参数在模型的回答里，结果在下一个请求里。耗时按两次请求的间隔推算，标为 `inferred` |
| 一轮什么时候结束 | 最上层的 Agent 给出了不含工具调用的回答 |

所以应用发送 `X-Session-ID` 和 `X-Agent-Id` 两个请求头会让结果更准确，不发也能得到层级。

### 1.3 怎么拦截

- **请求前**拒绝：请求不会到达模型，直接返回一个格式正确的回答，正文是 `[Splunk AO] Blocked by control: <控制名>`。应用以为是模型说的，不会报错。
- **工具调用**拒绝：工具由应用执行，但“要调用什么”是模型的回答，会先经过网关。插件把这个回答换掉，应用就收不到执行指令。
- **流式输出**时，文字照常逐字通过，只有工具调用的片段先攒着，检查完再一次放行，用户感觉不到差别。

### 1.4 为什么不会拖垮网关

- 插件是 CPA 进程里的一个 `.so` 文件，官方镜像不改动。去掉它就回到原版 CPA。
- 请求路径上只做解析和检查；组装和发送 trace 在后台进行，AO 慢或不可用时，业务请求照常。
- 内存有上限：一条 trace 最多保留 16 MB 内容，所有未结束的 trace 合计 256 MB。超出后只记录调用、token 和耗时，内容显示为 `[omitted: this trace is too large]`。等待发送的 trace 超过 64 MB 或 200 条时，丢弃最旧的并记录日志。
- 插件内部出错时自己兜住，再按 `fail_mode` 决定放行还是拦截。

## 2. 在 AO 中看到什么

| AO 对象 | 内容 |
| --- | --- |
| Session | 同一个聊天或同一次 CodeBuddy 会话 |
| Trace | 用户的一轮提问，输入只有用户原文，输出是最终回答 |
| Agent（`invoke_agent`） | 每个 Agent 在这一轮中的一次执行 |
| LLM（`chat`） | 每次模型请求：消息、工具定义、token、首 token 时间、错误 |
| Tool（`execute_tool`） | 名称、参数、结果 |
| Retriever（`retrieval`） | `retriever_tools` 中的工具，另外记录查询和结果 |
| Control | 每个被评估的 Control 一条：是否命中、动作、检查的内容 |

Trace 上的标签便于在列表中筛选：

| 标签 | 含义 |
| --- | --- |
| `blocked` | 有内容被拦截 |
| `flagged` | 命中了只观察的 Control |
| `control-error` | Agent Control 没有给出结论 |
| `failed` | 模型请求失败，没有得到回答 |

`cpa.*` 元数据是插件补充的信息，常用的有：`cpa.client`（应用）、`cpa.upstream.model`、`cpa.guardrail.checks`（做了哪些检查、各用多少毫秒）、`cpa.request_id`（对应 CPA 日志中的编号）、`cpa.turn.continued`（这一轮的前半段在另一条 trace 中）。

## 3. 安装与开关

先按 [ao-setup.md](ao-setup.md) 在 `cpa.conf` 中填好 `CPA_AO_API_KEY` 和 `CPA_AO_STREAM_ID_*`，再用一条命令切换：

```bash
bash deploy/scripts/30-switch-ao.sh observe    # 只观测
bash deploy/scripts/30-switch-ao.sh control    # 观测加控制
bash deploy/scripts/30-switch-ao.sh off        # 不加载插件，回到原版 CPA
bash deploy/scripts/30-switch-ao.sh status     # 当前状态和每个应用生效的设置
```

每次约 20 秒，会替换 CPA 的 Pod。正在进行的请求可以完成，没发完的 trace 会先发出去。升级插件时改 `cpa.conf` 中的 `CPA_PLUGIN_IMAGE_REF`，再运行同一条命令。

其他设置在 [`deploy/splunk-ao.yaml`](../deploy/splunk-ao.yaml)，每一项都有注释。改完后：

```bash
bash deploy/scripts/10-prepare-namespace.sh && bash deploy/scripts/20-deploy.sh && bash deploy/scripts/40-verify.sh
```

写错设置名或取值时插件不会加载，`40-verify.sh` 会报错。这时 CPA 仍会转发请求，但**没有观测也没有控制**，所以改完一定要验证。

## 4. 检查点

每个检查点把一项内容作为一个“步骤”交给 Agent Control。在 AO 中建 Control 时，用步骤类型、步骤名和阶段限定它的作用范围：

| 检查点 | 时机 | 步骤类型 / 名称 / 阶段 | 内容 | 默认 |
| --- | --- | --- | --- | --- |
| `access` | 每次请求前 | `llm` / `model-access` / pre | `{client, model, agent, tools}` | 开 |
| `user_input` | 每轮第一次请求前 | `trace` / `user-input` / pre | 用户原文 | 开 |
| `tool_call` | 模型要调用工具时 | `tool` / `tool-call` / pre | `{tool, arguments}` | 开 |
| `tool_result` | 工具结果交给模型前 | `trace` / `tool-result` / pre | 结果文本 | 关，误报多 |
| `output` | 最终回答返回前（非流式） | `trace` / `output` / post | 用户原文和回答 | 开 |
| `stream_output` | 同上（流式） | 同上 | 同上 | 关，打开后要等整段回答检查完才显示 |

- `deny` 和 `steer` 都会拦截；`steer` 的引导内容附在回答中（Roadmap R6）。`observe` 只记录。
- 一个回答里有多个工具调用时，任何一个被拒绝就整体拦下（Roadmap R7）。
- Agent Control 出错或超时（默认 2 秒）时，`fail_mode: open` 放行，`closed` 拦截。两种情况都记为“出错”，不会记成拒绝。某个应用连续 3 次没有得到回应后，15 秒内不再为它询问，直接按 `fail_mode` 处理，避免每次请求都等到超时。其他应用不受影响。
- 只有 Chat Completions 格式能检查内容。Responses 和 Anthropic 格式只做 `access` 检查，只记录基本的模型调用（Roadmap R2）。

## 5. 内容与隐私

- `observe.capture` 和 `observe.redact` 只影响**写进 AO trace** 的内容。
- **评估始终使用原文**，否则脱敏后的内容无法判断。原文会发给集群内的 Agent Control。
- 插件日志不含提示词、回答、工具内容和 Key。

## 6. 按应用决定是否介入

目的是同一段内容在 AO 中只被观测一次、只被评估一次。应用已经用别的方式接入 AO 时，在 `clients` 中给它设 `coverage`：

| `coverage` | trace | 评估 |
| --- | --- | --- |
| `full` | 完整内容 | 按检查点 |
| `usage_only` | 只有模型、token、耗时、错误、会话 ID，没有任何正文。应写入单独的、不开评估器的 Agent Stream | 不评估 |
| `none` | 不发送 | 不评估 |

当前各应用的设置：

| 应用 | 由谁接入 AO | 设置 |
| --- | --- | --- |
| CodeBuddy | 网关 | `full` |
| multi-agent-bank，`AO_INSTRUMENTATION=none` | 网关 | `full` |
| multi-agent-bank，切到 `direct` 时 | 应用内的 AO SDK | **必须**同时改为 `none` 或 `usage_only` |
| Codex（现在直连厂商） | DefenseClaw | 接入 CPA 时设 `none` 或 `usage_only` |

**怎样识别应用**：只看它的 CPA Key。`user_agent_prefixes` 是附加条件，配置后 Key 和 User-Agent 都匹配才算这个应用；User-Agent 可以伪造，所以它不能单独用来豁免。没有登记的 Key，以及两者对不上的请求，都按 `unknown_client` 完整观测和控制。

**豁免 Codex 之前要确认**：

- 豁免是静态声明，网关不知道 DefenseClaw 是否在运行。DefenseClaw 停用时，要把 Codex 改回 `full`。
- DefenseClaw 处于 observe 模式时只记录、不拦截。网关再豁免，就没有任何一处会拦截它。
- DefenseClaw 不检查 Codex 的模型回答，工具结果也只能事后告警。要由网关补上，见 Roadmap R1、R3。
- 不含正文的 `access` 检查可以单独打开，不算重复：在该应用下写 `control: {checkpoints: {access: true}}`。

Roadmap 见 [README](../README.md#roadmap以后待解决)。
