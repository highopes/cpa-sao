# 插件开发

代码在 `plugin/`，Go，只依赖标准库和 `yaml.v3`。原理见 [plugin-guide.md](plugin-guide.md)。

## 1. 代码结构

| 文件 | 内容 |
| --- | --- |
| `abi.go` | 与 CPA 之间的 C 接口（ABI 1，JSON） |
| `gateway.go` | 入口：请求前、回答、流式分块、完成、用量；检查点；后台发送 |
| `turn.go` | 判断请求属于哪一轮、哪个 Agent；生成 span；OTLP 编码；内容脱敏和截断 |
| `chat.go` | Chat Completions 格式的解析和改写。支持新格式从这里开始 |
| `ao.go` | AO 的两个接口：Agent Control 和 OTLP |
| `config.go` | 配置，写错即拒绝加载 |
| `*_test.go` | 离线测试，用假的 AO 驱动插件入口 |
| `tools/ao_probe.py` | 检查 AO 怎样保存和显示 span，见 [ao-setup.md](ao-setup.md) |

CPA 对一次请求的调用顺序：

```text
request.intercept_before            识别应用、归属到某一轮、检查 access 和 user_input
request.intercept_after             不使用
usage.handle                        token、首 token 时间（只能用 TraceID 对应）
response.intercept_after            非流式：检查工具调用或最终回答
response.intercept_stream_chunk     流式：每块一次，-1 是头部
request.complete                    成功、失败、取消或被拒绝
```

## 2. 修改时必须守住的规则

这些规则都有测试，违反时后果严重：

1. **panic 不能离开插件**，否则整个 CPA 进程退出（已实测）。新的 goroutine 必须用 `guard` 包住。
2. **加锁必须用 `defer` 解锁**，用 `g.locked`。持锁时 panic 而不解锁，会让所有请求卡住。
3. **插件返回错误时，CPA 会放行请求**。“出错时拦截”必须由插件自己返回 `Terminate` 或替换正文。
4. **评估出错不等于拒绝**，要按 `fail_mode` 处理，并记录为出错。
5. **请求头和请求内容都由客户端提供，不可信**。不能因为某个头存在就跳过检查。
6. **日志不写内容**：提示词、回答、工具数据、Key 都不行。
7. **缓存和队列要有上限**。保存内容一律经过 `turn.capture`，它负责脱敏、截断和计数。正在进行的请求不能清掉：即使它的 trace 已经发送，回答到达时仍要检查。

还没有处理的情况：旧式的 `function_call`（不是 `tool_calls`）不检查；持有应用 Key 的人可以伪造请求头或 `<user_query>` 标签，影响归属和“用户原文”的判断。

## 3. 测试

```bash
cd plugin && go vet . && go test -race .
```

本机联调可以下载 CPA 的发行版，把插件编译成 `plugins/<系统>/<架构>/splunk-ao.{so,dylib}`，配置参考 `testdata/smoke.yaml`：

```bash
go build -buildmode=c-shared -o plugins/darwin/arm64/splunk-ao.dylib .
```

## 4. 构建和发布

在有 Docker 并已 `docker login` 的 Linux 主机上：

```bash
bash plugin/build-image.sh --push
```

脚本在容器里跑测试、编译，用 CPA 官方镜像加载一次，然后发布，最后输出 `CPA_PLUGIN_IMAGE_REF`。把它写入 `cpa.conf`，再按 [plugin-guide.md](plugin-guide.md) 第 3 节部署。正式发布时同时更新 `cpa.conf.example`。

- 镜像只有 `.so` 和 busybox，由 init 容器复制给 CPA。
- 编译环境用 Debian bookworm，与 CPA 镜像的 glibc 版本一致。

## 5. 升级 CPA 时

1. 看 CPA 的 `sdk/pluginapi/types.go` 和 `sdk/pluginabi/types.go` 有没有改动上面用到的调用和字段；官方文档会落后于源码。
2. 修改 `cpa.conf.example` 中的 `CPA_IMAGE_REF`，运行 `build-image.sh`，它会用新镜像做加载测试。
3. 部署后运行 `40-verify.sh`，再到 AO 中看一条 trace。

ABI 1 是旧接口，CPA 另有 ABI 2。停止支持之前要迁移（Roadmap R12）。
