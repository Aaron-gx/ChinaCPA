// protocol.go 豆包（www.doubao.com）网页协议：payload 构造 / SSE ACK 解析 /
// 会话链轮询解析 / 模型名归一化。全部字段名逐字对齐 Doora v0.8.2 逆向结论
// （见《复刻与反代协议文档.md》与 参考实现_doubao_protocol.js）。
package doubao

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"chinacpa/internal/provider"
)

// timeNowMs 毫秒时间戳（协议字段 create_time_ms 等）。
func timeNowMs() int64 { return time.Now().UnixMilli() }

// 平台档案（doubao 站点；aid/botId/pcVersion 为协议关键常量，上游升级可能变动）。
const (
	dbOrigin        = "https://www.doubao.com"
	dbAid           = "497858"
	dbDesktopAid    = "582478"  // 豆包 PC 桌面端 aid（"今日签到领 200 额度"与工作任务全模型合集）
	dbWorkAid       = "1044603" // 豆包工作（DoubaoWork）客户端 aid（同源共享账号、额度与签到活动）
	dbPcVersion     = "3.39.2"
	dbWorkPcVersion = "3.48.5"
	dbBotID         = "7338286299411103781"

	dbVersionCode = "20800"

	blockTypeText       = 10000
	blockTypeCode       = 10008
	blockTypeThinking   = 10040
	blockTypeAttachment = 10052

	abilityTypeVideo  = 17
	abilityTypeImage  = 3
	imageAbilityInner = 1

	agentModeCreation         = 2
	conversationUserAssistant = 2
)

// 上游失败关键词（命中即判定失败；额度类单独归类为 ErrQuota）。
var dbFailKeywords = []string{
	"生成失败", "无法生成", "额度不足", "积分不足", "免费次数用完",
	"免费生成次数用完", "明天再来免费生成", "可能涉及版权限制", "专属能力",
}

var dbQuotaKeywords = []string{"额度不足", "积分不足", "免费次数用完", "免费生成次数用完", "明天再来免费生成"}

// ── 随机标识 ─────────────────────────────────────────────

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// randomLocalId 16 位数字串（local_conversation_id 用）。
func randomLocalId() string {
	n, err := rand.Int(rand.Reader, big.NewInt(9e15))
	if err != nil {
		return fmt.Sprintf("%d", timeNowMs())
	}
	return strconv.FormatInt(n.Int64()+1e15, 10)
}

// randomDigits 生成 n 位数字串（设备标识用）。
func randomDigits(n int) string {
	d := make([]byte, n)
	for i := range d {
		v, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			d[i] = '7'
			continue
		}
		d[i] = byte('0' + v.Int64())
	}
	if d[0] == '0' {
		d[0] = '7'
	}
	return string(d)
}

func hexToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	const digits = "0123456789abcdef"
	out := make([]byte, n*2)
	for i, v := range b {
		out[i*2] = digits[v>>4]
		out[i*2+1] = digits[v&0xf]
	}
	return string(out)
}

// flowTrace x-flow-trace 头：04-<16hex>-<8hex>-01。
func flowTrace() string { return "04-" + hexToken(8) + "-" + hexToken(4) + "-01" }

// ── query 构造 ───────────────────────────────────────────

// deviceIDs 账号设备标识（扫码登录提取原生客户端 did/iid 与持久配置目录，或向 api-normal.doubao.com 注册落盘）。
type deviceIDs struct {
	DeviceID     string `json:"device_id"`
	WebID        string `json:"web_id"`
	InstallID    string `json:"iid,omitempty"`
	ClientAid    string `json:"client_aid,omitempty"`
	ClientVer    string `json:"client_ver,omitempty"`
	ProfileDir   string `json:"profile_dir,omitempty"`
	Registered   bool   `json:"registered,omitempty"`
	RegisteredV2 bool   `json:"registered_v2,omitempty"`
}

// commonQuery /chat/completion 与 /im/chain/single 等共用 query（use-olympus-account 是关键开关）。
// msToken 无真值时必须整个省略：社区 doubao2api 实测「空/伪造值触发风控 710022002」。
func commonQuery(ids deviceIDs, fp, region, msToken string) url.Values {
	q := url.Values{
		"version_code":           {dbVersionCode},
		"language":               {"zh"},
		"device_platform":        {"web"},
		"doubao_device_platform": {"web"},
		"aid":                    {dbAid},
		"real_aid":               {dbAid},
		"pkg_type":               {"release_version"},
		"device_id":              {ids.DeviceID},
		"pc_version":             {dbPcVersion},
		"doubao_pc_version":      {dbPcVersion},
		"web_id":                 {ids.WebID},
		"tea_uuid":               {ids.WebID},
		"region":                 {region},
		"sys_region":             {region},
		"samantha_web":           {"1"},
		"web_platform":           {"browser"},
		"web_tab_id":             {newUUID()},
		"tz_name":                {"Asia/Shanghai"},
		"fp":                     {fp},
	}
	if msToken != "" {
		q.Set("msToken", msToken)
	}
	q.Set("use-olympus-account", "1")
	return q
}

// desktopQuery 豆包 PC 桌面端（aid=582478）公共 query，对齐真实 Doubao.exe 客户端请求参数：
// 桌面端签到（/alice/ug/campaign/landing/*）、订阅与活动额度（/alice/commerce/sale/subscription/quota/*）
// 依赖 client_platform=pc_client、doubao_device_platform=desktop、os=windows 等完整桌面环境参数。
func desktopQuery(ids deviceIDs, fp, region, msToken string) url.Values {
	ver := "2.37.18"
	if ids.ClientAid == dbDesktopAid && ids.ClientVer != "" {
		ver = ids.ClientVer
	}
	if fp == "" && ids.DeviceID != "" {
		fp = "verify_" + ids.DeviceID
	}
	q := commonQuery(ids, fp, region, msToken)
	q.Set("aid", dbDesktopAid)
	q.Set("real_aid", dbDesktopAid)
	q.Set("pc_version", ver)
	q.Set("doubao_pc_version", ver)
	q.Set("update_version_code", "2371800")
	q.Set("device_platform", "web")
	q.Set("doubao_device_platform", "desktop")
	q.Set("os", "windows")
	q.Set("web_platform", "desktop")
	q.Set("runtime", "web")
	q.Set("runtime_version", ver)
	q.Set("client_platform", "pc_client")
	q.Set("chromium_version", "147.0.7727.149")
	q.Set("channel", "win")
	if ids.DeviceID != "" {
		q.Set("tea_uuid", ids.DeviceID)
	}
	if ids.InstallID != "" {
		q.Set("iid", ids.InstallID)
	}
	return q
}

// workQuery 豆包工作客户端（DoubaoWork, aid=1044603, web_platform=work_desktop）公共 query。
func workQuery(ids deviceIDs, fp, region, msToken string) url.Values {
	ver := "2.39.21"
	if ids.ClientAid == dbWorkAid && ids.ClientVer != "" {
		ver = ids.ClientVer
	}
	q := desktopQuery(ids, fp, region, msToken)
	q.Set("aid", dbWorkAid)
	q.Set("real_aid", dbWorkAid)
	q.Set("pc_version", ver)
	q.Set("doubao_pc_version", ver)
	q.Set("runtime_version", ver)
	q.Set("update_version_code", "2392100")
	q.Set("web_platform", "work_desktop")
	return q
}

// ── payload 构造 ─────────────────────────────────────────

func buildBaseOption(nowMs int64, uniqueKey string, needCreateConversation, deepThink bool) map[string]any {
	return map[string]any{
		"send_message_scene": "", "create_time_ms": nowMs, "collect_id": "",
		"is_audio": false, "answer_with_suggest": false, "tts_switch": false,
		"need_deep_think":     boolInt(deepThink),
		"click_clear_context": false, "from_suggest": false,
		"is_regen": false, "is_replace": false,
		"is_from_click_option": false, "is_from_click_softlink": false,
		"disable_sse_cache": false, "select_text_action": "", "is_select_text": false,
		"resend_for_regen": false, "scene_type": 0,
		"unique_key": uniqueKey, "start_seq": 0,
		"need_create_conversation": needCreateConversation,
		"conversation_init_option": map[string]any{"need_ack_conversation": true},
		"regen_query_id":           []any{},
		"edit_query_id":            []any{},
		"regen_instruction":        "",
		"no_replace_for_regen":     false,
		"message_from":             0,
		"shared_app_name":          "",
		"shared_app_id":            "",
		"sse_recv_event_options":   map[string]any{"support_chunk_delta": true},
		"is_ai_playground":         false,
		"is_old_user":              true,
		"recovery_option":          map[string]any{"is_recovery": false, "req_create_time_sec": nowMs / 1000, "append_sse_event_scene": 0},
		"message_storage_type":     0,
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func buildPlainTextMessage(text string) map[string]any {
	return map[string]any{
		"local_message_id": newUUID(),
		"content_block": []any{map[string]any{
			"block_type": blockTypeText,
			"content": map[string]any{
				"text_block":     map[string]any{"text": text, "icon_url": "", "icon_url_dark": "", "summary": ""},
				"pc_event_block": "",
			},
			"block_id":      newUUID(),
			"parent_id":     "",
			"meta_info":     []any{},
			"append_fields": []any{},
		}},
		"message_status": 0,
	}
}

// buildVideoAbility chat_ability（ability_type=17）。
func buildVideoAbility(model, ratio string, duration int, prompt string) map[string]any {
	param, _ := json.Marshal(map[string]any{
		"ratio":    ratio,
		"model":    model,
		"duration": duration,
		"input_box_content": map[string]any{
			"user_input_content":   prompt,
			"reply_message_format": "生成视频：%s",
		},
	})
	return map[string]any{"ability_type": abilityTypeVideo, "ability_param": string(param)}
}

// buildImageAbility chat_ability（ability_type=3，双层嵌套，内层 ability_type=1）。
func buildImageAbility(model, ratio, prompt string) map[string]any {
	inner, _ := json.Marshal(map[string]any{
		"model": model,
		"ratio": ratio,
		"input_box_content": map[string]any{
			"user_input_content":   prompt,
			"reply_message_format": "生成图片：%s",
		},
	})
	param, _ := json.Marshal(map[string]any{
		"ability_param": json.RawMessage(inner),
		"ability_type":  imageAbilityInner,
	})
	return map[string]any{"ability_type": abilityTypeImage, "ability_param": string(param)}
}

// convContinueMeta 多轮对话续接上下文（对齐豆包工作客户端 uplink.ts rid=2712）：
// ConversationID 为空表示新建会话（local_conversation_id 非空、need_create_conversation=true）；
// ConversationID 非空表示在同一会话内追加后续轮次（local_conversation_id=""、need_create_conversation=false），
// 避免每轮对话都在侧边栏新建独立会话并触发高频建会话风控（710022004）。
type convContinueMeta struct {
	ConversationID   string
	SectionID        string
	LastMessageIndex *int64
}

// submitPayload 顶层 payload。conversationID 为空 = 新会话（need_create_conversation）。
func submitPayload(conversationID, prompt string, ability map[string]any, deepThink bool) map[string]any {
	return submitPayloadWithMeta(convContinueMeta{ConversationID: conversationID}, prompt, ability, deepThink)
}

func submitPayloadWithMeta(meta convContinueMeta, prompt string, ability map[string]any, deepThink bool) map[string]any {
	nowMs := timeNowMs()
	isNew := meta.ConversationID == ""
	localConvID := ""
	if isNew {
		localConvID = "local_" + randomLocalId()
	}
	var lastMsgIdx any
	if !isNew && meta.LastMessageIndex != nil {
		lastMsgIdx = *meta.LastMessageIndex
	}
	opt := buildBaseOption(nowMs, newUUID(), isNew, deepThink)
	if !isNew {
		delete(opt, "conversation_init_option")
	}
	ext := map[string]any{
		"answer_with_suggest":           "0",
		"fp":                            "", // 由 provider 层注入（s_v_web_id）
		"sub_conv_firstmet_type":        "1",
		"collection_id":                 "",
		"commerce_credit_config_enable": "1",
	}
	if isNew {
		ext["conversation_init_option"] = `{"need_ack_conversation":true}`
	}
	payload := map[string]any{
		"client_meta": map[string]any{
			"local_conversation_id": localConvID,
			"conversation_id":       meta.ConversationID,
			"bot_id":                dbBotID,
			"last_section_id":       meta.SectionID,
			"last_message_index":    lastMsgIdx,
		},
		"messages":     []any{buildPlainTextMessage(prompt)},
		"option":       opt,
		"user_context": []any{},
		"ext":          ext,
	}
	if ability != nil {
		payload["chat_ability"] = ability
	}
	return payload
}

// textSubmitPayload 文本与工作任务顶层 payload（兼容旧签名）。
func textSubmitPayload(conversationID, prompt string, rm resolvedModel) map[string]any {
	return textSubmitPayloadWithMeta(convContinueMeta{ConversationID: conversationID}, prompt, rm)
}

// textSubmitPayloadWithMeta 完整对齐豆包 / 豆包工作客户端 uplink.ts（biz.pak rid=2712）：
//   - 首轮新建会话（meta.ConversationID==""）：写入 local_conversation_id、need_create_conversation=true、
//     option.conversation_mode、option.conversation_init_option 与 option.conversation_init_ext；
//   - 多轮同会话续接（meta.ConversationID!=""）：local_conversation_id=""、need_create_conversation=false，
//     携带 conversation_id / last_section_id / last_message_index 在同一豆包会话内追加问答。
func textSubmitPayloadWithMeta(meta convContinueMeta, prompt string, rm resolvedModel) map[string]any {
	isNew := meta.ConversationID == ""
	p := submitPayloadWithMeta(meta, prompt, nil, rm.DeepThink != 0)
	effort := rm.effectiveEffort()
	effortStr := ""
	if effort > 0 {
		effortStr = strconv.Itoa(effort)
	}
	if opt, ok := p["option"].(map[string]any); ok {
		opt["need_deep_think"] = rm.DeepThink
		opt["support_lazy_fetch_stream"] = true
		if isNew && rm.ConvMode > 0 {
			opt["conversation_mode"] = rm.ConvMode
		}
		if rm.AgentMode != 0 {
			opt["agent_mode"] = rm.AgentMode
		}
		if rm.ModelItemKey != "" {
			mc := map[string]any{
				"model_item_key":     rm.ModelItemKey,
				"model_extra_params": map[string]any{},
			}
			if effort > 0 {
				mc["reasoning_effort"] = effort
			}
			opt["model_config"] = mc
			agentModeStr := ""
			if rm.AgentMode != 0 {
				agentModeStr = strconv.Itoa(rm.AgentMode)
			}
			convModeStr := ""
			if rm.ConvMode > 0 {
				convModeStr = strconv.Itoa(rm.ConvMode)
			}
			opt["aggregate_params"] = map[string]any{
				"conversation_mode": convModeStr,
				"mode_id":           rm.ModeID,
				"model_item_key":    rm.ModelItemKey,
				"agent_mode":        agentModeStr,
				"reasoning_effort":  effortStr,
				"provider_id":       "",
			}
			if isNew {
				initExt := map[string]any{
					"model_item_key": rm.ModelItemKey,
				}
				if rm.ModeID != "" {
					initExt["mode_id"] = rm.ModeID
				}
				if effortStr != "" {
					initExt["reasoning_effort"] = effortStr
				}
				opt["conversation_init_ext"] = initExt
			}
		}
	}
	if ext, ok := p["ext"].(map[string]any); ok && rm.ModelItemKey != "" {
		ext["model_item_key"] = rm.ModelItemKey
		if rm.AgentMode != 0 {
			ext["agent_mode"] = strconv.Itoa(rm.AgentMode)
		}
		ext["use_deep_think"] = strconv.Itoa(rm.DeepThink)
	}
	return p
}

// confirmPayload 确认轮（agent_mode=2，不带 ability）：上游反问参数时回一条「确认」。
func confirmPayload(conversationID, text string) map[string]any {
	nowMs := timeNowMs()
	option := buildBaseOption(nowMs, newUUID(), false, false)
	option["agent_mode"] = agentModeCreation
	option["support_lazy_fetch_stream"] = true
	option["general_task_param"] = map[string]any{
		"runtime_type":     0,
		"agent_task_param": map[string]any{},
		"agent_task_param_change": map[string]any{
			"runtime_changed": false, "device_changed": false, "sandbox_auth_type_changed": false,
		},
		"project_id":               "",
		"need_modify_conversation": false,
	}
	option["related_deleted_message_ids"] = map[string]any{}
	option["connector_info_list"] = []any{}
	delete(option, "conversation_init_option") // 追加消息不需要 ack 选项
	return map[string]any{
		"client_meta": map[string]any{
			"local_conversation_id": "local_" + randomLocalId(),
			"conversation_id":       conversationID,
			"bot_id":                dbBotID,
			"last_section_id":       "",
			"last_message_index":    nil,
		},
		"messages":     []any{buildPlainTextMessage(text)},
		"option":       option,
		"user_context": []any{},
		"ext": map[string]any{
			"answer_with_suggest":           "0",
			"fp":                            "",
			"sub_conv_firstmet_type":        "1",
			"collection_id":                 "",
			"conversation_init_option":      `{"need_ack_conversation":true}`,
			"commerce_credit_config_enable": "0",
		},
	}
}

// chainBody /im/chain/single 轮询请求体（cmd=3100）。
func chainBody(conversationID string) map[string]any {
	return map[string]any{
		"cmd": 3100,
		"uplink_body": map[string]any{
			"pull_singe_chain_uplink_body": map[string]any{
				"conversation_id":        conversationID,
				"anchor_index":           9007199254740991,
				"conversation_type":      3,
				"direction":              1,
				"limit":                  20,
				"ext":                    map[string]any{},
				"filter":                 map[string]any{"index_list": []any{}},
				"evaluate_ab_params":     "",
				"evaluate_common_params": "",
			},
		},
		"sequence_id": newUUID(),
		"channel":     2,
		"version":     "1",
	}
}

// ── SSE ACK 解析 ─────────────────────────────────────────

// sseAck SSE_ACK 事件解析结果。
type sseAck struct {
	ConversationID string
	SectionID      string
	QuestionID     string
	MessageIndex   *int64
}

// dbAuthErrorCodes 上游"HTTP 200 + JSON 错误体"形态的登录失效码。
var dbAuthErrorCodes = map[int64]bool{710012001: true}

// dbRiskErrorCodes 风控/限流码（社区 doubao2api 实测值）：与凭证无关，
// 归类 ErrRate 短冷却、不罚号；命中常伴随 verify 挑战（滑块），由人工在网页端过一次即可。
var dbRiskErrorCodes = map[int64]bool{710022002: true, 710022004: true}

// classifyJSONErrorBody 响应开头是 JSON 错误对象（或 STREAM_ERROR data）时归类：
// 登录失效 → ErrAuth（账号池标记需重新登录）；风控/限流 → ErrRate（短冷却不罚号）；
// 参数超限/非法（710020202）→ ErrClient（HTTP 400，避免客户端按 502 死循环重试）；
// 其余错误 → ErrUpstream；不是错误对象返回 nil，交回上层按 SSE 解析。
func classifyJSONErrorBody(text string) *provider.Error {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "{") {
		return nil
	}
	var probe struct {
		Code      int64  `json:"code"`
		Msg       string `json:"msg"`
		Message   string `json:"message"`
		ErrorCode int64  `json:"error_code"`
		ErrorMsg  string `json:"error_msg"`
	}
	if json.Unmarshal([]byte(t), &probe) != nil {
		return nil
	}
	code := probe.Code
	if code == 0 {
		code = probe.ErrorCode
	}
	msg := probe.Msg
	if msg == "" {
		msg = probe.ErrorMsg
	}
	if msg == "" {
		msg = probe.Message
	}
	if dbRiskErrorCodes[code] {
		if code == 710022004 || strings.Contains(t, `"verify"`) {
			return &provider.Error{Kind: provider.ErrRate, Status: 429, Code: fmt.Sprint(code),
				Msg: "豆包网页接口触发滑块人机验证（710022004）：请在 Chrome/Edge 浏览器（非桌面客户端）打开 https://www.doubao.com/chat/ 发一条消息完成网页滑块验证，再复制浏览器 Cookie 到面板「导入凭据」即可恢复（同时建议在代理软件将 doubao.com 设为 DIRECT 直连）"}
		}
		return &provider.Error{Kind: provider.ErrRate, Status: 429, Code: fmt.Sprint(code),
			Msg: "豆包请求频率过快（" + msg + "）：请稍候片刻再试"}
	}
	if dbAuthErrorCodes[code] || strings.Contains(msg+probe.Message, "登录已过期") ||
		strings.Contains(msg+probe.Message, "login invalid") {
		return &provider.Error{Kind: provider.ErrAuth,
			Msg: "豆包登录已过期，请重新扫码导入凭证"}
	}
	if code == 710020202 {
		return &provider.Error{Kind: provider.ErrClient, Status: 400, Code: "710020202",
			Msg: "豆包请求参数或输入长度超限（common invalid param）"}
	}
	if code != 0 {
		return &provider.Error{Kind: provider.ErrUpstream, Code: fmt.Sprint(code),
			Msg: fmt.Sprintf("上游错误 %d: %s", code, truncateRunes(msg, 160))}
	}
	return nil
}

// parseSseAck 从提交响应的 SSE 文本里取 conversation_id；STREAM_ERROR 时返回错误。
// 上游登录失效时返回 HTTP 200 + 纯 JSON 错误体（非 SSE），按内容归类为 ErrAuth。
func parseSseAck(text string) (*sseAck, error) {
	if err := classifyJSONErrorBody(text); err != nil {
		return nil, err
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	for _, packet := range strings.Split(normalized, "\n\n") {
		var event, data string
		for _, line := range strings.Split(packet, "\n") {
			trimmed := strings.TrimLeft(line, " ")
			switch {
			case strings.HasPrefix(trimmed, "event:"):
				event = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
			case strings.HasPrefix(trimmed, "data:"):
				data += strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			}
		}
		if event == "STREAM_ERROR" {
			if err := classifyJSONErrorBody(data); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("上游 STREAM_ERROR: %s", truncateRunes(data, 300))
		}
		if event == "SSE_ACK" {
			var payload struct {
				AckClientMeta struct {
					ConversationID  string `json:"conversation_id"`
					SectionID       string `json:"section_id"`
					BotMessageIndex *int64 `json:"bot_message_index"`
				} `json:"ack_client_meta"`
				QueryList []struct {
					QuestionID   string `json:"question_id"`
					MessageIndex *int64 `json:"message_index"`
				} `json:"query_list"`
			}
			if err := json.Unmarshal([]byte(data), &payload); err != nil {
				// ACK 数据被截断/空：风控拦截的常见形态（连接被半途掐断，
				// event 行到了 data 没到全）。归 ErrRate 短冷却，不罚号。
				return nil, &provider.Error{Kind: provider.ErrRate,
					Msg: fmt.Sprintf("SSE_ACK 不完整（疑似风控限流/连接被掐断）: %v", err)}
			}
			ack := &sseAck{
				ConversationID: payload.AckClientMeta.ConversationID,
				SectionID:      payload.AckClientMeta.SectionID,
			}
			if ack.ConversationID == "" {
				return nil, &provider.Error{Kind: provider.ErrUpstream, Msg: "豆包 SSE_ACK 缺少会话 ID"}
			}
			if payload.AckClientMeta.BotMessageIndex != nil && *payload.AckClientMeta.BotMessageIndex > 0 {
				v := *payload.AckClientMeta.BotMessageIndex
				ack.MessageIndex = &v
			} else if len(payload.QueryList) > 0 && payload.QueryList[0].MessageIndex != nil {
				v := *payload.QueryList[0].MessageIndex + 1
				ack.MessageIndex = &v
			}
			if len(payload.QueryList) > 0 {
				ack.QuestionID = payload.QueryList[0].QuestionID
			}
			return ack, nil
		}
	}
	return nil, fmt.Errorf("响应缺少 SSE_ACK（凭证或风控参数可能失效）")
}

// ── 会话链解析 ───────────────────────────────────────────

type chainBlock struct {
	BlockID   string `json:"block_id"`
	ParentID  string `json:"parent_id"`
	BlockType int    `json:"block_type"`
	Content   struct {
		TextBlock struct {
			Text string `json:"text"`
		} `json:"text_block"`
		CodeBlock struct {
			Code string `json:"code"`
		} `json:"code_block"`
		ThinkBlock struct {
			Text string `json:"text"`
		} `json:"think_block"`
		CreationBlock struct {
			Creations []creationItem `json:"creations"`
		} `json:"creation_block"`
	} `json:"content"`
}

type creationItem struct {
	ID    string `json:"id"`
	Video *struct {
		VID         string `json:"vid"`
		Status      int    `json:"status"`
		DownloadURL string `json:"download_url"`
		Cover       *struct {
			ImageThumb *struct {
				URL string `json:"url"`
			} `json:"image_thumb"`
		} `json:"cover"`
	} `json:"video"`
	Image *struct {
		URL    string `json:"url"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
	} `json:"image"`
}

type chainMessage struct {
	UserType     int             `json:"user_type"`
	IndexInConv  float64         `json:"index_in_conv"`
	MessageID    string          `json:"message_id"`
	Ext          map[string]any  `json:"ext"`
	ContentBlock []chainBlock    `json:"content_block"`
	Content      json.RawMessage `json:"content"`
}

// blocks 兼容 content_block 顶层与 content.content_block 两处。
func (m *chainMessage) blocks() []chainBlock {
	if len(m.ContentBlock) > 0 {
		return m.ContentBlock
	}
	var wrapper struct {
		ContentBlock []chainBlock `json:"content_block"`
	}
	if json.Unmarshal(m.Content, &wrapper) == nil {
		return wrapper.ContentBlock
	}
	return nil
}

// chainResponse /im/chain/single 响应。
type chainResponse struct {
	DownlinkBody struct {
		PullSingeChainDownlinkBody struct {
			Messages []chainMessage `json:"messages"`
		} `json:"pull_singe_chain_downlink_body"`
	} `json:"downlink_body"`
}

// parseConversationReply 提取最新一条非空助手消息的正文与思考链（无则空串）。
// 豆包思考链结构（15356.js）：BLOCK_THINKING(10040) 为父容器，子思考文本为 parent_id 非空（且 !="0"）
// 的 BLOCK_TEXT(10000)；最终回复正文为根级（parent_id=="" || "0"）的 BLOCK_TEXT/BLOCK_CODE。
func parseConversationReply(resp *chainResponse) (answer, reasoning string) {
	var newestIdx float64 = -1 << 30
	for i := range resp.DownlinkBody.PullSingeChainDownlinkBody.Messages {
		m := &resp.DownlinkBody.PullSingeChainDownlinkBody.Messages[i]
		if m.UserType != conversationUserAssistant {
			continue
		}
		var textBuf, thinkBuf strings.Builder
		thinkIDs := map[string]bool{}
		for _, b := range m.blocks() {
			switch b.BlockType {
			case blockTypeThinking:
				if b.BlockID != "" {
					thinkIDs[b.BlockID] = true
				}
				if b.Content.ThinkBlock.Text != "" {
					thinkBuf.WriteString(b.Content.ThinkBlock.Text)
				} else if b.Content.TextBlock.Text != "" {
					thinkBuf.WriteString(b.Content.TextBlock.Text)
				}
			case blockTypeText:
				p := strings.TrimSpace(b.ParentID)
				if (p != "" && p != "0") || thinkIDs[p] {
					thinkBuf.WriteString(b.Content.TextBlock.Text)
				} else {
					textBuf.WriteString(b.Content.TextBlock.Text)
				}
			case blockTypeCode:
				if b.Content.CodeBlock.Code != "" {
					textBuf.WriteString(b.Content.CodeBlock.Code)
				}
			}
		}
		text := textBuf.String()
		think := thinkBuf.String()
		if strings.TrimSpace(text) == "" && strings.TrimSpace(think) == "" {
			continue
		}
		if m.IndexInConv >= newestIdx || (answer == "" && reasoning == "") {
			newestIdx = m.IndexInConv
			answer = text
			reasoning = think
		}
	}
	return answer, reasoning
}

// parseConversationText 最新一条非空助手正文（无则空串）。
func parseConversationText(resp *chainResponse) string {
	ans, _ := parseConversationReply(resp)
	return ans
}

// creationResult 生成产物（视频或图片）。
type creationResult struct {
	RemoteTaskID string
	VID          string
	PlayURL      string // 视频：download_url；图片：image.url
	CoverURL     string
	ImageURLs    []string // 图片：全部生成图的 URL
	IsVideo      bool
}

// parseCreationResult 取已就绪的生成产物（video.status==3 或 image.url）。
func parseCreationResult(resp *chainResponse) *creationResult {
	var img *creationResult
	for i := range resp.DownlinkBody.PullSingeChainDownlinkBody.Messages {
		for _, b := range resp.DownlinkBody.PullSingeChainDownlinkBody.Messages[i].blocks() {
			for _, item := range b.Content.CreationBlock.Creations {
				if v := item.Video; v != nil && v.Status == 3 && v.DownloadURL != "" {
					r := &creationResult{
						RemoteTaskID: item.ID,
						VID:          v.VID,
						PlayURL:      v.DownloadURL,
						IsVideo:      true,
					}
					if v.Cover != nil && v.Cover.ImageThumb != nil {
						r.CoverURL = v.Cover.ImageThumb.URL
					}
					return r
				}
				if im := item.Image; im != nil && im.URL != "" {
					if img == nil {
						img = &creationResult{RemoteTaskID: item.ID, PlayURL: im.URL, CoverURL: im.URL}
					}
					img.ImageURLs = append(img.ImageURLs, im.URL)
				}
			}
		}
	}
	return img
}

// readClarifyState 最新助手消息是否标记「需要确认参数」（ext.is_creation_clarifying=="1"）。
func readClarifyState(resp *chainResponse) bool {
	var newestIdx float64 = -1 << 30
	marked := false
	seen := false
	for i := range resp.DownlinkBody.PullSingeChainDownlinkBody.Messages {
		m := &resp.DownlinkBody.PullSingeChainDownlinkBody.Messages[i]
		if m.UserType != conversationUserAssistant {
			continue
		}
		if m.IndexInConv >= newestIdx {
			newestIdx = m.IndexInConv
			if v, ok := m.Ext["is_creation_clarifying"].(string); ok && v == "1" {
				marked = true
			} else {
				marked = false
			}
			seen = true
		}
	}
	return seen && marked
}

// hitFailKeyword 命中失败关键词时返回关键词（额度类第二返回值真）。
func hitFailKeyword(text string) (string, bool) {
	for _, kw := range dbFailKeywords {
		if strings.Contains(text, kw) {
			isQuota := false
			for _, q := range dbQuotaKeywords {
				if q == kw {
					isQuota = true
					break
				}
			}
			return kw, isQuota
		}
	}
	return "", false
}

// ── 无水印原片候选选优 ───────────────────────────────────

// lrParamRe 匹配 URL 里的 lr= 水印参数（unwatermark 为无水印）。
var lrParamRe = regexp.MustCompile(`[?&]lr=([^&]*)`)

// pickCleanestVideoUrl unwatermark(lr 参数含 unwatermark) > 无 lr > 带水印。
func pickCleanestVideoUrl(candidates []string) string {
	rank := func(u string) int {
		m := lrParamRe.FindStringSubmatch(strings.TrimSpace(u))
		if m == nil {
			return 1
		}
		if strings.Contains(strings.ToLower(m[1]), "unwatermark") {
			return 0
		}
		return 2
	}
	best, bestRank := "", 3
	for _, c := range candidates {
		if strings.TrimSpace(c) == "" {
			continue
		}
		if r := rank(c); r < bestRank {
			best, bestRank = c, r
		}
	}
	return best
}

// ── 模型名归一化 ─────────────────────────────────────────

// 对外模型 ID ↔ 上游模型名。图片上游名带空格（"Seedream 5.0 Flash"），
// 视频上游名为 snake_case slug，对外统一用连字符 slug 提升客户端兼容性。

type modelKind int

const (
	modelText modelKind = iota
	modelImage
	modelVideo
)

type resolvedModel struct {
	Public      string // 对外 ID
	Name        string // 面板展示名
	Description string // 官方简介
	Upstream    string // 上游 ability_param 用名（图片/视频）
	Kind        modelKind
	// 以下仅文本/工作任务模型使用（对齐客户端 menu_conf_v2 与 uplink.ts）：
	// ModelItemKey → ext.model_item_key / option.model_config.model_item_key；
	// AgentMode → option.agent_mode（1 工作任务 / 2 日常对话）；
	// DeepThink → option.need_deep_think（0 快速 / 3 专家 / 5 Pro / 9 自动 / 10001 第三方及 2.1 Lite）；
	// ModeID → "1" 对话 / "3" 工作任务；ConvMode → 1 对话 / 2 工作任务。
	ModelItemKey    string
	AgentMode       int
	DeepThink       int
	ModeID          string
	ConvMode        int
	Window          int
	MaxOut          int
	Credits         string // 计费倍率标签（如 "限时优惠 0.01x"、"新上线 0.80x"、"小额免费"）
	Efforts         []int  // 支持的 reasoning_effort 枚举集合
	DefaultEffort   int    // 默认推理强度（0 = 不传）
	ReasoningEffort int    // 本次请求选定的推理强度（0 = 取 DefaultEffort）
}

func (rm resolvedModel) effectiveEffort() int {
	if rm.ReasoningEffort > 0 {
		return clampEffort(rm.ReasoningEffort, rm.Efforts, rm.DefaultEffort)
	}
	return rm.DefaultEffort
}

var imageModels = []resolvedModel{
	{Public: "seedream-5.0-flash", Upstream: "Seedream 5.0 Flash", Kind: modelImage},
	{Public: "seedream-5.0-pro", Upstream: "Seedream 5.0 Pro", Kind: modelImage},
	{Public: "seedream-4.5", Upstream: "Seedream 4.5", Kind: modelImage},
	{Public: "seedream-4.0", Upstream: "Seedream 4.0", Kind: modelImage},
}

var videoModels = []resolvedModel{
	{Public: "seedance-2.5", Upstream: "seedance_v2.5", Kind: modelVideo},
	{Public: "seedance-2.0", Upstream: "seedance_v2.0", Kind: modelVideo},
	{Public: "seedance-2.0-pro", Upstream: "seedance_v2.0_std", Kind: modelVideo},
	{Public: "seedance-2.0-fast", Upstream: "seedance_v2.0", Kind: modelVideo},
	{Public: "seedance-2.0-mini", Upstream: "seedance_v2.0_mini", Kind: modelVideo},
	{Public: "seedance-1.0", Upstream: "ic_mini", Kind: modelVideo},
}

var videoModelMaxDuration = map[string]int{
	"seedance_v2.5": 30, "seedance_v2.0_std": 15, "seedance_v2.0": 15,
	"seedance_v2.0_mini": 15, "ic_mini": 15,
}

const textModelID = "doubao-chat"

// textModelByName 查内置对话/工作任务模型表；支持 -low/-medium/-high/-xhigh/-max 推理后缀与原始 person-* 键。
func textModelByName(name string) resolvedModel {
	return textModelByNameFrom(name, builtinTextModels)
}

func textModelByNameFrom(name string, catalog []resolvedModel) resolvedModel {
	matchOne := func(candidate string) (resolvedModel, bool) {
		key := normalizeKey(candidate)
		if key == "" {
			return resolvedModel{}, false
		}
		for _, m := range catalog {
			if normalizeKey(m.Public) == key || (m.ModelItemKey != "" && len(candidate) > 1 && normalizeKey(m.ModelItemKey) == key) {
				return m, true
			}
		}
		for _, m := range catalog {
			if m.Name != "" && normalizeKey(m.Name) == key {
				return m, true
			}
		}
		return resolvedModel{}, false
	}

	if m, ok := matchOne(name); ok {
		return m
	}
	if base, eff := splitEffortSuffix(name); eff > 0 {
		if m, ok := matchOne(base); ok {
			m.ReasoningEffort = clampEffort(eff, m.Efforts, m.DefaultEffort)
			return m
		}
	}
	// 透传上游新上线的原始 person-* 模型键（如 person-deepseek-v4-2）：自动按工作任务网关协议（item_id=10001）路由
	trimmed := strings.TrimSpace(name)
	base, eff := splitEffortSuffix(trimmed)
	if strings.HasPrefix(strings.ToLower(base), "person-") {
		defEff := effortHigh
		if eff > 0 {
			defEff = eff
		}
		return resolvedModel{
			Public:          trimmed,
			Kind:            modelText,
			ModelItemKey:    base,
			AgentMode:       1,
			DeepThink:       10001,
			ModeID:          "3",
			ConvMode:        2,
			Window:          256000,
			MaxOut:          32768,
			DefaultEffort:   effortHigh,
			ReasoningEffort: defEff,
		}
	}
	// 未知名回落快速（保持既有兼容语义）
	for _, m := range builtinTextModels {
		if m.Public == "doubao-fast" {
			fast := m
			fast.Public = name
			return fast
		}
	}
	return resolvedModel{Public: name, Kind: modelText, ModelItemKey: "0", AgentMode: 2, DeepThink: 0, ModeID: "1", ConvMode: 1, Window: 131072}
}

// normalizeKey 模型名归一化比较键：小写、去掉空格与 . _ - 。
func normalizeKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		switch r {
		case ' ', '.', '_', '-', '：', ':':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// resolveModel 归一化解析模型名：图片/视频表 → 文本表 → 回落快速（透传原名）。
func resolveModel(name string) resolvedModel {
	key := normalizeKey(name)
	for _, m := range imageModels {
		if normalizeKey(m.Public) == key || normalizeKey(m.Upstream) == key {
			return m
		}
	}
	for _, m := range videoModels {
		if normalizeKey(m.Public) == key || normalizeKey(m.Upstream) == key {
			return m
		}
	}
	return textModelByName(name)
}

// sizeToRatio 分辨率字符串（1024x1024 / 2K 等）→ Seedream 比例（就近匹配）。
func sizeToRatio(size string) string {
	size = strings.ToLower(strings.TrimSpace(size))
	if size == "" {
		return "1:1"
	}
	parts := strings.FieldsFunc(size, func(r rune) bool { return r == 'x' || r == '*' || r == '×' })
	if len(parts) != 2 {
		return "1:1"
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return "1:1"
	}
	return closestRatio(w, h)
}

var commonRatios = [][2]int{{1, 1}, {3, 4}, {4, 3}, {9, 16}, {16, 9}, {21, 9}, {2, 3}, {3, 2}}

// closestRatio 就近匹配常用比例（宽高比误差最小者）。
func closestRatio(w, h int) string {
	target := float64(w) / float64(h)
	best := "1:1"
	bestDiff := 1e9
	for _, r := range commonRatios {
		diff := target - float64(r[0])/float64(r[1])
		if diff < 0 {
			diff = -diff
		}
		if diff < bestDiff {
			bestDiff = diff
			best = strconv.Itoa(r[0]) + ":" + strconv.Itoa(r[1])
		}
	}
	return best
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
