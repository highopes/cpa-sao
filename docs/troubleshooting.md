# 排错

占位符见 [install-cpa.md](install-cpa.md)。以下命令在 `<OPS_NODE>` 的 `<WORKDIR>` 中执行。

## 1. 先做这三步

```bash
bash deploy/scripts/40-verify.sh                                        # 哪一环不通
kubectl -n cpa logs deployment/cpa -c cpa | grep splunk-ao | tail -30   # 插件的日志
kubectl -n cpa logs deployment/cpa -c cpa --previous | tail -50         # Pod 重启过时
```

插件日志中的关键行：

| 日志 | 含义 |
| --- | --- |
| `plugin registered plugin_id=splunk-ao` | 插件已加载 |
| `client codebuddy: coverage full, checks {…}` | 生效的配置，每个应用一行 |
| `exported a trace of client …` | 一条 trace 已被 AO 接收 |
| `configuration rejected: …` | 配置有错，插件没有加载，或继续使用旧配置 |
| `check … failed: …` | Agent Control 没有给出结论 |
| `cannot export, … traces wait …` | AO 暂时不可用，会重试 |
| `panic in …` | 插件内部错误，请求按 `fail_mode` 处理；请带日志修复 |

## 2. AO 中看不到 trace

按顺序检查：

1. `40-verify.sh` 中插件是否 `active`。不是时看日志里的 `configuration rejected`，它会指出哪个设置有错。
2. 有没有 `exported a trace`。没有时：
   - 一轮要等最上层 Agent 给出最终回答后约 2 秒才发送；失败后等 15 秒，等客户端重试；工具一直没有返回结果时等 10 分钟。
   - 应用是否设了 `coverage: none`，或 Key 没有登记，流量进了 `unknown-clients`。
3. 有 `exported` 但 AO 中没有：确认看的是正确的 Agent Stream 和时间范围，再用 `plugin/tools/ao_probe.py` 检查写入（[ao-setup.md](ao-setup.md) 第 5 节）。
4. `HTTP 401` 或 `403`：AO 的 Key 不对。更新 `cpa.conf` 后运行 `10-prepare-namespace.sh`，一两分钟后自动生效，不用重启。

## 3. Control 没有拦住

1. 先用 `30-switch-ao.sh status` 确认是 `control`，再运行 `40-verify.sh --controls`。
2. 打开这条 trace，看有没有对应的 control span：

| 现象 | 原因 |
| --- | --- |
| 没有 control span | 没有绑定到这个 Agent Stream，或步骤类型、阶段不匹配（[plugin-guide.md](plugin-guide.md) 第 4 节） |
| 有，`matched: false` | 条件没有命中。Luna 看分数是否低于阈值 |
| 有，动作是 `observe` | 改了总库里的原件，要改 Agent Stream 中 `-clone-` 的那一份 |
| 有，带错误信息；trace 有 `control-error` 标签 | 评估出错，`fail_mode: open` 时放行。**Luna 的 Path 必须是 `*`** |
| `agent-control-unavailable` | 连不上 Agent Control，或超过 `timeout_ms` |

3. 流式请求的最终回答默认不检查，要打开 `stream_output`。

## 4. 正常请求被拦

- 客户端显示的文字里有 Control 的名字。在 AO 中按标签 `blocked` 找到 trace，control span 的 `cpa.guardrail.reason` 有命中原因或分数。
- 提示词注入误判：提高阈值，或把这个应用的 Control 改为 Observe。
- 显示 `the control check is unavailable`：Agent Control 不可用，且 `fail_mode` 是 `closed`。
- 要立即放行所有请求：`bash deploy/scripts/30-switch-ao.sh observe`。

## 5. 层级不对

| 现象 | 原因 |
| --- | --- |
| 子 Agent 单独成了一条 trace | 请求中没有上级的工具调用，也没有身份请求头。让应用发送 `X-Session-ID` 和 `X-Agent-Id`，子会话再加 `X-Parent-Session-ID` |
| 一轮分成两条，后一条有 `cpa.turn.continued` | 中间停了 10 分钟以上，或 CPA 重启过 |
| 同一个 Agent 出现两次 | 同一轮中被调用了两次，这是正常的 |
| Agent 名是 `sub-agent` | 应用没有提供名字。发送 `X-Agent-Id` |
| 控制台不显示子 Agent 一层 | 打开了 “Condense steps” |

## 6. 请求变慢

看 trace 中模型调用的 `cpa.guardrail.checks`，它列出每项检查用了多少毫秒。Agent Control 不可用时，前几次请求每次最多多等 4 秒，之后插件会暂停询问 15 秒。

## 7. 评估器报错 “The input is too long”

请求超过了 Luna 的长度上限，常见于编程助手。在 `deploy/splunk-ao.yaml` 中给这个应用关掉 `system_prompt` 和 `tool_definitions` 的记录，CodeBuddy 已经这样设置。

## 8. 恢复到没有插件的 CPA

```bash
bash deploy/scripts/30-switch-ao.sh off
```

应用不受影响。之后要让 bank 完全不经过 CPA，见 [integrate-multi-agent-bank.md](integrate-multi-agent-bank.md)。
