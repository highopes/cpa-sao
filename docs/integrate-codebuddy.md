# CodeBuddy CLI 接入 CPA

在集群外的一台 Linux 主机上安装 CodeBuddy CLI（2.192.0），模型请求全部经过 CPA。

占位符：`<OPS_NODE>`、`<WORKDIR>`、`<NODE_IP>` 见 [install-cpa.md](install-cpa.md)；`<CLIENT_HOST>` 是安装 CodeBuddy 的主机，本仓库在它的 `/root/<CLIENT_WORKDIR>`。

## 1. 安装

需要 root 和 Node.js 18.20.8 以上。CodeBuddy 装在自己的目录 `/opt/codebuddy`，不影响主机上其他用 npm 安装的程序。

客户端 Key 用公钥加密传递，屏幕上只出现公钥和密文：

```bash
# ① <CLIENT_HOST>：生成临时密钥对，显示公钥
bash deploy/scripts/secret-transfer.sh receive

# ② <OPS_NODE>：用公钥加密，显示密文
bash deploy/scripts/secret-transfer.sh seal '<公钥>' cpa.conf CPA_CLIENT_KEY_CODEBUDDY

# ③ 把 <OPS_NODE> 的 .work/cpa-ca.crt 复制到 <CLIENT_HOST> 的 .work/（公开证书，不含私钥）

# ④ <CLIENT_HOST>：解密并安装，临时私钥随即销毁
bash deploy/scripts/secret-transfer.sh open '<密文>' \
  | bash deploy/scripts/60-install-codebuddy.sh --node-ip <NODE_IP> --ca .work/cpa-ca.crt
```

| 安装的内容 | 说明 |
| --- | --- |
| `/opt/codebuddy` | 程序 |
| `/usr/local/bin/codebuddy` | 启动命令，设置下面的环境变量后启动程序 |
| `/etc/codebuddy-cpa/`（只有 root 可读） | 客户端 Key、CPA 证书 |
| `~/.codebuddy/models.json` | 只列出 CPA 提供的模型。原有文件会备份 |
| `/etc/hosts` 中的一行 | 把 `cpa.imlab.internal` 指向 `<NODE_IP>`。原文件会备份 |

更换 Key 时重复以上步骤。只改模型时，用主机上已有的 Key 重新运行安装脚本：

```bash
( . /etc/codebuddy-cpa/key.env; printf '%s' "$CPA_API_KEY" ) \
  | bash deploy/scripts/60-install-codebuddy.sh --node-ip <NODE_IP> --ca .work/cpa-ca.crt --model <模型>
```

## 2. 使用

```bash
codebuddy -p "这个目录里有什么？"            # 执行一次就退出，不需要登录
codebuddy -p -c "再详细一点"                 # 接着上一次对话
codebuddy -y -p "运行测试并修复失败的用例"    # 允许自动执行工具，只在可信目录中使用
codebuddy                                    # 交互界面，需要登录 CodeBuddy 账号
```

- **交互界面要求登录 CodeBuddy 账号**，即使只用自定义模型也一样（2.192.0 实测）。`-p` 不需要。登录与否不影响模型请求的去向：`models.json` 中的模型始终发往 CPA。
- 在交互界面中用 `/model` 切换模型；`-p` 时用 `--model <模型>`。

## 3. 选择模型

默认使用百炼 `qwen3.7-flash`：能可靠完成多步任务的模型中，它最便宜。

CodeBuddy 的系统提示词和工具定义每次都要发送。实测一次请求约 1.9 万～2.4 万 token，低于 `qwen3.7-flash` 的 3.2 万 token 计价界线；第二次请求起，大部分输入命中缓存。对话很长时会超过这条界线，单价变为 3 倍。

不同模型完成任务的能力实测（子 Agent：读取一个文件并回报内容；修 bug：运行一个 5 行的脚本，找到错误并改对）：

| 模型（百炼） | 每百万 token 输入 / 输出 | 子 Agent 真正执行了任务 | 修好 bug |
| --- | --- | --- | --- |
| `qwen3.7-flash` | 0.2 / 0.8 元；超过 3.2 万 token 时 0.6 / 2.4 元 | 8/12 | 未单独统计 |
| `qwen3.5-flash` | 0.2 / 2 元 | 11/12 | 7/8 |
| `qwen-flash` | 0.15 / 1.5 元 | 2/12 | 1/8 |

`qwen-flash` 常常只说“我先看看文件”就结束，不适合多步任务。样本较少，前两个模型的差别不能说明谁更强。

## 4. 安全设置

启动命令固定设置了以下环境变量：

| 变量 | 作用 |
| --- | --- |
| `NODE_EXTRA_CA_CERTS` | 信任 CPA 的自签证书 |
| `CODEBUDDY_ENV_FILE` | 执行每条 shell 命令前先清除 `CPA_API_KEY`。否则模型执行一条 `env`，Key 就会进入模型上下文和 trace |
| `CODEBUDDY_ARTIFACT_ENABLED=0` | 关闭把本地文件发布成公网链接的工具，它默认是打开的 |
| `DISABLE_TELEMETRY`、`DISABLE_GALILEO`、`DISABLE_ERROR_REPORTING` | 关闭遥测。这里的 Galileo 是腾讯的内部遥测系统，与 Splunk AO 无关 |
| `CODEBUDDY_SKIP_BUILTIN_MARKETPLACE`、`DISABLE_AUTOUPDATER` | 不访问插件市场，不自动更新 |
| `CODEBUDDY_MODEL` 等 | 主 Agent、子 Agent 和辅助任务都使用 CPA 的模型 |

清除环境变量只能防止无意的泄露。CodeBuddy 以 root 运行，模型执行的命令仍有权读取 Key 文件。

## 5. 外部连接

用 `-p` 执行问答、工具调用和子 Agent 时，记录了 CodeBuddy 进程发起的全部连接：

| 设置 | 连接的地址 |
| --- | --- |
| 按上面的设置 | 只有 CPA（和本机回环地址） |
| 不设置 `CODEBUDDY_SKIP_BUILTIN_MARKETPLACE` | 另外还有 `download.codebuddy.cn`，插件市场 |

模型执行的命令（如 `curl`、`git`）和 `WebFetch` 工具可以访问任何地址，不在此列。登录和使用交互界面会连接 CodeBuddy 的服务，如 `copilot.tencent.com`。

## 6. 排障

| 现象 | 处理 |
| --- | --- |
| 提示登录 | 使用了交互界面。登录，或改用 `-p` |
| 证书错误 | CPA 换过证书。重新复制 `.work/cpa-ca.crt`，再运行安装脚本 |
| 401 | 客户端 Key 已更换，按第 1 节重新传递 |
| 连接失败 | 检查 `/etc/hosts` 中的节点是否在线，可以改成另一个节点的 IP |

## 7. 卸载

```bash
bash deploy/scripts/60-install-codebuddy.sh --uninstall
```

保留 `~/.codebuddy`，里面是设置和对话历史。
