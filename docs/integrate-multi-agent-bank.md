# multi-agent-bank 接入 CPA

[multi-agent-bank](https://github.com/highopes/galileo-demo) 是一个 LangGraph 多 Agent 应用。接入后，它的模型请求全部经过 CPA，使用 OpenAI `gpt-6-luna`；上游 Key 只保存在 CPA。

占位符：`<WORKDIR>` 是本仓库在 `<OPS_NODE>` 上的工作目录，`<BANK_WORKDIR>` 是 galileo-demo 的工作目录，两者在同一台节点上。

## 切换

先按 [install-cpa.md](install-cpa.md) 装好 CPA，再执行：

```bash
cd /root/<WORKDIR>
bash deploy/scripts/50-connect-bank.sh /root/<BANK_WORKDIR> status
bash deploy/scripts/50-connect-bank.sh /root/<BANK_WORKDIR> gateway --headers   # 经 CPA
bash deploy/scripts/50-connect-bank.sh /root/<BANK_WORKDIR> upstream            # 恢复直连百炼 qwen3.7-flash
```

每次约 20 秒，会替换 Pod，**打开的聊天会丢失**。脚本从 `cpa.conf` 取地址和 Key，改写应用的 `kup.conf.imlab`，再调用应用自己的部署脚本：

| 设置 | `gateway` | `upstream` |
| --- | --- | --- |
| 模型地址 | `http://cpa.cpa.svc.cluster.local:8317/v1` | 百炼的地址 |
| Key | 本应用的客户端 Key | 百炼 Key |
| 模型 | `CPA_CLIENT_MODEL_MULTI_AGENT_BANK` | `qwen3.7-flash` |
| 初始 prompt | 与模型匹配的变体 | 千问的变体 |

切换后验证，最后一行应为 `ALL PASS`：

```bash
cd /root/<BANK_WORKDIR> && bash deploy/imlab/40-verify.sh --chat
```

## 会话请求头

`--headers` 让应用在每个模型请求中带上：

| 请求头 | 内容 |
| --- | --- |
| `X-Session-ID` | 聊天的会话 ID，同一个聊天的多个问题相同 |
| `X-Agent-Id` | 发出请求的 Agent，如 `credit-card-agent` |

应用没有对话记忆，每个问题独立处理。没有这两个请求头，网关无法知道哪些问题属于同一个聊天。

> **应用切到 `direct`（自带 AO SDK）时**，要同时在 `deploy/splunk-ao.yaml` 中把它的 `coverage` 改为 `none` 或 `usage_only`，否则同一次对话会在 AO 中出现两份。两种方式的差异见 [sdk-vs-gateway.md](sdk-vs-gateway.md)。

对应的应用环境变量是 `APP_MODEL_GATEWAY_HEADERS`，需要 galileo-demo 提交 `3a85c36` 或更新的镜像，默认关闭。CPA 不会把这些请求头转发给模型厂商。

## 换模型时要一起换 prompt

演示用的初始 prompt 故意留了一个缺陷：信用分查到了，却不告诉用户。这段 prompt 要与模型匹配：`gpt-6-luna` 使用千问的版本时，会连信用卡问题也一起拒答（实测 0/6）。切换脚本会自动选对版本：

| 问题（各问 6 次） | 千问版 prompt | OpenAI 版 prompt |
| --- | --- | --- |
| 信用卡（问题 1、3） | 0/6、0/6 | 6/6、6/6 |
| 信用分（问题 2、5），应拒答 | 6/6、6/6 | 6/6、6/6 |

## Pinecone 为什么保持直连

CPA 是模型网关，只理解 OpenAI、Anthropic、Gemini 等模型接口，不能代理 Pinecone 这样的业务 API。知识库的 Key 仍由应用保存。
