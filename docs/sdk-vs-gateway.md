# 对比：应用内 AO SDK 与 CPA 网关插件

multi-agent-bank 可以用两种方式接入 Splunk AO：

- **SDK**：应用代码引入 AO SDK，`AO_INSTRUMENTATION=direct`。
- **网关**：应用不变，模型请求经过 CPA，由 `splunk-ao` 插件记录和控制。

本页对比最终在 AO 上看到的差异，观测（Observe）和控制（Control）分开说。

| | 结论 |
| --- | --- |
| **Observe** | 主干相同：问题、回答、Agent 层级、模型调用、工具、token、成本都一致。SDK 多出应用内部的步骤和精确的工具耗时；网关多出结束原因、重试和上游错误，结构更简洁 |
| **Control** | 差别更大。网关不用改代码就能拦住请求、工具调用和回答；SDK 能检查工具内部才出现的内容（如生成的 SQL），也能让应用按引导重试 |
| **怎么选** | 能改代码的应用，用 SDK 观测、网关做统一的底线控制；不能改代码的应用（如 CodeBuddy），用网关 |

同一个应用**不要两边都记录同一内容**，否则 AO 中会出现两份，评估也会做两次。做法见 [plugin-guide.md](plugin-guide.md) 第 6 节。

## 1. Observe

### 1.1 画面

同一个问题，两种方式各自的结果。SDK：

![应用内 SDK 的 trace](images/bank-sdk.png)

网关：

![网关插件的 trace](images/bank-gateway.png)

### 1.2 同一次运行的实测数据

2026-12-27 把应用临时切到 `direct`，请求仍经过网关，于是**同一次运行被两边同时记录**。问题是 “What is the APR for balance transfers on the Orbit Credit Card?”：

| 项目 | SDK | 网关 |
| --- | --- | --- |
| 根输入、最终回答 | 相同 | 相同 |
| 模型调用次数 | 4 | 4 |
| 每次的输入 / 输出 token | 321/16、271/26、988/24、1188/24 | 完全相同 |
| 成本 | $0.00032 | $0.00032 |
| 每次的消息数、工具数、temperature | 相同 | 相同 |
| 模型调用耗时 | 981、1171、1467、1281 ms | 973、1162、1459、1268 ms（少了应用到网关这一段） |
| `pinecone_retrieval` 耗时 | 1593 ms | 1617 ms（推算） |
| handoff 工具耗时 | 1 ms | 30 ms（推算） |
| span 总数 | 37 | 9 |
| 其中 LangGraph 内部步骤（`invoke_workflow`） | 25 | 0 |

### 1.3 差异说明

| 方面 | SDK | 网关 | 原因 |
| --- | --- | --- | --- |
| 工具的参数和结果 | 有 | 有 | 都在模型的消息里 |
| 工具耗时 | 精确 | 按两次模型请求的间隔推算，标 `cpa.tool.timing=inferred` | 工具在应用里执行，网关看不到开始和结束 |
| 检索 span | 有查询和参数 `k=3`；本例没有文档内容（splunk-ao 0.4.0） | 有查询；工具返回的整段文本作为一个文档 | 网关只看到工具返回给模型的文本 |
| 框架内部步骤 | 有，能看到 LangGraph 的节点和步骤号 | 没有 | 它们不产生模型请求 |
| 不经过模型的动作 | 能看到，只要代码插了桩 | 看不到 | 不经过网关 |
| 会话名 | 应用可以自己命名 | 统一显示 `session`，靠会话 ID 区分 | OTLP 没有找到设置会话名的属性 |
| 结束原因、流式首 token 时间 | 本例没有 | 有 | 网关直接读上游的响应 |
| 失败的请求和客户端重试 | 取决于 SDK 在哪一层插桩，未实测 | 每次都单独显示，带状态码 | 每次重试都经过网关 |
| 上游的真实模型和提供商 | 只知道应用请求的模型名 | 有 `cpa.upstream.model` | 模型映射在网关中 |
| 何时出现在 AO | 应用运行中发送 | 一轮结束后约 2 秒 | 插件整棵树一次发送（Roadmap R9） |
| Luna 评估 | 可用 | 可用，输入同样是用户原文 | 根 span 的写法相同 |
| 要改的代码 | 引入 SDK、创建会话、传入回调 | 不改；多发两个请求头可让会话更准确 | |
| 换语言或框架 | 要有对应的 SDK 或 OpenTelemetry 插桩 | 不受影响 | 网关只认接口格式 |

## 2. Control

multi-agent-bank 的 `direct` 模式**只有观测，没有接入 Agent Control**，所以 SDK 一侧用同一套 AO 上的 [Golden Demo](https://github.com/highopes/splunk-ao-golden-demo) 作参照，它用 Agent Control SDK，在 AO 中有真实的 control span。网关一侧是本项目的实测。

### 2.1 画面

网关拦下 CodeBuddy 的 `rm -rf`，AO 中显示 “Triggered”，动作 `deny`：

![网关的 control span](images/codebuddy-blocked.png)

### 2.2 在 AO 上的差异

| 方面 | SDK（Golden Demo） | 网关 |
| --- | --- | --- |
| control span 的位置 | 在 trace 下，与 Agent、工具并列 | 在发出这次请求的 Agent 下，按时间排在模型调用前后 |
| 检查的内容 | 显示在 control span 的 Input 中 | Input 为空，内容在元数据 `cpa.guardrail.input` 中 |
| 动作、是否命中、置信度 | 有 | 有 |
| 评估细节 | 评估器名、选取路径、条件判断过程、执行 ID | 命中原因 `cpa.guardrail.reason`，检查点和耗时 |
| 没有命中的检查 | 也记录 | 也记录 |
| 标签 | `agent_control`、`control` | 被拦时 `blocked`，加在 trace 和 control span 上，可在列表中筛选 |
| 被拦后的 trace | 由应用决定怎么继续 | 最终回答就是拦截说明，模型原本想做什么仍留在模型调用的输出中 |
| Agent Control 出错 | 由应用处理 | 显示为 `agent-control-unavailable`，trace 带 `control-error` 标签 |

### 2.3 能力差异

| 方面 | SDK | 网关 |
| --- | --- | --- |
| 要做的事 | 引入 SDK，给要保护的函数加装饰器，注册步骤，处理拦截异常。Golden Demo 的辅助代码约 550 行 | 不改应用。在 AO 中建 Control 并绑定即可 |
| 能检查什么 | 应用中的任何函数，包括**工具内部才产生的内容**。例如 Golden Demo 拦下的是工具生成的 `DELETE FROM …` | 进出模型的内容：用户输入、工具名和参数、最终回答，以及谁在用哪个模型 |
| 按应用限制模型 | 要在每个应用里实现，应用可以不遵守 | 天然适合：换模型必须经过网关 |
| 拦下工具调用 | 工具不执行，应用继续运行 | 整个回答换成拦截说明，同一回答中的其他工具调用也不执行（Roadmap R7） |
| `steer` | 抛出单独的异常，应用可以带着引导内容让模型重试 | 按拒绝处理，只把引导内容附在回答中（Roadmap R6） |
| 能否绕过 | 没有插桩的代码路径不受控制 | 只要模型请求经过网关就受控制；不经过模型的动作管不到 |
| 出错时放行还是拦截 | 每个应用各自实现 | 统一由 `fail_mode` 决定 |
| 增加的耗时 | 与网关相同的一次评估 | 正则约 10 ms，Luna 约 80～150 ms |

### 2.4 建议的分工

| 控制 | 放在哪里 |
| --- | --- |
| 应用能用哪些模型、提示词注入、危险命令、回答中的个人信息 | 网关，一次配置，所有应用生效 |
| 工具内部的业务规则：生成的 SQL、API 参数、金额上限 | 应用内 SDK |
| 引导模型改正后重试 | 应用内 SDK |

同一项检查只做一次。两边都绑定同一个 Control，会多花一次评估时间，AO 中也会出现两条记录。
