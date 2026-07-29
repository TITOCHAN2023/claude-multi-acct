# claude-multi-acct (cc2)

官网 **多账号并行 / 轮询** 工具（Go 单二进制）。核心目标：让多个 Claude 官网账号能**同时并行跑**、均摊用量，同时保证**当前账号永远垫底**——本工具任何代码路径都不会修改默认账号凭证，出任何问题都回落到默认账号。

另外提供**聊天网关**（[见下](#聊天网关gateway)）：`cc2 <账号> tg|ws|feishu` 启动时顺带把 Telegram / WhatsApp / 飞书接进来，人在外面也能用手机驱动这台机器上的 Claude Code。

> 账号管理部分仍是零第三方依赖；网关部分引入了 `whatsmeow`（WhatsApp Web 协议）、纯 Go 的 `modernc.org/sqlite` 和飞书官方 SDK——这是"不走付费 API、不要公网地址"的代价。二进制因此从 ~3MB 涨到 ~19MB。

## 为什么这样就够了（机制，反查自 `claude` 二进制 v2.1.216）

Claude Code 的官网凭证服务名由这段逻辑决定：

```js
// 服务名 = "Claude Code-credentials" + (设了 CLAUDE_CONFIG_DIR 则追加 "-<sha256(dir)[:8]>")
r = !process.env.CLAUDE_CONFIG_DIR;
o = r ? "" : `-${sha256(configDir).slice(0,8)}`;
return `Claude Code-credentials${o}`;
```

读取顺序 `pwc(keychain, plaintext)`：先读 Keychain，读不到再回退读该配置目录下的 `.credentials.json`。

结论：

| 场景 | Keychain 条目 | 隔离性 |
|---|---|---|
| 不设 `CLAUDE_CONFIG_DIR`（现有 `cc`） | `Claude Code-credentials` | **默认账号，本工具永不修改** |
| `CLAUDE_CONFIG_DIR=…/accounts/foo` | `Claude Code-credentials-<hash>` | 独立凭证，可并行 |

所以**一个 `CLAUDE_CONFIG_DIR` 目录 = 一个账号**，凭证隔离由 claude 自己按目录 hash 完成，天生支持多终端同时跑。

## 架构

```mermaid
flowchart TD
    U[用户命令 cc2] --> D{第一个参数}
    D -->|add name| ADD[建目录 + 交互 /login]
    D -->|name| L[启动指定账号]
    D -->|next| R[轮询挑下一个账号]
    D -->|ls / rm / help| M[管理]

    L --> CK{目录存在?}
    CK -->|否/空| FB[unset CLAUDE_CONFIG_DIR<br/>回落默认账号 垫底]
    CK -->|是| RUN[env CLAUDE_CONFIG_DIR=dir claude]

    R --> POOL{有账号?}
    POOL -->|否| FB
    POOL -->|是| L

    RUN --> KC[(Keychain<br/>Claude Code-credentials-hash)]
    FB --> KD[(Keychain<br/>Claude Code-credentials<br/>默认账号 永不被写)]

    style FB fill:#fde,stroke:#c33
    style KD fill:#dfd,stroke:#3a3
```

## 安装

装好后**无需 source 任何东西**，新开终端直接用 `cc2`。账号数据默认放 `~/.cc2/`（与 `~/.claude` 同级的规范位置，可用 `CMA_HOME` 覆盖）。

### 方式一：Homebrew（推荐）

```bash
brew install TITOCHAN2023/tap/cc2
# 升级
brew update && brew upgrade cc2
```

### 方式二：直接下载预编译二进制

```bash
# macOS Apple Silicon (其余: cc2-darwin-amd64 / cc2-linux-amd64 / cc2-linux-arm64)
curl -L https://github.com/TITOCHAN2023/claude-multi-acct/releases/latest/download/cc2-darwin-arm64 \
  -o ~/.local/bin/cc2 && chmod +x ~/.local/bin/cc2
```

### 方式三：go install

```bash
go install github.com/TITOCHAN2023/claude-multi-acct@latest
# 产出的二进制名为 claude-multi-acct, 按需改名/软链:
ln -sf "$(go env GOPATH)/bin/claude-multi-acct" ~/.local/bin/cc2
```

### 方式四：源码编译

```bash
git clone https://github.com/TITOCHAN2023/claude-multi-acct
cd claude-multi-acct && make install        # -> ~/.local/bin/cc2
# 自定义位置: make install BIN=/somewhere/cc2
```

> 早期为 shell 脚本版（`cma.sh`，需 source 到 `.bashrc`），现已用 Go 重写成单二进制，去掉了对 `python3`/`shasum` 的依赖、修正了中文对齐。旧版仍在 git 历史里。

## 发版（维护者）

```bash
make release VERSION=x.y.z        # 交叉编译 dist/cc2-* + SHA256SUMS
./scripts/release.sh x.y.z        # 建 GitHub Release 并自动更新 homebrew-tap formula
```

## 语言 / Language

界面默认英语，可切中文：

```bash
cc2 setlanguage chinese    # 切中文
cc2 setlanguage english    # 切回英文 (默认)
# 或临时: CMA_LANG=zh cc2 ls
```

偏好存 `~/.cc2/.lang`；`CMA_LANG` 环境变量优先。

## 用法

```bash
cc2 add work2            # 新增账号 work2 并交互登录 (/login)
cc2 add work3 --global   # 新增并直接共享全局设置(选择性软链具体子项)
cc2 work2                # 以 work2 账号启动 claude
cc2 work2 --resume       # 参数原样透传给 claude
cc2 work2 tg             # 启动并接入 Telegram 网关 (tg/ws/feishu, 见"聊天网关")
cc2 next                 # 轮询: 自动挑下一个账号启动, 均摊用量
cc2 link work2           # 切到[全局]: 软链 skills/plugins/settings 等子项到 ~/.claude
cc2 unlink work2         # 切回[独立]: 断开软链, 从备份恢复
cc2 set work2 skip on    # 打开 --dangerously-skip-permissions (默认关)
cc2 set work2 rc on      # 打开 --remote-control (默认关)
cc2 set default skip on  # 也可给垫底账号设开关
cc2 ls                   # 列出账号 / 模式 / 启动参数开关 / 登录邮箱 / 凭证
cc2 rm work2             # 删除账号 (从不碰 ~/.claude)
cc2 gw login tg          # 登录聊天网关 (完整用法: cc2 gw help)
cc2 gw ls                # 网关一览: 登录态 / 守护进程 / 已挂载会话
cc2 1 team soc 后台      # 入队 soc, 角色"后台"; 队友能直接跟这个会话说话
cc2 team ls              # 队伍一览: 成员 / 角色 / 谁在线 / 谁是队长
cc2 help
```

## 启动参数开关

`--dangerously-skip-permissions` 和 `--remote-control` 是**每账号独立的开关，默认全部关闭**，用 `cc2 set` 打开/关闭，`cc2 ls` 可查看：

```bash
cc2 set <账号|default> skip on|off   # skip = --dangerously-skip-permissions
cc2 set <账号|default> rc   on|off   # rc   = --remote-control
```

- 状态用账号目录里的标记文件记录（`.cma-flag-skip` / `.cma-flag-rc`），不进 git、不进软链清单。
- `default` 指垫底账号（回落时使用）。
- 启动时按开关动态拼接参数；都关则不带任何危险参数（最安全默认）。

## 默认账号槽位（init / use / restore）

把 `cc`（不带 `CLAUDE_CONFIG_DIR`）用的默认环境看成一个**可切换的"激活槽位"**，账号库里的账号可随时提升为默认。

- **首次引导（init）**：首次安装、账号库为空且默认账号已登录时，自动把默认账号存档为账号 `1`（全局模式）。已有账号则不触发。设 `CMA_NO_INIT=1` 可跳过。
- **`cc2 use <账号> [--full]`**：把该账号的凭证覆盖到默认环境，于是 `cc`/默认 claude 就变成该账号。
  - 默认**只换登录身份**（keychain 凭证 + `~/.claude.json` 里的 `oauthAccount`/用量），保留默认账号的 projects/skillUsage 等本机状态。
  - `--full`：整体覆盖 `~/.claude.json`。
  - **覆盖前自动备份**当前默认到 `~/.cc2/.slot-backup/`。
- **`cc2 restore`**：从备份一键还原上一次 `use` 前的默认账号。
- `cc2 ls` 中 **★** 标记当前默认槽位对应的账号。

> ⚠️ 这是唯一会**主动写入默认账号凭证**的功能（打破早期"垫底永不改"的约定）；但每次都先备份、`cc2 restore` 可还原。已验证 `use`→`restore` 对 `~/.claude.json` 字节级无损。

## 会话监控 / 自动切换（sessions / watch）

### `cc2 sessions` — 看所有正在使用的 claude session
末尾还会列出**聊天网关的挂载点**，区分「会话内」（消息进那个活着的 claude 会话）与「后台」（headless，不需要终端）。后台的没有 claude 进程，上面那张进程表看不到它们，但它们确实在服务消息。

枚举正在运行的 claude 进程（= 已加载的活跃 session，不含未加载的），显示每个的 **账号 / 项目 / 标题(最近用户请求) / 忙闲 / 活动时间**：

```
cc2 sessions        # 或 cc2 ps
```
- 账号来自进程的 `CLAUDE_CONFIG_DIR`（无=默认垫底）。
- 忙/闲用 session 文件最近活动时间近似（90 秒内有活动=●忙）。
- 局限：claude 未对外暴露稳定的"此刻在执行哪个工具"接口，也不在进程 env 暴露 sessionId，所以"标题"取该项目最新 session 的首条真实用户请求；同一项目多 session 会共享标题。

### `cc2 watch` — 后台常驻，逼近额度自动切账号
只监测**默认（垫底）账号**：有活跃 session 时定期查其实时用量，`five_hour` 逼近阈值（默认 95%）就自动 `cc2 use` 下一个还有余量的账号。

```bash
cc2 watch                 # 默认: 每 60s 检查, 阈值 95%
cc2 watch 30 90           # 每 30s 检查, 阈值 90%
# 后台常驻:
nohup cc2 watch > ~/.cc2/watch.log 2>&1 &
cc2 watch status         # 查看是否在跑
cc2 watch stop           # 停止 (前台跑则直接 Ctrl-C)
```
- 只在默认账号**有活跃 session 时**才查用量（省 API、避免限流；最小间隔 15s）。
- 自动切换=覆盖默认槽位凭证（同 `cc2 use`，覆盖前自动备份，可 `cc2 restore`）。
- **不影响运行中的 session**（它们内存里的 token 不变）；下次新开的默认 claude 才用新账号——所以你几乎无感地就换到了有余量的账号。
- 找不到可切换账号（其余都逼近上限或未登录）时只告警、不切换，并发桌面通知。

并行跑：在不同终端分别 `cc2 alpha`、`cc2 beta`、`cc2 gamma`，互不干扰，各耗各的用量。

## 聊天网关（gateway）

在启动账号的同时把一个聊天入口挂上，之后人不在电脑前也能用手机驱动这台机器上的 Claude Code：

```bash
cc2 gw login tg          # 先把网关登录好（只需一次）
cc2 work2 tg             # 以 work2 启动 claude，并顺带接入 Telegram
cc2 work2 tg feishu -c   # 可以同时挂多个；后面的参数原样透传给 claude
cc2 next ws              # 轮询启动同理
```

也可以**完全不开终端**，让网关在后台跑：

```bash
cc2 gw up tg --account work2 --dir ~/proj   # 后台跑，不占终端
cc2 sessions                                # 看后台有几个在跑
cc2 gw down tg                              # 停掉
```

两种形态互补：**有终端会话时**消息直接进那个会话（带完整上下文）；**后台模式**下走 headless，人不在电脑前也能用。挂载点全没了守护进程会自行收工。

**一个网关同时只服务一个绑定。** 已经绑着的时候再启动会直接失败，并告诉你被谁占着：

```
cc2: Feishu 网关已经绑在 账号 work2, 目录 /path/to/proj (pid 12345)
     —— 一个网关同时只服务一个会话 (先退出那个会话)
```

后台绑定则提示用 `cc2 gw down <网关>` 放掉。这是刻意的：允许多个绑定的话，「这条消息该进哪个会话」就成了一个要人自己维护的路由问题，而同账号同目录的两个会话根本无从区分。

**网关必须提前登录好，否则不允许启动**——`cc2 <账号> tg` 会先做活体校验（真的去平台换一次 token / 查一次配对状态），凭证缺失、失效或白名单为空一律直接退出，**不回落**。这一点和"账号解析失败就垫底"的规则不同：网关是你显式要求接入的，静默降级成"没接上"比报错更糟。

### 三种网关

都**不需要公网地址、不用付费接口**：

| 网关 | 别名 | 怎么连 | 登录方式 |
|---|---|---|---|
| Telegram | `tg` / `telegram` | Bot API 长轮询 | 找 [@BotFather](https://t.me/BotFather) `/newbot` 要个 token |
| WhatsApp | `ws` / `wa` / `whatsapp` | WhatsApp Web 多设备协议 | 手机扫一次二维码 |
| 飞书 / Lark | `feishu` / `lark` / `fs` | 开放平台自建应用 websocket 长连接 | app_id + app_secret |

**WhatsApp 是"自问自答"**：扫码把这台机器变成你账号的一台"已连接的设备"，然后在 WhatsApp 里打开**「给自己发消息」**那个会话——你发什么，Claude 就在同一个会话里回什么。不需要第二个号、不需要 Business API、不花钱。会话落在 `~/.cc2/.gateways/whatsapp.db`，之后不用再扫。

飞书需要在开放平台把**事件订阅方式选成「使用长连接接收事件」**，订阅 `im.message.receive_v1`，并授予 `im:message` 与 `im:message:send_as_bot` 权限。

### 登录与白名单

```bash
cc2 gw login tg                       # 交互式：粘 token → 活体校验 → 让你发条消息完成配对
cc2 gw login tg --token 123:ABC --allow 456789   # 非交互式（脚本友好）
cc2 gw login ws                       # 打印二维码，手机扫；白名单自动 = 你自己
cc2 gw login feishu                   # 输 app_id / app_secret → 私聊机器人完成配对
cc2 gw login ws --relogin             # 丢掉旧设备会话，重新扫码

cc2 gw up tg [--account <账号>] [--dir <目录>]   # 后台跑，不用开终端
cc2 gw down tg [--account <账号>] [--dir <目录>] # 停掉后台的
cc2 gw ls                             # 一览：登录态 / 守护进程 / 已挂载的会话
cc2 sessions                          # 含"聊天网关"一节：哪些是会话内、哪些在后台
cc2 gw test [网关]                    # 拿存下来的凭证再向平台校验一次
cc2 gw allow tg <chat-id>             # 手工加白名单
cc2 gw deny  tg <chat-id>
cc2 gw prefix ws cc                   # 只把以 "cc " 开头的消息当提示词（见下）
cc2 gw proxy ws direct                # 绕开环境变量里的代理（见下）
cc2 gw mode ws channel                # 入站走原生 channel（见"和官方 Channels 的关系"）
cc2 gw log tg                         # 看守护进程日志
cc2 gw stop [网关]                    # 停守护进程
cc2 gw logout tg                      # 删凭证
```

**只有白名单里的 chat 能驱动 Claude**，其余消息直接丢弃并记一行日志——网关是能在你机器上跑命令的入口，这道闸不能省。白名单为空的网关会被 `cc2 <账号> tg` 拒绝启动。

自问自答场景下，「给自己发消息」多半也是你的随手记事本。用 `cc2 gw prefix ws cc` 设个触发前缀，只有 `cc 帮我看下 CI` 这样的消息才会被送给 Claude，普通笔记不受影响。

### 代理：公司内网多半要 `--proxy direct`

网关默认跟随环境变量 `https_proxy` / `ALL_PROXY`（Go 的默认行为）。但公司内网的中继常常**不放行**这些站点——典型症状：

```
cc2: cannot connect to WhatsApp: failed to dial whatsapp web websocket:
     ... Get "https://web.whatsapp.com/ws/chat": Gateway Timeout
```

那个 `Gateway Timeout` 不是 WhatsApp 返回的，是**代理拒了 CONNECT**（`CONNECT web.whatsapp.com:443` → `504`）。直连往往反而是通的。绕开它：

```bash
cc2 gw login ws --proxy direct     # 登录时指定
cc2 gw proxy ws direct             # 之后改
cc2 gw proxy ws env                # 改回跟随环境变量
cc2 gw proxy ws http://127.0.0.1:7890   # 或指定自己的代理（也支持 socks5://）
```

设置存在凭证里，守护进程也用同一份，不依赖它启动时的环境。连不上且环境里有代理时，错误信息会直接把这条建议打出来。

> 飞书的 `--proxy` 只影响 REST 调用；长连接由官方 SDK 建立，它只认环境变量。不过飞书域名通常已经在 `no_proxy` 里，一般不受影响。

### 过程也转发，不是只给一句结果

只回最终答案的话，手机那头就是几分钟空白然后突然一大段——不知道它在干嘛、卡没卡住、要不要打断。所以网关跟着 `claude -p --output-format stream-json` 的事件流走，把**思考、工具调用、中途叙述**都转出去，和终端里看到的基本同步：

```
💭 The user wants me to read notes.txt and tell them how many TODOs remain.
   Let me read the file first.

🔧 Read · /path/to/notes.txt
   ↳ 1  TODO: fix the parser  2  TODO: add tests  3  done: ship it

💭 Looking at the file: line 1 and 2 are TODOs, line 3 is done. So 2 remain.

There are **2 TODOs** remaining:
1. fix the parser
2. add tests
```

三档详细程度，按网关设置：

```bash
cc2 gw verbosity ws          # 看当前设置
cc2 gw verbosity ws quiet    # 只发最终答案
cc2 gw verbosity ws steps    # + 工具调用与中途叙述（默认）
cc2 gw verbosity ws full     # + 思考过程与工具结果摘要
```

也可以在聊天里随时 `/verbose full` 切换。

聊天平台都有频率限制，所以进度不是来一条发一条，而是攒一小批再发（默认 4 秒，`CMA_GW_STEP_INTERVAL` 可调）。最终答案由 `result` 事件单独发，过程流里会把它扣掉，不会重复。

### 多模态：图片 / 文档 / 语音

聊天里发来的**图片、文档、语音、视频**会先落盘到 `~/.cc2/.gateways/media/<网关>/`，再把路径写进给 Claude 的提示词里：

```
[attachment: /home/you/.cc2/.gateways/media/ws/20260728-093012.345-photo.jpg]
这报错咋回事？
```

不需要另做图像通道——Claude Code 的 `Read` 工具本来就能读图片和 PDF，给它路径就够了。只发图不配文字也行，会自动补一句「看一下这是什么」。

反过来，Claude 回复里若出现 **markdown 图片语法** `![](path)`，那个文件会被回传到聊天（图片按图片发，PDF 按文件发）。

- 附件单个上限 24MB，落盘保留 7 天，守护进程启动时自动清理过期的。
- **回传只认 markdown 图片语法 + 白名单后缀**（png/jpg/gif/webp/svg/pdf）。这是刻意的：回复内容会被当成"发文件"的指令，不设限的话，仓库里一句注入就能让 `![](~/.ssh/id_rsa)` 把任意本地文件传出去。
- 语音会存成文件交给 Claude，但 Claude Code 读不了音频，实际用处有限（没做转写，那需要额外依赖）。

### 聊天与终端是两段对话

**现在默认是同步的**：`cc2 1 ws` 启动时会往会话里注入 cc2-gateway 插件，聊天消息直接进**这个**会话，Claude 带着完整上下文干活，再用 `chat_reply` 工具把答案发回手机——和官方 Channels 一样。

只有在**没有任何终端会话挂着**这个网关时，才回落到独立的 headless 会话（这样人不在电脑前也能用）。那种情况下两段对话是分开的，用**接力**衔接：

```
/session          # 在聊天里发这个，会回给你终端里接着聊的命令
```

```bash
cc2 gw session ws    # 或在终端列出所有聊天对话
```

网关起的会话都带名字（`cc2 WhatsApp`），所以在终端里 `/resume` 的列表里一眼能认出来，选中就接着聊。反过来也一样——两段会话都在同一个项目目录下，互相可见。

### 在聊天里能做什么

```
/targets       这个网关当前绑在哪
/status        当前账号 / 目录 / claude 会话 id
/new           另起一段全新的 Claude 对话
/session       如何在终端里接着聊这段对话
/verbose <级别> 转发多少过程（quiet / steps / full）
/whoami        显示本对话的 chat id（配白名单时用）
/help
```

其余内容一律当作提示词发给 Claude。不认识的 `/xxx` 会原样透传——Claude 自己有斜杠命令。

### 和 Claude Code 官方 Channels 的关系

Claude Code 从 v2.1.80 起自带 Channels（官方 Telegram / Discord 插件）。逆向 claude 二进制后确认，它的机制是：

> `channelsEnabled` 的设置项原文：*Managed-org opt-in for channel notifications (**MCP servers with the `claude/channel` capability** pushing inbound messages)*

也就是说，**channel = 声明了 `claude/channel` 能力的 MCP server**，通过 `notifications/claude/channel` 把入站消息推给 Claude Code，后者用 `wrapChannelMessage` 包成 `<channel source=…>` 注入正在跑的会话，再由一个专用工具回复。

**cc2 走的是同一条通道**（`cc2 gw mode <网关> channel`）。两种模式：

| | monitor（默认） | channel |
|---|---|---|
| 入站 | 插件 background monitor 的 stdout | `notifications/claude/channel`，与官方同一方法 |
| 会话里 | `Monitor event: …` | `← chat: …`（一等 channel 消息） |
| 回复 | MCP 工具 `chat_reply` | 同左 |
| 准入 | 无 | 需 `--dangerously-load-development-channels`，每次启动弹一次确认 |
| 安装 | `--plugin-dir` 临时加载 | 需真正安装（cc2 自建本地 marketplace 自动装） |

**关于「只有官方账号能用」——那是两件事**：

```js
if (!capabilities?.experimental?.["claude/channel"]) → 跳过: 未声明能力
if (provider !== "firstParty")                       → 跳过: 第三方提供商不支持
if (policyBlocked)                                   → 跳过: 组织策略
if (!findChannelEntry(server, --channels))           → 跳过: 不在本次列表里
if (kind === "plugin" && marketplace 不匹配)          → 跳过
if (!entry.dev && 不在 allowlist)                     → 跳过
```

- `firstParty` 限制的是**模型提供商**（不能是 Bedrock / Vertex / API key），不是插件作者。cc2 用户按定义就是官网账号，不受影响。
- 限制插件作者的是 `allowedChannelPlugins` allowlist（Anthropic 维护）。但**带 `dev` 标记的条目会跳过这项检查**，`--dangerously-load-development-channels` 正是给条目打这个标记的。

所以第三方完全能做到一致的效果，代价就是那个 flag 和它每次启动的确认框。默认仍是 monitor 模式——channel 模式压在未公开的内部协议上，claude 更新可能变。

```bash
cc2 gw mode ws            # 看当前模式
cc2 gw mode ws channel    # 切到原生 channel
cc2 gw mode ws monitor    # 切回默认
```

### 它到底是怎么接上去的### 它到底是怎么接上去的

```mermaid
flowchart LR
    U[cc2 work2 tg] --> PF{网关已登录?<br/>活体校验 + 白名单非空}
    PF -->|否| DIE[直接退出<br/>不回落]
    PF -->|是| REG[注册挂载点<br/>account/cwd/pid]
    REG --> D[[确保 tg 守护进程在跑]]
    REG --> EX[syscall.Exec claude<br/>终端体验完全不变]

    P((Telegram)) <--> D
    D -->|白名单通过| ASK["claude -p --resume<br/>在挂载点的账号+目录下"]
    ASK --> D

    style DIE fill:#fde,stroke:#c33
```

几个刻意的设计：

- **网关是独立守护进程，不在 claude 进程里。** `execClaude` 用 `syscall.Exec` 把自己替换成 claude，同进程里塞不下任何东西。但 exec 前拿到的 `os.Getpid()` 在 exec 之后仍是同一个 pid——正好拿它当"这个会话还活着吗"的判据。**所有挂载的会话都退出后，守护进程自动收工**，不留孤儿进程。
- **每种网关只有一个守护进程。** 一个 bot token 同时只能被一个进程长轮询，WhatsApp 一个账号同时只能有一条连接。所以多个 `cc2 xx tg` 会话共享同一个守护进程，各自注册成一个挂载点，聊天里用 `/targets` / `/use` 切换。
- **聊天里的对话和终端里的是两段独立会话。** claude 没有让两个客户端驱动同一个交互式 session 的接口；网关走的是 `claude -p`（headless），在**同一个账号、同一个目录**下另开一段对话，按 chat 记住 session id 并 `--resume`。所以终端里正在跑的东西不会被聊天打断。
- **权限开关照旧生效。** 网关继承该账号的 `skip` 开关（`cc2 set work2 skip on`）；`rc`（`--remote-control`）是交互式专用，绝不会传给 headless。没开 `skip` 时，headless 遇到需要授权的工具调用会自己拒绝并继续，不会卡住等人。

## 多 Agent 协作（team）

让**两个正在跑的 claude 会话互相说话**——前端 Agent 和后台 Agent 自己联调，人不用在中间当传声筒：

```bash
# 终端 A (后台仓库)
cd ~/Project/mino_server && cc2 1 team soc 后台

# 终端 B (前端仓库)
cd ~/Project/axon_web   && cc2 2 team soc 前端
```

之后 A 里的 Claude 可以直接问 B：

```
[team soc · 前端 replying to your 后台#3] /api/order 我这边 404 了，你那个路由是不是改成 /api/orders 了？
```

**第一个进队的人就是队长**（`cc2 team ls` 里的 ★）。不存在 `create` / `join` 两个动词——第一个进来的人顺手把队建了，于是"加入不存在的队"、"重复创建"这些错误分支根本不存在。

不给角色就用账号名（`cc2 1 team soc` → 角色 `1`）。角色既是身份也是地址，**同一个角色同时只能有一个活会话**，否则"消息该进谁的会话"就没有答案。

```bash
cc2 <账号> team <队名> [角色]   # 入队(不存在则建)并启动 claude, 其余参数照旧透传
cc2 team ls                     # 队伍 / 成员 / 在线状态 / 积压字节数
cc2 team log soc -n 50          # 按时间看整队的消息往来
cc2 team rm soc                 # 解散 (没人在线时才允许)
cc2 team send soc --as 后台 --to 前端 "..."   # 脚本 / 排查用
```

可以和网关叠着用，顺序不限：`cc2 1 tg team soc 后台 --resume`。

### 会话里多出来的三样东西

| | 是什么 |
|---|---|
| `team_send(to, text)` | 发给某个队友，`"*"` 是广播 |
| `team_members()` | 队里有谁、角色、代码在哪、在不在线、谁是队长 |
| `~/.cc2/.teams/<队名>/shared/` | 所有成员都能读写的暂存区（自动 `--add-dir`） |

**联调的东西走 `shared/`，不要塞进消息里**——API 契约、示例 payload、失败的请求响应、日志，扔进去再发一句"我放哪儿了"就行。

对方的工作目录在 `team_members()` 里看得见，但**不会**自动 add-dir：知道代码在哪，但读不了也改不了，只能开口问。要开放自己 `--add-dir`。

### 为什么没有守护进程

网关有守护进程，是因为它要守一个**独占的外部连接**（一个 bot token 只能被一个进程长轮询）。队伍没有这种东西，照抄一个 hub 就是白加一个进程和一套生命周期。

所以每个成员一个 **append-only 的信箱文件**：

```
~/.cc2/.teams/<队名>/
  team.json              创建者与创建时间
  members/<角色>.json    名片: 账号 / 目录 / pid    <- team_members() 的数据源
  members/<角色>.seq     该角色发出去的消息计数 (只有它自己写, 所以不用锁)
  members/<角色>.read    已投递进会话的字节偏移
  inbox/<角色>.jsonl     别人 append, 本人 tail
  shared/                共享暂存区
```

发消息 = 追加一行 JSON，收消息 = tail 自己的信箱。这个数据结构顺手消掉了一堆特殊情况：

| 情况 | 换成 socket 就要处理 | 信箱文件 |
|---|---|---|
| 对方还没启动 | 消息丢了 | 躺在信箱里，它上线自己读 |
| 对方崩了 | EPIPE / 清残留 sock | 无事发生 |
| 想看聊了啥 | 抓包 | `cc2 team log` 就是把信箱并起来排个序 |
| socket 路径 104 字节上限 | 要哈希绕开 | 不存在 |

```mermaid
flowchart LR
    A["会话A · 后台<br/>cc2 1 team soc 后台"] -->|team_send| IB[("inbox/前端.jsonl")]
    IB -->|monitor tail| B["会话B · 前端<br/>cc2 2 team soc 前端"]
    B -->|team_send| IA[("inbox/后台.jsonl")]
    IA -->|monitor tail| A
    A <--> SH[("shared/")]
    B <--> SH
```

投递机制和网关完全一样：插件里放一个 monitor 跑 `cc2 team stream`，它每打一行 stdout，Claude Code 就把那行当事件推进会话。**网关和队伍共用同一个插件目录**——`claude` 的 `--settings` 只能给一个，而免确认的权限就在里面，各写各的话后写的会把前一份顶掉。

### 别让两个 Agent 互相客气

这是 team 和网关最大的区别：**网关那头坐着人，人是天然的限流器**。换成两个 Agent，一句"收到，谢谢"就能让双方无限对发，每条消息还都会打断对方手上的活。

所以：

- 会话技能里明确写死**不许回执**：不需要回答就继续干自己的，沉默才是正确的回复。
- 每条协作链带跳数，默认 **12 跳**封顶（`CMA_TEAM_MAX_HOP`）。超了 `team_send` 直接拒发，并往**队长**信箱塞一条"你们在原地打转，去叫人类"。
- 跳数不用模型自己记——**读自己信箱的最后一条就知道当前在第几跳**，服务端算好，模型只管发。
- 距上一条入站消息超过 10 分钟（`CMA_TEAM_CHAIN_WINDOW`）就当新话题另起一条链，免得人在终端里换了个题目继续干却被判超限。

队长走了就由**剩下最早入队的**顶上——惰性推举，所以没有"退出时交接"那条代码路径，也就没有"队长突然消失"这个特殊情况。

### 安全边界

- 队伍目录 0700，信箱文件 0600。**能写你信箱的人 = 能往你会话里塞指令的人**，所以它和账号库一样只对你自己开放。
- 队名和角色会变成文件名：拒绝 `/`、`\`、`..`、`.` 开头和控制字符，长度 64 字节封顶。中文角色名（`前端`）照常可用。
- `cc2 team rm` 只删 `~/.cc2/.teams/` 里的东西，且**有人在线就拒绝**。
- 队友的工作目录不会被 add-dir，跨仓库读写要人显式开。
- 队伍不碰凭证、不碰默认账号，任何一步失败都只影响这次启动。

## 独立 / 全局 两种模式

每个账号可在两种模式间切换。**凭证与登录态在两种模式下都完全独立**（keychain 按 `CLAUDE_CONFIG_DIR` 路径字符串 hash；而 `.claude.json`/`.credentials.json` 永不软链）：

- **[独立]**（默认）：`accounts/<name>` 是普通目录，配置/skills/plugins 都是这个账号自己的。
- **[全局]**：只把 **具体子项** 软链到 `~/.claude`，共享你精心配置的全局资产；`.claude.json`（登录身份）和 `.credentials.json`（凭证）留在账号自己目录里。

默认软链清单（环境变量 `CMA_GLOBAL_LINKS` 可增减）：

```
settings.json  CLAUDE.md  skills  plugins  commands  agents  sessions  projects  todos
```

> ⚠️ **为什么不整目录软链？** `.claude.json` 含 `oauthAccount`（登录身份），且它不在 `~/.claude/` 里而在 `~/.claude.json`。若整目录软链到 `~/.claude`，多个全局账号会共写同一个 `~/.claude/.claude.json` → **登录态互相覆盖 / 串号**。所以只软链无身份的资产，`.claude.json`/`.credentials.json` 由 `_cma_never_link` 强制排除，即便手动塞进清单也不会被软链。

切换语义（完全可逆）：

```mermaid
stateDiagram-v2
    [*] --> 独立: cc2 add name
    独立 --> 全局: cc2 link name<br/>(逐个子项: 账号自己的改名备份为 item.isolated,<br/>再软链全局同名项)
    全局 --> 独立: cc2 unlink name<br/>(只删指向全局的软链,<br/>再从 item.isolated 恢复)
    独立 --> 全局2: cc2 add name --global
    全局2: 全局
    note right of 全局
        .claude.json / .credentials.json 永不软链,
        各账号登录态独立, 绝不串号
    end note
```

## 安全保证（垫底）

- 本工具**仅在设置了 `CLAUDE_CONFIG_DIR` 时工作**，而默认账号凭证在 `Claude Code-credentials`（无后缀）这条谁都不去写的条目里——结构性隔离，不靠代码小心。
- 任何解析失败（未知账号、空账号池）一律 `unset CLAUDE_CONFIG_DIR` → 回落默认账号。
- 现有 `cc` / `ccr` / `ccl` / `cclr` 完全不受影响。
- `cc2 rm` 有护栏，只删 `accounts/` 内目录，绝不误删 `~/.claude`。
- `cc2 link` 逐个子项处理：账号自己的同名项先改名备份为 `<item>.isolated`，再软链全局同名项；`cc2 unlink` 只删指向全局的软链（`rm -f`，绝不 `rm -rf` 到目标），再从备份恢复。全程不复制/删除 `~/.claude` 内容。
- `.claude.json`（登录身份）与 `.credentials.json`（凭证）由内置 `neverLink` 清单强制排除，任何模式下都各账号独立，绝不串号。
- 启动通过 `syscall.Exec` 替换进程直接接管 claude；构造环境时清空第三方 `ANTHROPIC_*` / `CLAUDE_CODE_*` 变量，按需设/不设 `CLAUDE_CONFIG_DIR`，不污染调用者 shell。

### 网关侧

网关是一个能在你机器上跑命令的远程入口，所以这几条是硬的：

- **白名单强制**：只有 `allowed` 列表里的 chat 能驱动 Claude，其余消息连 claude 都不会启动，只记一行日志。白名单为空的网关会被启动流程拒绝。
- **凭证 0600**，存在 `~/.cc2/.gateways/<网关>.json`；WhatsApp 的设备会话在同目录 `whatsapp.db`。`cc2 gw logout ws` 会把它一并删掉。
- **登录失败不留痕**：活体校验没过就直接退出，不会把坏凭证写进盘。
- **接入失败不降级**：网关未登录 / 失效 / 白名单为空 / 守护进程起不来，一律 `die`，不会"悄悄没接上"就把 claude 起起来。
- `--remote-control` 绝不会传给 headless 的网关会话；`skip` 开关照旧按账号生效。
- 出站文件只认 markdown 图片语法 + 白名单后缀，挡住 `![](~/.ssh/id_rsa)` 这类注入；单个 24MB 上限，一条回复最多 4 个。
- 入站附件落盘为 0600，文件名做过消毒（`../` 无法穿越出媒体目录），7 天后自动清理。
- `full` 档会把**思考过程与工具结果**发进聊天记录，里面可能有你代码库的片段。发之前想清楚那个会话是不是只有你能看到——自问自答的 WhatsApp 是安全的，飞书群不是。

## 配置项（环境变量，可选）

| 变量 | 默认 | 说明 |
|---|---|---|
| `CMA_HOME` | `~/.cc2` | 账号数据根目录 |
| `CMA_GLOBAL_DIR` | `~/.claude` | [全局]模式软链的目标 |
| `CMA_GLOBAL_LINKS` | `settings.json CLAUDE.md skills plugins commands agents sessions projects todos` | [全局]模式软链的具体子项清单 |
| `CMA_CLAUDE_FLAGS` | 空 | 额外附加的启动参数（逃生阀）；`skip`/`rc` 请用 `cc2 set` 开关 |
| `CMA_GW_TIMEOUT` | `600`（秒） | 网关里单次 headless claude 调用的超时 |
| `CMA_GW_STEP_INTERVAL` | `4`（秒） | 过程消息攒批发送的间隔 |
| `CMA_GW_NO_PLUGIN` | 空 | 设了就不注入会话插件，聊天一律走独立 headless 会话 |
| `CMA_TEAM_MAX_HOP` | `12` | 一条协作链最多几跳，超了拒发并通知队长 |
| `CMA_TEAM_CHAIN_WINDOW` | `600`（秒） | 距上一条入站消息超过它就当新话题另起一条链 |
| `CMA_TEAM_POLL` | `1`（秒） | 队伍信箱的轮询间隔 |
| `CMA_TG_API` | `https://api.telegram.org` | Telegram Bot API 地址（自建 Bot API server 时用） |
| `https_proxy` / `ALL_PROXY` | — | 网关默认跟随；被内网中继挡住时用 `cc2 gw proxy <网关> direct` 绕开 |

## 备注

- `cc2 ls` 的"已登录"检测按 keychain 服务名（`sha256(dir)[:8]`）尽力探测，仅供展示，不影响启动。
- 卸载：`rm ~/.local/bin/cc2`，并删掉 `~/.bashrc` 里 `>>> claude-multi-acct` 标记块即可（备份见 `~/.bashrc.bak.cma*`）。
