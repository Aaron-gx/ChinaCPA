# 豆包 & 豆包工作（Doubao / DoubaoWork）协议与全自动签到架构说明

本文档记录 `internal/provider/doubao` 模块的完整逆向结论、多端互通关系、全模型目录反代机制以及零弹窗静默扫码与全自动签到架构。

---

## 1. 多端同源互通关系

豆包网页端、豆包 PC 桌面端与豆包工作（DoubaoWork）桌面端共用同一套字节跳动 Passport 账号体系、会话空间与「工作任务积分额度池」：

| 客户端形态 | `aid` (`real_aid`) | 客户端 UA 标识 | 安全票据云控 (`session_guard_config`) | 说明 |
|---|---|---|---|---|
| 豆包网页版 (`www.doubao.com`) | `497858` | 标准 Chrome UA | 仅 Web TicketGuard 公钥头 | 纯网页扫码易触发新设备二次验证 (`2046`)，且无桌面端 `BDTicket` 票据 |
| 豆包桌面端 (`Doubao.exe`) | `582478` | `SamanthaDoubao/<ver>` | `enable: true`（加载 `bdticket.dll`） | 签发 `BDTicket` (`tssign`) + `LARK_SUITE_DPOP` 票据 |
| 豆包工作 (`DoubaoWork.exe`) | `1044603` | `SamanthaDoubaoWork/<ver>` | 共享桌面会话与工作任务全系模型 | 暴露完整工作任务模型目录与实时积分倍率 |

---

## 2. 静默内嵌扫码与全自动签到链路

### 2.1 为什么纯 HTTP 请求无法完成新签到 (`710010702`)
1. 纯 HTTP 调用字节 Passport `/passport/web/check_qrconnect/` 在新设备环境会触发 `error_code=2046` 风控拦截。
2. 豆包桌面端每日 `+200 额度` 签到接口 `POST /alice/ug/campaign/landing/checkin` 依赖原生客户端会话环境（硬件级 `device_id`、`bdticket.dll` 落盘的 `BDTicketData` 签名票据、`liblark` 注入的 `LARK_SUITE_ACCESS_TOKEN` / `LARK_SUITE_DPOP` 以及前端 `rT.tp` 生成的 `a_bogus` 参数）。
3. 注意：若给原生客户端传入 `--headless=new`，Chromium 会跳过桌面版 `ChromeBrowserMainParts` 初始化，导致 `bdticket.dll` 与 `liblark` 均不加载。

### 2.2 零弹窗静默桌面引擎实现（`cdp_login.go` & `cdp_checkin.go`）
1. **内核自动发现**：优先发现本机安装的 `Doubao.exe`（`aid=582478`）或 `DoubaoWork.exe`（`aid=1044603`），未安装时回退本机 Chrome / Edge。
2. **零打扰后台启动**：采用 `--no-startup-window --window-position=-32000,-32000 --no-proxy-server` 配合 Windows `SysProcAttr{HideWindow: true}` 启动——既完整运行 `ChromeBrowserMainParts` 加载 `bdticket.dll` 与 `liblark`，又保证桌面**零窗口、零模拟器、零任务栏图标闪烁**。
3. **配置完全隔离**：每个纳管账号使用独立配置目录 `data/doubao_profiles/<uid>`（绝对路径），与用户前台正在运行的豆包 / 豆包工作客户端完全隔离、互不抢锁。
4. **内嵌二维码渲染**：等待 `bdticket\BDTicketData` 就绪后唤起原生登录视图，通过 CDP `Page.captureScreenshot`（`captureBeyondViewport: true`）裁切高清二维码直接内嵌到 ChinaCPA 面板展示。
5. **定时签到与流水同步（与其他渠道统一窗口、零后台子进程开销）**：
   - 登录确认瞬间及每日定时巡检窗口（默认 `9:00`、`21:00`）时，纯 HTTP 轻量检查激励流水 `/alice/ug/campaign/quota/records/`、活动详情 `/alice/ug/campaign/v3/detail/` 并提交签到，每个时间窗口仅执行一次，不在后台拉起浏览器子进程或做 15 分钟高频重试。

---

## 3. 工作任务实时额度与多模态配额

- **工作任务实时额度**（`doubao.go` `fetchWorkQuota`）：
  - 首选 `POST /alice/commerce/sale/subscription/quota/summary/`，请求体必须为 `{"product_line":"membership"}`（空对象 `{}` 不返回套餐汇总），解析 `quota_remaining_amount`（剩余额度，如 `9,730`）、`quota_blance_usage`（套餐额度 + 活动赠送额度总额与已用）及 `incentive_quota_section.entitlement_count`（权益包数）；
  - 次选 `POST /alice/commerce/sale/subscription/quota_balance/detail/` 与 `/commerce/benefit_supply/credit/get_credit_num_optional_tasks`。
- **多模态日限额审计**（`quota.go`）：
  - 图片（Seedream）按张、视频（Seedance）按条、对话按次本地原子计数并落盘 `data/state.json`，跨日自动归零，达限自动切换池内下一豆包账号。

---

## 4. 全系模型目录、超多 MCP 工具压缩与多轮对话桥接

- **动态目录同步**（`catalog.go`）：自动拉取 `POST /alice/slot/action_bar_v3/brief_list` 合并内置目录，支持豆包工作台全系模型（`doubao-auto`、`doubao-2.1-pro`、`doubao-2.1-lite`、`deepseek-v4.1-flash`、`glm-5.4`、`glm-5.3`、`glm-5.3-flash`、`qwen-4-max`、`kimi-k3.1-pro`、`kimi-k3.1-pro-highspeed`、`kimi-k3`、`minimax-m4` 等）及实时积分消耗倍率展示，并支持 OpenAI `reasoning_effort`（`low` / `medium` / `high` / `xhigh` / `max`）与 Anthropic `thinking` / `output_config.effort` 自动映射。
- **同会话多轮增量续接（1 个客户端会话 = 1 个豆包会话）**（`doubao.go` & `protocol.go` & `tools.go`）：
  - 完整对齐豆包工作客户端 `uplink.ts`（`biz.pak rid=2712`）：首轮新建会话（`local_conversation_id="local_..."`、`conversation_id=""`、`need_create_conversation=true`）并注入一次 `System` 与 `<tools>` 定义；
  - 从第 2 轮起自动命中同对话 `sessionKey -> conversation_id` 映射，以 `local_conversation_id=""`、`conversation_id=<上游会话ID>`、`need_create_conversation=false`、`last_section_id`、`last_message_index` 在**同一个豆包会话内**仅追加本轮新增提问或 `tool_result`（不再每轮在侧边栏新建独立会话，大幅降低单轮负载并避免触发 `710022004` 高频新建会话风控）；
  - 当历史被客户端回退重写或原会话在侧边栏被删除时，自动无感回退新建会话并补全上下文。
- **单次提交字符上限与超多 MCP 工具分层压缩**（`tools.go`）：
  - 豆包 `POST /chat/completion` 对单次提交总字符数有硬上限 **`262,144` Unicode 字符（`256 KiB` runes）**，超出将立即返回 `STREAM_ERROR: {"error_code":710020202,"error_msg":"common invalid param"}`。
  - 当 ZCode / Claude Code 等客户端同时挂载多个 MCP 服务（如 300+ 工具、原始 JSON Schema 超 400KB）时，`renderToolInstructionForMessages` 自动启用分层压缩：对活跃工具、内置编码工具与用户提问命中的工具保留核心描述与字段说明，对长尾 MCP 目录工具精简为「完整工具名 + 首句摘要 + 参数名/类型/必填契约」，将 400KB+ Schema 收敛至 ~40K 字符内，保证 100% 工具可发现、可调用。
  - 多轮长对话（`fitPromptBudget`）按 `240,000` 字符安全水位自动保护：中途注入的 `system` / `developer` 提醒严格保留在对应时间线位置；超出预算时优先折叠早期历史大体积工具输出，其次保留首轮目标锚点与最新多轮上下文，彻底根治多轮累积触发 `710020202`。
  - **客户端系统模板防误杀**（`sanitizeAgentSystemBoilerplate`）：Claude Code / ZCode 默认在 `system` 中注入含 `C2 frameworks`、`exploit development`、`DoS attacks` 等英文安全免责声明段，合并进豆包用户消息后在多轮工具调用叠加时易被豆包反越狱审核误判拦截（返回“涉嫌违反豆包使用规范”）；桥接层自动将该固定模板段等价替换为合规安全声明，不改动任何用户业务指令。
- **非阻塞实时 `<tool_call>` 流式解析与 Token 计量**（`tools.go` & `doubao.go`）：
  - `toolStreamFilter` 采用前缀状态机识别 `<tool_call>...</tool_call>`：普通代码与数学表达式中的 `<`（如 `i < n`、`<div>`、`Vec<T>`）确认非标签前缀后立即实时透传，绝不冻结流式输出；同时在多轮模式下自动剥离偶发回显的开头 `Assistant:` 标签。
  - 流式结束帧与非流式响应均附带标准 OpenAI `usage`（`prompt_tokens` / `completion_tokens` / `total_tokens`），供网关请求日志落账与客户端上下文窗口计量。

---

## 5. 模块文件职责速览

| 文件 | 职责 |
|---|---|
| `doubao.go` | Provider 主入口、HTTP 连接池与 `EOF` 自动重连、登录态双重校验、工作任务额度汇总 |
| `catalog.go` | 豆包 / 豆包工作全系模型目录、`brief_list` 动态倍率拉取、`reasoning_effort` 映射 |
| `cdp_login.go` | 本机豆包内核发现、零弹窗静默扫码、`BDTicket` 就绪探测、高清二维码截取与配置目录持久化 |
| `cdp_checkin.go` | 静默桌面会话自动签到（多视图 DOM 点击 + 内建 `rT.tp` 原生 `a_bogus` 调用） |
| `checkin.go` | 签到编排、今日激励流水核验（`quota/records/` & `v3/detail/`）、异常分类提示 |
| `qrlogin.go` | 扫码会话状态机、65 秒二维码无缝续期、纯 HTTP Passport 兜底链路 |
| `device.go` | 字节设备注册协议（`/service/2/device_register/`）与设备元数据管理 |
| `protocol.go` | 对话提交 + 轮询链（`/chat/completion` + `/im/chain/single`）请求构造与响应解析 |
| `mediagen.go` | Seedream 文生图（OpenAI Images）与 Seedance 文生视频（火山方舟 Ark 异步任务） |
| `tools.go` | OpenAI / Claude `tools` 函数调用的提示词注入与 `<tool_call>` 响应解析 |
| `quota.go` | 多模态图片/视频/对话每日原子计数与跨重启持久化 |
| `proc_windows.go` / `proc_other.go` | 跨平台子进程窗口隐藏属性封装 |
