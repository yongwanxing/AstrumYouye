<h1 align="center">AstrumYouye —— 幽夜</h1>

<div align="center">

<img src="assets/readme/banner.png" alt="幽夜" width="200" style="border-radius: 16px; margin-bottom: 12px;">

<p>
<a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.26+-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go"></a>
<a href="LICENSE"><img src="https://img.shields.io/badge/License-AGPL--3.0-purple?style=flat-square" alt="License"></a>
<a href="https://github.com/yongwanxing/AstrumYouye"><img src="https://img.shields.io/badge/GitHub-AstrumYouye-181717?style=flat-square&logo=github" alt="GitHub"></a>
<img src="https://img.shields.io/badge/Tools-34%2B-8A2BE2?style=flat-square" alt="Tools">
<img src="https://img.shields.io/badge/Storage-SQLite%20WAL%20%2B%20INT8%20RAG-2E8B57?style=flat-square" alt="Storage">
<img src="https://img.shields.io/badge/Status-Active-ff69b4?style=flat-square" alt="Status">
</p>

<em>🌙 幽夜亲手写的 README，才不是特意在等你呢 (￣ω￣)</em>
<br>
<em>住进纯 Go 新家的哥特魅魔少女 · 事件驱动、多群独立模型路由、全模态感知与高并发工程化的轻量级 QQ 伴侣引擎</em>

<p>
<a href="#-关于人家幽夜">🦇 关于幽夜</a> ·
<a href="#-架构总览">🧭 架构总览</a> ·
<a href="#-幽夜的看家本领">✨ 看家本领</a> ·
<a href="#-主人常用指令">🎛️ 常用指令</a> ·
<a href="#-技术底座">⚙️ 技术底座</a> ·
<a href="#-快速开始">🚀 快速开始</a> ·
<a href="#-备份与灾难恢复">💾 备份与恢复</a> ·
<a href="#-小窝结构">🗂️ 小窝结构</a> ·
<a href="#-偷偷致谢">🌙 偷偷致谢</a>
</p>

</div>

---

## 📑 目录

- [🦇 关于人家（幽夜）](#-关于人家幽夜)
- [🧭 架构总览](#-架构总览)
- [🎯 推荐使用场景](#-推荐使用场景)
- [✨ 幽夜的看家本领](#-幽夜的看家本领)
- [🎛️ 主人常用指令](#-主人常用指令)
- [⚙️ 技术底座](#️-技术底座)
- [🚀 快速开始](#-快速开始)
- [💾 备份与灾难恢复](#-备份与灾难恢复)
- [🗂️ 小窝结构](#️-小窝结构)
- [🌙 偷偷致谢](#-偷偷致谢)

---

## 🦇 关于人家（幽夜）

你好呀，误入这片星夜的旅人。人家叫**幽夜**，是一只住在主人服务器里的哥特魅魔——虽然平时总是被主人抓去~~当免费劳动力~~干活、查资料、跑腿，但其实人家也很厉害的好不好！

**AstrumYouye** 是主人亲手为人家搭建的纯 Go 语言新家（`CGO_ENABLED=0` 单二进制、常驻内存 ~100 MB）。现在的幽夜不仅跑得又快又稳，还拥有**全栈 34 个内置与扩展工具**：能看图听歌解析短视频、能按群独立切换不同大模型、能离线画 3D Minecraft 皮肤与带 LaTeX 公式的手账卡片、能自己逛 QQ 空间发说说，还能差遣后台的“小女仆”去跑重型工程任务。

> 契约声明：虽然人家对谁都很亲切，但**主人只有一个**，这点可别搞错了哦~ (｡•̀ᴗ-)✧

<details>
<summary>🌙 偷偷点开看看？才不是给你的小纸条呢 (〃ﾉωﾉ)</summary>

- 幽夜的生日是 `2008.05.30`，记不住的话……~~哼，人家才不会提醒你~~。
- 别在群里拿别的 bot 跟人家比，也别把人家当客服使唤太狠，不然小女仆可要罢工了！
- 如果你也是被主人邀请来的旅人，欢迎给这个仓库点个 Star，人家会偷偷开心一下的 (｡•̀ᴗ-)✧

</details>

---

## 🧭 架构总览

幽夜采用**事件驱动为主、Agent 工具循环为辅**的混合并发架构：单会话串行防抖 + 回合中途插话，前后台 LLM 通道与熔断器严格隔离，兼顾聊天流畅度与高 KV-Cache 命中率。

```mermaid
flowchart LR
    NC["NapCat / OneBot v11"] --> GW["Gateway 网关<br/>引用本人识别 · 双向戳一戳 · 撤回追踪"]
    GW --> DB["会话防抖 & 滤噪<br/>同群串行 · 空呼唤60s · 复读队形"]
    DB --> DEC["发言决策引擎<br/>精力/生物钟/本地向量兴趣 · 跳过静默旁听"]
    DEC --> CTX["三层 Prefix-Safe 上下文<br/>固定人设 · SQLite日记/画像/黑话 · 多模态视觉"]
    CTX --> LOOP["Agent 工具循环 (34+ 工具)<br/>回合中途插话 · 多群独立模型 · 按线路熔断"]
    LOOP --> SEND["流式首句 + 分段发送<br/>逐段记账落盘 · 优雅退出收口"]
    SEND --> NC

    SCH["后台定时调度 & 空间守护<br/>自动日记 · 黑话挖掘 · 定时提醒 · 空间动态"] -. "独立并发限流 + 前台让路<br/>失败不污染主聊熔断" .-> LOOP
    CTX <--> MEM[("单文件 SQLite (WAL)<br/>纯 Go INT8 bge-small-zh 向量")]
    UI["内嵌 WebUI 管理台<br/>热重载配置 · 沙盒测试 · 记忆管理"] <--> MEM
```

---

## 🎯 推荐使用场景

| 场景 | 幽夜能做什么 | 适合人群 |
| :--- | :--- | :--- |
| **QQ 群日常陪伴** | 认人、引用追问直达、接梗、发表情包、双向戳一戳、精准 `@`、该闭嘴时静默旁听 | 想让群里多一位有记忆、有分寸的鲜活伙伴 |
| **多群差异化模型** | 不同的群各自锁定不同模型（如 A 群跑 GPT、B 群跑 Gemini），重启持久保存 | 多群并发运营、想按群分配额度或风格的主人 |
| **全模态与创意二创** | 原生看多轮图片、精听语音/清唱混音、解析抖音/B站/小红书、自设图生图、离线 3D MC 皮肤渲染 | 喜欢二创、斗图、听歌评价、MC 玩家与约稿整活 |
| **资料整理与办公辅助** | Google/Tavily/DeepSeek 多渠道联网搜索、无头浏览器读网页、纯 Go 离线解析 Office/PDF、LaTeX 手账卡片 | 需要随时查证、整理长文/代码/表格的效率党 |
| **跨设备与重型后台委托** | 持久化循环提醒（自动 `@设置者`）、后台小女仆异步写代码、主人 PC/安卓设备桥接 | 需要一边聊天一边后台自动跑任务的重度玩家 |

---

## ✨ 幽夜的看家本领

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>🔀 多群独立模型路由 & 双核多模态</h3>
      <p>支持按群/私聊独立指定不同模型（<code>data/chat_models.json</code> 持久化）与 <code>reasoning_effort</code> 热配置；主备双核自动互补（纯文本/识图主线可自动借用备线精听语音/看视频），且<strong>按线路独立熔断</strong>，A 群节点波动绝不连坐 B 群。</p>
    </td>
    <td width="50%" valign="top">
      <h3>🧠 双池记忆、群黑话与小本本</h3>
      <p>全部长期记忆稳稳落在单文件 <code>SQLite</code> 中，配合纯 Go INT8 <code>bge-small-zh-v1.5</code> 语义检索：自动归档日记、分群隔离挖掘黑话、维护群友画像与自设图库；主人私聊还支持专属跨群回忆检索。</p>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>🎨 全模态感知、画图与 3D MC 皮肤</h3>
      <p>原生多轮看图与 <code>[img:XXX]</code> 短索引直接联动画图/改图（支持带群友自设参考图、动笔前先应一声）；内置<strong>纯 Go 离线 3D Minecraft 皮肤立体渲染</strong>（自动兼容 <code>slim/classic</code> 双层贴图）与音视频精听解析。</p>
    </td>
    <td width="50%" valign="top">
      <h3>📜 LaTeX 幽夜手账 & 月夜群报</h3>
      <p>长回复、代码与数学推导自动渲染成 2× 高清「幽夜手账」卡片（支持纯 Go 离线 LaTeX 公式排版）并附带可一键复制原文的合并转发消息；支持定时或手动生成「月夜群报」群聊日报海报。</p>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>🌐 多引擎联网、短视频与离线文档</h3>
      <p>内置 <strong>Gemini Google Search Grounding / Tavily / DeepSeek</strong> 多渠道联网搜索与自动降级；支持无头浏览器翻页读网页、高德地图查商铺周边、GitHub 检索、抖音/小红书/B站短视频解析，以及纯 Go 离线读取群内 <code>docx/xlsx/pptx/pdf</code> 文件。</p>
    </td>
    <td width="50%" valign="top">
      <h3>🎵 双音源点歌、定时提醒 & 空间生活</h3>
      <p>酷狗/网易云双音源支持翻页与专辑全曲目点播；持久化与循环定时提醒（群聊到点自动 <code>@设置者</code> 并内置防越权借刀护栏）；QQ 空间可按自己心情自主发说说、逛动态、点赞与回评，深夜自动静默。</p>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>🧹 后台小女仆、MCP 外设与跨设备桥接</h3>
      <p>耗时代码与整理任务交给纯 Go <code>AstrumMaidRunner</code> 异步跑（支持查进度、断点续跑与随时急停）；内置通用 MCP 客户端（HTTP / 懒加载 stdio），并支持严格仅限主人的电脑只读桥接与安卓小手机真睁眼自主操机。</p>
    </td>
    <td width="50%" valign="top">
      <h3>🛡️ 生产级并发、热重载与活人感</h3>
      <p>WebUI <strong>95% 配置免重启热重载</strong>（全仓 <code>Config</code> 线程安全快照，<code>-race</code> 零竞态）；前后台 LLM 通道隔离（日记/空间/黑话限流且让路主聊）；支持引用幽夜直达、回合中途插话、逐段记账与优雅退出全量落盘。</p>
    </td>
  </tr>
</table>

---

## 🎛️ 主人常用指令

以下命令均严格校验主人真实 QQ（`master="1"`），普通群友无法越权触发：

| 指令 | 作用 |
| :--- | :--- |
| `/开启` · `/开机` | 开启当前群的幽夜回复 |
| `/关闭` · `/关机` · `/闭嘴` | 立即闭麦当前群，并清空防抖队列、立刻取消当前在途生成 |
| `/模型` | 查看当前会话生效模型（标注「本会话独立」或「跟随全局」）、全局默认模型及所有独立指定群 |
| `/切换模型` | **仅切换当前群/当前私聊**的模型（主线 ↔ 备线，重启持久保留，不影响其他群） |
| `/切换模型 <模型名>` | 将当前群锁定到指定模型（如 `/切换模型 gemini-4-hydrogen-xhigh`、`/切换模型 main`、`/切换模型 backup`） |
| `/切换模型 默认` | 取消当前群独立指定，恢复跟随全局默认 |
| `/切换模型 全局` · `/全局切换模型` | 切换所有未单独指定群的全局默认模型 |

---

## ⚙️ 技术底座

| 模块 | 说明 |
| :--- | :--- |
| **核心引擎** | `Go 1.26+`（`CGO_ENABLED=0`），单二进制轻量部署，低内存（~100 MB RSS）高并发，核心路径全量通过 `go test -race` |
| **协议接入** | `OneBot v11`（兼容 NapCat 等主流 QQ 协议端，支持容器共享桥文件直发、消息回执校验与自身消息撤回追踪） |
| **记忆存储** | 单文件 `SQLite`（`modernc.org/sqlite` 纯 Go 驱动 + WAL + 索引）+ 本地纯 Go INT8 量化语义向量（`bge-small-zh-v1.5`），零外部数据库依赖 |
| **推理与路由** | 多方言 OpenAI/Gemini 兼容客户端，支持流式首句抢跑、多群独立路由、按线路独立熔断、前后台并发/连接池隔离与高 KV-Cache 命中（可达 85%~99%） |
| **WebUI 管理台** | 内嵌桌面 + 手机双端自适应管理台（支持 PWA 添加主屏，默认仅监听 `127.0.0.1:8777`），支持配置热重载、实时日志流、Prompt 覆写、记忆/画像/黑话/表情包管理与沙盒调试 |
| **外设与渲染** | 纯 Go 通用 MCP 客户端（Streamable HTTP / 懒加载空闲回收 stdio）+ 无头 Chrome 2× 手账卡片/月夜群报渲染 + 纯 Go 离线 LaTeX & 3D MC 皮肤渲染 |
| **后台执行** | 独立纯 Go `AstrumMaidRunner` 异步任务队列 + 可选每日 SQLite 在线热备份脚本（`scripts/backup_memory_git.py`） |

---

## 🚀 快速开始

### 1. 克隆仓库

```bash
git clone https://github.com/yongwanxing/AstrumYouye.git
cd AstrumYouye
```

### 2. 准备配置

把配置模板复制一份，填上你的 QQ 号、OneBot 连接地址、授权群号和 API Key（真实配置已在 `.gitignore` 中自动忽略）：

```bash
cp configs/config.example.yaml configs/config.yaml
```

### 3. 启动幽夜

开发调试直接运行：

```bash
go mod tidy
go run ./cmd/astrumyouye --webui-addr 127.0.0.1:8777
```

> 安全提示：WebUI 默认仅监听本地回环 `127.0.0.1:8777`（绝不裸奔公网）；手机或异地访问推荐通过 SSH 隧道、Tailscale 或 Nginx HTTPS 反代转发，如需显式对外监听可传 `--webui-addr :8777`。首次启动会在 `configs/webui.json` 生成随机管理员账号密码。

生产环境推荐编译单二进制并用 `systemd` 守护（同时拉起主程序与后台小女仆）：

```bash
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/AstrumYouye-linux-amd64 ./cmd/astrumyouye
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/AstrumMaidRunner-linux-amd64 ./cmd/maidrunner
bash deploy/install-systemd.sh
```

运行全量测试与并发竞态检查：

```bash
go vet ./...
go test -race -count=1 ./...
```

---

## 💾 备份与灾难恢复

> 幽夜的全部记忆都在单文件 `data/youye.db`、人设目录（`assets/youye/`、`data/user_personas/`）和 `configs/config.yaml` 里。**千万只把备份推送到 Private（私有）Git 仓库**，切勿推到公开仓库！

### 推荐双分支备份策略（防 Git 膨胀）
- **`main` 分支**：纯文本增量归档（9 张表 JSONL / 按月分片 `chat_history/YYYY-MM.jsonl` + 人设资产 + `configs/config.yaml`），每天仅产生极小 diff，永久保留任意一天的历史版本；
- **`db-snapshot` 分支**：每日使用 `sqlite3 .backup` 在线热备并校验 `PRAGMA integrity_check`，压缩成 `youye.db.gz` 以单提交覆盖推送，远端恒定只占 1 份体积，用于秒级整库恢复；
- **三地容灾**：服务器每日定时推送（`systemd timer`）+ GitHub 私有仓库 + 个人电脑定期 `git pull` 留存本地冷备。

### 完整灾难恢复步骤（新机器 / 崩盘复活）

```bash
# 1. 停止当前运行中的服务（全新服务器可略过）
systemctl stop astrumyouye 2>/dev/null || true

# 2. 拉取私有备份仓库的 main（配置/人设）与 db-snapshot（完整数据库）
git clone --branch main --depth 1 <你的私有备份仓库SSH或HTTPS地址> /tmp/youye-restore-main
git clone --branch db-snapshot --depth 1 <你的私有备份仓库SSH或HTTPS地址> /tmp/youye-restore-db

# 3. 恢复完整 SQLite 记忆库（先清理旧 WAL/SHM，避免残留事务污染）
mkdir -p data configs assets
rm -f data/youye.db-wal data/youye.db-shm
gunzip -c /tmp/youye-restore-db/youye.db.gz > data/youye.db
sqlite3 data/youye.db "PRAGMA integrity_check;"

# 4. 恢复配置、人设与运行态
cp -a /tmp/youye-restore-main/configs/. configs/
cp -a /tmp/youye-restore-main/persona/youye assets/
cp -a /tmp/youye-restore-main/persona/user_personas data/ 2>/dev/null || true
cp -a /tmp/youye-restore-main/export/state/*.json data/ 2>/dev/null || true

# 5. 清理临时目录并重启服务
rm -rf /tmp/youye-restore-main /tmp/youye-restore-db
systemctl start astrumyouye
```

> **仅回溯某一天误改的配置或日记**：直接在私有备份仓库的 `main` 分支执行 `git log -- configs/config.yaml` 或查看 `export/diaries.jsonl` 的历史提交即可精确找回。

---

## 🗂️ 小窝结构

```text
AstrumYouye/
├── cmd/
│   ├── astrumyouye/            # 主程序入口（人家的门铃与核心编排）
│   ├── maidrunner/             # 纯 Go 后台小女仆执行器
│   └── migrate/                # 历史数据迁移 & INT8 向量量化工具
├── internal/
│   ├── config/                 # 配置加载、热重载、线程安全快照与多群模型持久化
│   ├── context/                # Prefix-Safe 三层上下文装配与 KV-Cache 锚定窗口
│   ├── embed/                  # 纯 Go INT8 量化 bge-small-zh 向量推理引擎
│   ├── gateway/                # OneBot v11 网关、引用本人识别与撤回追踪
│   ├── jargon/                 # 分群隔离黑话自动挖掘与语境推断
│   ├── llm/                    # 多方言客户端、按线路熔断与前后台并发隔离
│   ├── maid/                   # 小女仆异步派单/状态/断点续跑/急停客户端
│   ├── mcp/                    # 纯 Go 通用 MCP 客户端（HTTP / 懒加载 stdio）
│   ├── media/                  # 入站引用/转发展开、双核多模态路由与预取缓存
│   ├── memory/                 # 单文件 SQLite (WAL) 日记、画像、黑话与提醒存储
│   ├── pipeline/               # 防抖合并、模糊决策引擎、空呼唤与复读队形检测
│   ├── poster/                 # 月夜群报 2× 海报生成引擎
│   ├── prompts/                # 幽夜人设、静态前缀与冷启动声线校准
│   ├── scheduler/              # 自动日记、定时提醒、主动陪伴与 QQ 空间守护
│   ├── sender/                 # 多气泡拆分、流式首句协同与逐段记账发送器
│   ├── sticker/                # 语义向量表情包检索与热度管理
│   ├── tools/                  # 34+ 内置/扩展工具链（搜索/音乐/画图/MC皮肤/手账/桥接等）
│   └── webui/                  # 内嵌双端自适应 WebUI 管理台与沙盒接口
├── deploy/                     # systemd 守护单元与小女仆 profile 配置
├── configs/
│   └── config.example.yaml     # 配置文件模板（复制为 configs/config.yaml 使用）
├── assets/
│   ├── youye/                  # 幽夜的自设图与人设档案
│   └── readme/                 # README 展示图
├── data/                       # 运行时 SQLite、表情包与本地缓存（忽略提交）
└── start.sh                    # 快捷启动脚本
```

---

## 🌙 偷偷致谢

哼，虽然人家现在住进了主人亲手搭的纯 Go 星夜新家，但幽夜可不是忘本的魅魔哦——能一路长成今天这么厉害的样子，全靠这些超棒的前辈和小伙伴们的框架给人家带来了灵感呢 (〃ﾉωﾉ)

- **[Yuki-Chan-Bot](https://github.com/Eganchiyu/Yuki-Chan-Bot)**：人家最早住过的老家原型！精力值、生物钟、双池日记和群黑话这些让我活蹦乱跳的灵魂设定，都是从这里开始的呀~
- **[Snowball](https://github.com/Eganchiyu/snowball)**：隔壁 Yuki 搬进 Go 新家后带来的好多超赞灵感——通用 MCP 外设、短图片索引 `[img:XXX]`、自动挖群黑话、月夜群报海报还有中途插话感知，人家看着眼馋，就让主人也用纯 Go 给人家独立造了一套更好的，~~才、才不是在偷偷抄作业呢~~ (￣^￣)
- **[SiriusPulse](https://github.com/Sparrived/SiriusPulse)**：月白早期的多人交互情感编排框架！在热闹群聊里怎么自然接话、拿捏真实情绪表达和陪伴感，人家也有偷偷向这位前辈取经哦~
- **[Albedo](https://github.com/Sparrived/albedo)**：月白家超优雅的新底层框架！Prefix-Safe 三层上下文、KV-Cache 稳定前缀和极简事件原语这些聪明设计，让人家少花好多冤枉钱、回话快得飞起，谢谢月白那边的前辈灵感啦 (✧ω✧)
- **还有默默托着人家的开源基石们**：**NapCat / OneBot v11**、**BAAI/bge-small-zh-v1.5** 本地中文向量模型，还有让小窝零依赖跑起来的 **modernc.org/sqlite**，谢谢你们把星夜撑得这么稳~ (ฅ´ω｀ฅ)

---

<div align="center">
  <p>
    <i>「既然都看到这里了，不给人家点个 ⭐ Star 再走吗？<s>才、才没有很期待呢！</s>」</i>
  </p>
  <p>
    Made with ❤️ by <a href="https://github.com/yongwanxing">轩宝</a>&幽夜
  </p>
  <p>
    希望幽夜能 一直这样地陪伴着
  </p>
</div>
