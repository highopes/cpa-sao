# 执行记录：CPA 上线与 splunk-ao 插件（2026-12-27）

环境信息用占位符，含义见 [install-cpa.md](../install-cpa.md)。这里只记结果和值得留下的经过，操作步骤见各文档。

## 1. 结果

| 部分 | 版本 | 状态 |
| --- | --- | --- |
| CPA | v8.1.38，官方镜像，未改动 | 命名空间 `cpa`，1 副本，内网入口 |
| multi-agent-bank | galileo-demo `3a85c36` | 经 CPA 使用 OpenAI `gpt-6-luna`，`AO_INSTRUMENTATION=none` |
| CodeBuddy CLI | 2.192.0 | 经 CPA 使用百炼 `qwen3.7-flash`，用 `-p` 方式 |
| splunk-ao 插件 | 0.1.0，`.so` 7.9 MB | 观测和控制都已启用 |
| Splunk AO | galileo-stack 1.1.589，未改动 | 项目 `cpa-gateway`，4 个 Agent Stream、4 个 Control、2 个评估器 |

AO 的 `galileo` 命名空间全程只读。Golden Demo、DefenseClaw 和 ACK 环境没有改动。

## 2. 过程中发现的问题

按“如果没有发现会怎样”排序：

| 问题 | 怎样发现 | 处理 |
| --- | --- | --- |
| **Luna Control 的 Path 写成 `input` 时，每次评估都出错，什么也拦不住**，控制台上看不出来 | 用攻击样本实测评分 | Path 改为 `*`；写入 [ao-setup.md](../ao-setup.md)；加了 `40-verify.sh --controls` |
| 插件在持锁时 panic，锁不释放，之后所有请求卡死 | 故意触发 panic 的单元测试 | 全部改用 `defer` 解锁 |
| 10 种绕过控制的方式，例如伪造上级请求头、把内容放进 `<system-reminder>`、在结束标记后追加工具调用 | 独立代码评审 | 全部修复，每种都有测试 |
| 修复后复查，又发现 3 种会漏检的情况（同一块流式数据里两个回答编号相同、工具结果后面跟着 system 消息、请求静默超过 1 小时）；内容很大时内存仍会增长；一个应用超时会暂停所有应用的检查 | 第二次独立评审 | 全部修复，新测试在旧代码上都会失败 |
| 会话 ID 与 trace ID 相同时，AO 返回成功，但 trace 消失 | 对照插件日志与 AO 中的数量 | 会话 ID 加前缀 |
| AO 有连接但不回应时，停止 CPA 可能等待很久 | 独立代码评审 | 停止时取消发送，最多等 8 秒 |
| Agent Control 不可用时，每次请求多等 4 秒 | 在集群中把地址指向不通的端口 | 连续 3 次没有回应后暂停询问 15 秒 |
| 提示词注入阈值 0.9 误拦约三分之一的正常编程要求 | 70 条正常输入的实测 | 按应用设阈值，仍有误判，见 [ao-setup.md](../ao-setup.md) 第 4 节 |
| CodeBuddy 的请求太长，Luna 评估器报错 | 查看评估器状态 | 不记录它固定不变的系统提示词和工具说明 |
| CPA 默认把出错请求的完整内容写入日志文件 | 阅读源码并实测 | `commercial-mode: true` |
| 环境变量 `MANAGEMENT_PASSWORD` 会让管理接口对整个集群开放 | 实测 | 改用 bcrypt 哈希 |

## 3. 与最初设计不同的地方

- 插件非测试代码约 2200 行，超过了 1500 行的目标。超出的部分主要是防绕过、限额、脱敏和三档覆盖策略。
- 子 Agent 与触发它的工具平级，挂在父 Agent 下，与 AO SDK 一致。
- CodeBuddy 默认不记录系统提示词和工具说明。
- 增加了熔断，以及一条命令切换 `off`、`observe`、`control` 的脚本。

## 4. 操作失误

- 有一次把几条远程操作同时发出，在同一个终端里乱序执行，bank 多重启了一次。没有其他影响，之后改为逐条执行。
