# ChinaCPA 🇨🇳 国产大模型反代网关

> ⚠️ **本项目仅供个人学习研究使用**，请勿用于任何商业用途或违反各平台服务条款的场景。
>
> 本仓库为 [XingQiPan/ChinaCPA](https://github.com/XingQiPan/ChinaCPA) 的**个人持续演进版**（全平台函数调用、豆包/豆包工作全模型与静默自动签到、风控闸门退避、请求审计与桌面悬浮栏等深度增强），详见文末「参考」。
>
> 一站式纳管多家国产 AI 平台账号，自动签到攒积分、自动刷新额度、自动统计计费，一个统一网关同时兼容 **OpenAI Chat / OpenAI Responses (Codex) / Anthropic Messages (Claude Code)** 三大协议。

## 📊 支持平台一览

| 平台 | 登录纳管方式 | 额度体系 | 每日自动签到 |
|---|---|---|---|
| **WorkBuddy / CodeBuddy**（腾讯，国内 `codebuddy.cn` / 国际 `workbuddy.ai`） | OAuth 浏览器授权（双区独立卡片） / `refreshToken` 导入 | 积分制（资源包） | ✅ 每日签到 + 任务中心自动领奖 |
| **Trae**（字节 SOLO 通道，国内 / 国际） | PKCE 授权码自动回调 / `refreshToken` 导入 | `ide_credits` | ✅ 每日 `+200` 积分自动领取 |
| **豆包 / 豆包工作**（字节 `doubao.com` / `DoubaoWork` 互通） | **面板内嵌二维码扫码**（后台静默桌面票据绑定，零弹窗） / `Cookie` 导入 | **工作任务实时额度**（套餐 + 激励包）+ 图/视频日限额 | ✅ 每日 `+200` 额度全自动签到（含流水核验与 15 分钟异常自愈重试） |
| **Qoder**（阿里，国内 `qoder.com.cn` / 国际 `qoder.sh`） | 控制台 PAT 导入（国际版加前缀 `global:`） | `credits`（套餐 + 加购 + 组织） | ✅ 每日积分活动自动领取 |
| **千问办公**（阿里 QwenWork，`gateway.qwenwork.cn`） | 钉钉扫码授权（Device Flow） / `ory_rt_` 令牌导入 | 积分制（个人/企业池） | ☑ 确认型：每日积分自动确认（登录触发发放，当日自动复查） |
| **Qwen 通义千问**（`chat.qwen.ai`） | `邮箱:密码` 自动认证 / 网页完整 `Cookie` 导入 | 网页会话免费额度（本地日限计数） | —（无每日签到体系） |

---

## ✨ 核心特性

- **三大原生协议 + 全渠道工具调用（Tool Calling）**：
  - 原生支持 `POST /v1/chat/completions`（OpenAI SDK）、`POST /v1/responses`（Codex CLI）与 `POST /v1/messages`（Claude Code）；
  - 全渠道打通函数工具调用（含原生不支持 `tools` 字段的平台自动启用 XML `<tool_call>` 协议桥接与流式还原）。
- **豆包 & 豆包工作一体化增强**：
  - 面板内嵌高清二维码扫码登录，后台静默复用隔离桌面内核落盘 `BDTicket` 与 `LARK_SUITE_DPOP` 票据，全程零弹窗、不干扰前台客户端；
  - 完整暴露豆包工作台 20+ 模型（`doubao-2.1-pro`、`deepseek-v4.1-flash`、`glm-5.4`、`qwen-4-max`、`kimi-k3.1-pro` 等，附实时积分倍率标签与 `reasoning_effort` 推理强度路由）+ **Seedream 文生图** + **Seedance 文生视频**；
  - 实时同步工作任务剩余额度（如 `9.73K / 11.2K`）并执行每日 `+200` 额度自动签到。详见 [docs/doubao-architecture.md](docs/doubao-architecture.md)。
- **模型发布 · 多渠道路由与故障转移**：
  - 可视化将一个对外模型名挂载到跨平台多个上游渠道，支持「优先级故障转移」与「加权轮询均衡」、渠道内账号轮询、会话黏性及风控闸门自动退避切换；
  - 配置落盘 `data/models.json`，配置后 `/v1/models` 仅暴露已发布模型。
- **全自动调度与自愈巡检**：
  - 每日定时自动签到（默认 `9:00`、`21:00`），遇到上游临时异常每 15 分钟自动静默重试，直至今日领取成功；
  - 每 10 分钟自动刷新全账号配额并通过 SSE 实时推送到前端面板与桌面悬浮栏。
- **请求级审计与计费估算**：
  - 基于 `bbolt`（`data/usage/requests.db`）记录每次请求的模型、渠道、账号实例、Token 消耗、耗时与人民币折算成本，支持按时间窗口多维检索聚合。
- **Pulse 风格桌面悬浮栏（`rail-rs/`）**：
  - Rust + Direct2D 原生渲染的 Windows 屏幕边缘悬浮监视条，实时展示各平台剩余额度比例与健康状态。

---

## 🚀 快速开始

```powershell
# 1. 编译网关主程序
go build -o chinacpa.exe ./cmd/chinacpa

# 2. 启动网关（首次运行若无 config.json 会自动生成示例配置）
.\chinacpa.exe -config config.json
# Windows 也可直接双击 start.bat（仅网关）或 start-all.bat（网关 + 桌面悬浮栏）

# 3. 访问管理面板
# 打开控制台提示的监听地址（如 http://127.0.0.1:8318/ 或默认 http://127.0.0.1:8313/），默认密码 123456
```

### 客户端接入示例

| 端点 | 协议 | 适用客户端 |
|---|---|---|
| `POST /v1/chat/completions` | OpenAI Chat Completions | OpenAI SDK / Cursor / Cherry Studio / 各类 Agent |
| `POST /v1/responses` | OpenAI Responses API | **Codex CLI** (`wire_api = "responses"`) |
| `POST /v1/messages` | Anthropic Messages | **Claude Code** (`ANTHROPIC_BASE_URL` + `ANTHROPIC_API_KEY`) |
| `POST /v1/images/generations` | OpenAI Images | Seedream 文生图 |
| `POST /api/v3/contents/generations/tasks` | 火山方舟 Ark 异步视频任务 | Seedance 文生视频（兼容 `POST /v1/videos`） |

**Codex CLI (`~/.codex/config.toml`)**：

```toml
model = "gpt-5.2-codex"
model_provider = "chinacpa"
wire_api = "responses"

[model_providers.chinacpa]
name = "ChinaCPA"
base_url = "http://127.0.0.1:8318/v1"
env_key = "CHINACPA_API_KEY"
```

**Claude Code**：

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:8318
export ANTHROPIC_API_KEY=<你的 api_key>
export ANTHROPIC_MODEL=trae:glm-5.2
```

**标准 OpenAI SDK / cURL**：

```bash
curl http://127.0.0.1:8318/v1/chat/completions \
  -H "Authorization: Bearer <你的 api_key>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "doubao:doubao-2.1-pro",
    "reasoning_effort": "high",
    "stream": true,
    "messages": [{"role":"user","content":"你好"}]
  }'
```

---

## 🤖 豆包 & 豆包工作（Doubao / DoubaoWork）专章

豆包与豆包工作账号、工作任务积分额度及每日 `+200` 签到权益完全互通：

1. **推荐接入方式（面板内嵌扫码）**：点击面板「添加账号 → 豆包 Doubao」，直接使用手机豆包 App（对话界面 → `＋` → 扫一扫）扫描面板内嵌二维码并在手机端点击确认。网关后台会静默完成桌面设备绑定、安全票据持久化（`data/doubao_profiles/<uid>`）、实时额度同步与自动签到，全程无任何弹窗干扰。
2. **Cookie 兜底导入**：也可在浏览器登录 `www.doubao.com` 后复制包含 `sessionid` 的 Cookie 或任意请求 `Copy as cURL` 粘贴导入。

### 常用模型列表（前缀 `doubao:`，亦可在「模型发布」中映射为任意对外名称）

| 模型 ID | 类别 | 说明 |
|---|---|---|
| `doubao-auto` / `doubao-chat` / `doubao-fast` / `doubao-expert` | 对话 / 任务 | 豆包自动路由、极速与专家思考挡位 |
| `doubao-2.1-pro` / `doubao-2.1-lite` | 工作任务主力 | 支持 `reasoning_effort`（`low` / `medium` / `high`）或 `-high` 后缀 |
| `deepseek-v4.1-flash` | 第三方旗舰 | 豆包工作台内置 DeepSeek V4.1 Flash |
| `glm-5.4` / `glm-5.3` / `glm-5.3-flash` | 第三方旗舰 | 豆包工作台内置智谱 GLM 系列 |
| `qwen-4-max` | 第三方旗舰 | 豆包工作台内置通义千问旗舰 |
| `kimi-k3.1-pro` / `kimi-k3.1-pro-fast` / `kimi-k3` | 第三方旗舰 | 豆包工作台内置 Kimi 系列 |
| `minimax-m2.7` | 第三方旗舰 | 豆包工作台内置 MiniMax 系列 |
| `seedream-5.0-flash` / `seedream-5.0-pro` / `seedream-4.5` / `seedream-4.0` | 文生图 | OpenAI `/v1/images/generations` 协议 |
| `seedance-2.5` / `seedance-2.0` / `seedance-2.0-pro` / `seedance-2.0-fast` | 文生视频 | 火山方舟异步任务协议（自动提取无水印原片） |

> 面板「各平台模型 · 计价倍率」页面支持一键刷新拉取上游最新上线模型及实时积分消耗倍率（如 `0.01x`、`0.65x`）。更多底层细节见 [docs/doubao-architecture.md](docs/doubao-architecture.md)。

---

## ⚙️ 配置文件（`config.json`）

```jsonc
{
  "listen": ":8318",                    // 监听地址（缺省 :8313）
  "api_key": "sk-xxx",                  // /v1 网关 Bearer / x-api-key 密钥（支持面板热更换）
  "panel_password": "123456",           // 管理面板登录密码
  "data_dir": "./data",                 // 凭证、状态、审计库与桌面隔离配置目录
  "schedule": {
    "checkin_hours": [9, 21],           // 每日定时签到时刻（未成功项每 15 分钟自动重试）
    "checkin_enabled": true,
    "tasks_enabled": true,              // WorkBuddy 任务中心自动领奖
    "quota_refresh_minutes": 10,        // 全账号配额自动刷新间隔（分钟）
    "token_refresh_hours": [3]          // Token 保活刷新时刻
  },
  "qwen": { "daily_request_limit": 2000 },
  "doubao": {
    "image_daily_limit": 50,            // 单账号每日生图上限（张）
    "video_daily_limit": 10             // 单账号每日生视频上限（条）
  },
  "model_aliases": {},                  // 可选模型别名映射
  "pricing": {
    "file": "",                         // 可选自定义单价表路径（缺省 data/pricing.json）
    "usd_cny": 7.1                      // 美元兑人民币汇率
  },
  "request_log_days": 90                // 请求审计数据库保留天数
}
```

---

## 📁 目录结构

```text
ChinaCPA/
├── cmd/
│   ├── chinacpa/               # 网关与管理面板主程序入口
│   ├── rail/                   # 旧版 Go 桌面悬浮栏源码（保留归档）
│   └── tools/                  # 离线维护小工具（requests.db 历史记录修复与补齐）
│       ├── filltotal/
│       ├── fixreqlog/
│       └── repairleft/
├── docs/
│   └── doubao-architecture.md  # 豆包 / 豆包工作协议、模型目录与静默自动签到架构说明
├── internal/
│   ├── client/                 # 上游工具与补丁辅助（Codex apply-patch 等）
│   ├── config/                 # 配置加载、校验与热保存
│   ├── gateway/                # OpenAI / Responses / Claude 三协议网关与多模态分发
│   ├── model/                  # 核心领域模型（账号、配额、模型、签到、会话）
│   ├── panel/                  # 管理后台 API、SSE 实时推送与单文件内嵌前端 (static/index.html)
│   ├── pool/                   # 多账号连接池、轮询均衡、会话黏性与风控退避
│   ├── provider/               # 上游服务商统一抽象与通用工具调用层
│   │   ├── doubao/             # 豆包 & 豆包工作（静默扫码、自动签到、实时额度、全模型、生图/生视频、工具调用）
│   │   ├── qoder/              # 阿里 Qoder（国内/国际 PAT、额度、对话）
│   │   ├── qwen/               # 通义千问网页版（自动登录、日限计数、对话）
│   │   ├── qwenwork/           # 千问办公（钉钉扫码、积分池、对话）
│   │   ├── trae/               # 字节 Trae（PKCE 回调、自动签到、SOLO 对话）
│   │   └── workbuddy/          # 腾讯 WorkBuddy / CodeBuddy（国内/国际 OAuth、签到、任务中心、对话）
│   ├── pubmodel/               # 发布模型路由、单价与渠道计数持久化
│   ├── registry/               # 模型注册表类型垫片
│   ├── reqlog/                 # 基于 bbolt 的请求级审计日志与多维统计
│   ├── scheduler/              # 定时任务调度器（签到巡检、15m 重试、配额同步、保活）
│   ├── signature/              # Claude / 多模型思维链签名校验与清洗
│   ├── store/                  # 账号凭证、配额快照与签到状态原子持久化
│   ├── thinking/               # 思考链预算与推理参数转换
│   ├── translator/             # 跨协议请求/流式响应无损翻译器
│   ├── usage/                  # 每日 JSONL 用量统计与人民币成本核算
│   └── util/                   # 公共 Schema 清洗与辅助工具
├── rail-rs/                    # 现役 Rust + Direct2D 桌面边缘悬浮监视栏
├── data/                       # 运行时数据目录（Git 忽略，请妥善保管）
│   ├── accounts/               # 各平台纳管账号凭证 (*.json)
│   ├── doubao_profiles/        # 豆包静默桌面内核隔离配置与 BDTicket 安全票据目录
│   ├── usage/                  # 每日用量 (usage-YYYYMMDD.jsonl) 与请求审计库 (requests.db)
│   ├── channel_stats.json      # 发布渠道调用统计
│   ├── models.json             # 发布模型与渠道路由配置
│   └── state.json              # 配额快照、签到记录与跨日计数器
├── start.bat                   # Windows 一键编译并启动网关
├── start-rail.bat              # Windows 一键编译并启动 Rust 悬浮栏
└── start-all.bat               # Windows 同时启动网关与桌面悬浮栏
```

---

## 🔌 HTTP 接口速查

### 网关接口（`Authorization: Bearer <api_key>` 或 `x-api-key`）

| 路由 | 说明 |
|---|---|
| `GET /v1/models` | 模型列表（已配置发布模型时仅返回发布模型） |
| `POST /v1/chat/completions` | OpenAI Chat Completions（流式 / 非流式 / 工具调用） |
| `POST /v1/responses` | OpenAI Responses API（Codex CLI 专用） |
| `POST /v1/messages` | Anthropic Messages API（Claude Code 专用） |
| `POST /v1/images/generations` | 文生图（兼容 `/api/v3/images/generations`） |
| `POST /api/v3/contents/generations/tasks` | 创建异步生视频任务（兼容 `POST /v1/videos`） |
| `GET /api/v3/contents/generations/tasks/{id}` | 查询异步生视频任务状态与无水印视频地址 |

### 面板管理接口（Cookie 会话鉴权）

| 路由 | 说明 |
|---|---|
| `POST /api/auth` | 面板密码登录 |
| `GET /api/overview` | 仪表板总览（账号池、配额、用量、折算成本） |
| `GET /api/stream/events` | 面板实时事件流（SSE） |
| `GET /api/models?refresh=1` | 各平台原始模型目录与积分倍率（`refresh=1` 强制重拉上游） |
| `POST /api/login/start` / `GET /api/login/poll` | 发起扫码/OAuth 登录与状态轮询 |
| `GET /doubao/qrlogin` / `img` / `status` | 豆包内嵌二维码渲染与状态页 |
| `GET /trae/callback` / `GET /authorize` | Trae PKCE 授权自动回调 |
| `POST /api/import` | 粘贴凭证导入账号 |
| `POST /api/accounts/action` | 单账号操作（`checkin` / `quota` / `refresh_token` / `toggle` / `resume`） |
| `POST /api/checkin_all` / `POST /api/refresh_all_quotas` | 全账号一键签到巡检 / 全量配额同步 |
| `GET/POST /api/publish` | 读写发布模型与多渠道路由配置 |
| `GET /api/requests` / `GET /api/live` / `GET /api/usage` | 请求审计检索、实时负载与历史用量统计 |
| `GET/POST /api/settings` | 面板修改运行参数与网关密钥热更换 |

---

## 🙏 致谢与参考

本仓库基于 [XingQiPan/ChinaCPA](https://github.com/XingQiPan/ChinaCPA) 持续演进改造，上游协议参考与灵感致谢：

- [linguo2625469/workbuddy2api-panel](https://github.com/linguo2625469/workbuddy2api-panel)（WorkBuddy 协议参考）
- [connectedGraph/trae2api-web](https://github.com/connectedGraph/trae2api-web)（Trae SOLO 通道参考）
- [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)（跨协议翻译器与 Qwen 参考）
- [ardeyouxipianyi/workbuddy2api-hub](https://github.com/ardeyouxipianyi/workbuddy2api-hub)（计价与用量聚合思路）
- [qunqin24/Pulse](https://github.com/qunqin24/Pulse)（`rail-rs/` 桌面边缘悬浮监视器交互灵感）

## License

MIT
