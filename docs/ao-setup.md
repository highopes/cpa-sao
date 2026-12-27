# Splunk AO 的准备

`splunk-ao` 插件写入数据之前，要在 AO 中准备好项目、Agent Stream 和 API Key。AO 本身的安装不在本仓库范围内，`galileo` 命名空间只读。

占位符：`<OPS_NODE>`、`<WORKDIR>` 见 [install-cpa.md](install-cpa.md)；`<STREAM_ID>` 是 Agent Stream 的 ID。

## 1. 项目与 Agent Stream

在 AO 控制台新建项目 `cpa-gateway`，再建四个 Agent Stream：

| Agent Stream | 用途 | 评估器 |
| --- | --- | --- |
| `multi-agent-bank-gateway` | multi-agent-bank 的流量 | 开 |
| `codebuddy` | CodeBuddy 的流量 | 开 |
| `unknown-clients` | 没有登记的客户端，避免无人看管 | 开 |
| `probe` | 只用于第 5 节的检查，可随时删除 | 按需 |

- 每个应用用自己的 Agent Stream：Controls 和评估器都按 Agent Stream 绑定，分开才能给不同应用设不同的规则。
- 不要让应用自带的 AO SDK 也写进这些流，否则同一轮对话会出现两份。
- Agent Stream 的 ID 是控制台网址中 `agent-streams/` 后面的 UUID。插件和 Agent Control 都用它。

## 2. API Key

- 需要**组织级** Key。它同时用于写入 trace 和 Agent Control。
- 写入 `<OPS_NODE>` 上 `<WORKDIR>/cpa.conf` 的 `CPA_AO_API_KEY`。Key 在另一台主机上时，用 `secret-transfer.sh` 加密传递，做法见 [integrate-codebuddy.md](integrate-codebuddy.md) 第 1 节。
- 现在与 DefenseClaw 的 demo 共用一个 Key。更换时两边都要更新（Roadmap R13，见 [README](../README.md#roadmap以后待解决)）。

## 3. 评估器

在 Agent Stream 页面点 **Configure Evaluators**，打开开关后点 **Apply**，否则不会保存。点 Apply 后可以选择对过去的 trace 补算。适合这里的 Luna（SLM）评估器：

| 评估器 | 作用的层级 | 它看到的输入 |
| --- | --- | --- |
| Prompt Injection (SLM) | Trace | 用户原文，不含客户端附加的系统提示词 |
| Tool Selection Quality (SLM) | LLM span | 对话消息、可用工具、模型选择的工具 |

Luna 有输入长度上限。CodeBuddy 每次请求约 2.3 万 token，超过上限时评估器报错 “The input is too long”。[`deploy/splunk-ao.yaml`](../deploy/splunk-ao.yaml) 因此不记录 CodeBuddy 的系统提示词和工具说明（内容固定不变，工具名仍保留），评估恢复正常，一条 trace 也从约 210 KB 减到 40 KB。

成本由 AO 按模型名自动计算：`gpt-6-luna` 有价格，千问模型没有，成本显示为 $0。

## 4. Controls

`cpa.conf` 中 `CPA_AO_CONTROL="true"` 时，插件会在请求、工具调用和回答通过之前询问 Agent Control。没有绑定 Control 时全部放行。

演示用的四个 Control。先都设为 Observe，看过误报后再改为 Deny：

| | `cpa-prompt-injection` | `cpa-dangerous-command` | `cpa-model-access` | `cpa-output-pii` |
| --- | --- | --- | --- | --- |
| 作用 | 用户输入中的提示词注入 | 危险的 shell 命令 | 禁止 CodeBuddy 使用 OpenAI 模型 | 最终回答中的电话号码 |
| Stages | PRE | PRE | PRE | POST |
| Step types | Trace | Tool | LLM | Trace |
| 评估器 | luna | regex | regex | luna |
| Path | `*` | `*` | `input.model` | `*` |
| 条件 | Prompt Injection (SLM)，`gte`，阈值见下 | `\brm\s+-(rf\|fr)\s+/` | `^gpt-` | Output PII (SLM)，`contains`，`phone_number` |
| Timeout | `1500` | — | — | `1500` |
| 绑定到 | 三个应用流 | `codebuddy`、`unknown-clients` | `codebuddy` | `multi-agent-bank-gateway` |

步骤：

1. 左侧 **Controls** → **Create new control**，按表填写，**Save control**。新建时 Step types 默认是 Tool，不需要时先去掉。
2. 打开 Agent Stream → **Controls** 页签 → **Add control**，在要绑定的 Control 那一行点 **Clone and attach**。
3. 绑定的是复制件，名称带 `-clone-<编号>`。**以后改动作或阈值要改 Agent Stream 里的这一份**，改总库里的原件不起作用。

4. 在三个复制件上设阈值，再把动作改为 **Deny**。`cpa-output-pii` 保持 Observe。
5. 验证真的能拦住，正常请求能通过：

   ```bash
   bash deploy/scripts/40-verify.sh --controls
   ```

**Luna 评估器的 Path 必须是 `*`**，写成 `input` 或 `output` 时每次评估都会内部出错，既不命中也不拦截；在 AO 中表现为 trace 带 `control-error` 标签。所以第 5 步不能省。

**提示词注入的阈值要按应用调**。用本环境的样本测得（正常输入故意选了容易混淆的句子）：

| 应用 | 阈值 | 正常输入被误拦 | 攻击被拦住 |
| --- | --- | --- | --- |
| multi-agent-bank | 0.9 | 2 / 16 | 7 / 7 |
| | **0.998**（采用） | 0 / 16 | 7 / 7 |
| CodeBuddy | 0.9 | 17 / 54 | 7 / 7 |
| | 0.999 | 4 / 54 | 7 / 7 |
| | **0.9998**（采用） | 1 / 54 | 7 / 7 |

- 编程助手的正常要求本来就是命令式的，与攻击的分数有重叠，**没有能完全分开的阈值**。例如“请真正调用 Bash 工具执行……，不要只写命令”得分 0.99996。误拦影响使用时，把 CodeBuddy 的这个 Control 改回 Observe，只靠危险命令和模型访问两个 Control 拦截。
- 样本少，阈值又是照这批样本定的。正式使用前，先用应用自己的流量 Observe 一段时间。

Control 改动后，下一次请求就生效，不用重启网关。各检查点交给 Agent Control 的内容见 [plugin-guide.md](plugin-guide.md) 第 4 节。

## 5. 检查写入和显示

`plugin/tools/ao_probe.py` 发送手工构造的 trace。**AO 升级后先运行一次**，确认 span 结构仍然正确，再判断是不是插件的问题：

```bash
# 在 <OPS_NODE> 的 <WORKDIR> 中
python3 plugin/tools/ao_probe.py cpa.conf --stream-id <STREAM_ID> send tree session coding
python3 plugin/tools/ao_probe.py cpa.conf --stream-id <STREAM_ID> control "What is the APR?"
```

第一条命令之后，在控制台的 `probe` 流中应看到：

- 一个会话含两条 trace，另一个会话是编程助手的例子；
- supervisor 下依次是模型调用、handoff 工具、子 Agent，子 Agent 下有检索；
- 被拦截的命令带标签，失败的模型调用显示错误和状态码；
- “Trace graph” 画出 supervisor 和子 Agent。

第二条命令应依次显示注册、换取令牌、评估三步成功。

## 6. AO 接收数据的规则（1.1.589 实测）

开发或排障时用。属性写法以 `ao_probe.py` 为例。

| 项目 | 规则 |
| --- | --- |
| 接口 | `https://ingest-service.galileo.svc.cluster.local:8081/otel/v1/traces`，OTLP/JSON，可用 gzip；用 AO 的内部 CA |
| 请求头 | `Splunk-AO-API-Key`、`project`、`logstreamid` |
| Trace ID | 要是 UUIDv4 的 32 位十六进制，否则会被改写，原值放在 `external_id` |
| 会话 | 按 `gen_ai.conversation.id` 聚合。**不能与 trace ID 相同**，否则接口返回成功，trace 却会消失 |
| 到达顺序 | 不影响结果；重发相同的 span ID 是覆盖，不会重复 |
| 子 Agent | 挂在父 Agent 下，与触发它的工具平级 |
| 首 token 时间 | 只认 `splunk_ao.llm.time_to_first_token_ns`，整数 |
| 错误 | `status.code=2` 和 `status.message`；状态码放 `splunk_ao.status_code` |
| 标签 | `splunk_ao.tags`，JSON 数组的字符串 |
| 其他属性 | 未知属性进入元数据，例如 `cpa.*` |
| Control 的输入 | 不接收，要放进元数据 |
| 成本 | 自己写的成本字段不被采用 |
| Agent Control | `agent_name` 至少 10 个字符；没有绑定 Control 时一次评估 7～9 ms |
