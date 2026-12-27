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
| `probe` | 只用于第 4 节的检查，可随时删除 | 按需 |

- 每个应用用自己的 Agent Stream：Controls 和评估器都按 Agent Stream 绑定，分开才能给不同应用设不同的规则。
- 不要让应用自带的 AO SDK 也写进这些流，否则同一轮对话会出现两份。
- Agent Stream 的 ID 是控制台网址中 `agent-streams/` 后面的 UUID。插件和 Agent Control 都用它。

## 2. API Key

- 需要**组织级** Key。它同时用于写入 trace 和 Agent Control。
- 写入 `<OPS_NODE>` 上 `<WORKDIR>/cpa.conf` 的 `CPA_AO_API_KEY`。Key 在另一台主机上时，用 `secret-transfer.sh` 加密传递，做法见 [integrate-codebuddy.md](integrate-codebuddy.md) 第 1 节。
- 现在与 DefenseClaw 的 demo 共用一个 Key。更换时两边都要更新（Roadmap R13，见 [README](../README.md#roadmap以后待解决)）。

## 3. 评估器

在 Agent Stream 页面点 “Configure Evaluators” 打开。适合这里的 Luna（SLM）评估器：

| 评估器 | 作用的层级 | 它看到的输入 |
| --- | --- | --- |
| Prompt Injection (SLM) | Trace | 用户原文，不含客户端附加的系统提示词 |
| Tool Selection Quality (SLM) | LLM span | 对话消息、可用工具、模型选择的工具 |

成本由 AO 按模型名自动计算：`gpt-6-luna` 有价格，千问模型没有，成本显示为 $0。

## 4. 检查写入和显示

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

## 5. AO 接收数据的规则（1.1.589 实测）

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
