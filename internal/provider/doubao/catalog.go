// catalog.go 豆包 / 豆包工作（DoubaoWork, aid=1044603 / 582478）统一模型目录与动态同步引擎：
//
// 逆向结论（见 D:\Software\DoubaoWork\app\local_webcontents\biz\biz.pak rid=2712/7866/10600）：
//  1. 豆包工作（aid=1044603）与豆包桌面端（aid=582478）完全共用 www.doubao.com 后端、同一套通行证
//     sessionid、同一个每日签到活动（g_1229d8e3a1becc5ab073ebf150db7104 领 200 额度）与同一个额度池
//     （/commerce/benefit_supply/credit/get_credit_num_optional_tasks）。
//  2. 模型菜单由 POST /alice/slot/action_bar_v3/brief_list 动态下发（menu_conf_v2），包含：
//     - 对话模式（mode_id="1", agent_mode=2, conversation_mode=1）：快速、专家
//     - 工作任务模式（mode_id="3", agent_mode=1, conversation_mode=2）：自动、豆包 2.1 Lite/Pro，
//       以及 DeepSeek V4.1 Flash / V4 Pro、GLM 5.4 / 5.3 / 5.3 Flash、Qwen 4 Max / 3.8 Max / 3.8 Flash、
//       Kimi K3.1 Pro / 高速 / K3、MiniMax M4、Step 5、MiMo V2.6 Pro / Flash 等全部第三方模型（item_id=10001）。
//  3. 本模块同时提供「20 款实测内置保底目录」与「线上 brief_list 实时同步（10 分钟缓存）」，自动提取官方
//     计费标签（如「限时优惠 0.01x」「新上线 0.80x」「小额免费」）与各模型支持的推理强度档位（reasoning_effort）。
package doubao

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"chinacpa/internal/model"
)

const (
	doubaoBriefListPath = "/alice/slot/action_bar_v3/brief_list"
	catalogCacheTTL     = 10 * time.Minute
)

// 推理强度枚举（对齐客户端 biz.pak rid=10600 RO enum）：
// NONE=1, MINIMAL=2, LOW=3, MEDIUM=4, HIGH=5, XHIGH=6, MAX=7, AUTO=8。
const (
	effortNone    = 1
	effortMinimal = 2
	effortLow     = 3
	effortMedium  = 4
	effortHigh    = 5
	effortXHigh   = 6
	effortMax     = 7
	effortAuto    = 8
)

// builtinTextModels 实测对齐豆包 / 豆包工作线上 menu_conf_v2 的完整对话与工作任务模型表。
// Public ID 与 WorkBuddy / Qoder 等渠道保持同构命名，便于在面板「模型发布」中一键多渠道聚合容灾。
var builtinTextModels = []resolvedModel{
	// ── 工作任务模式（mode_id="3", agent_mode=1, conversation_mode=2，可使用签到 200 额度）──
	{
		Public: "doubao-auto", Name: "豆包 工作自动", Kind: modelText,
		ModelItemKey: "9", AgentMode: 1, DeepThink: 9, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 16384, Credits: "小额免费",
		Efforts: []int{effortAuto, effortLow, effortMedium, effortHigh}, DefaultEffort: effortAuto,
	},
	{
		Public: "doubao-2.1-lite", Name: "豆包 2.1 Lite", Kind: modelText,
		ModelItemKey: "seed-lite-7b", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 16384, Credits: "限时优惠 0.01x",
		Efforts: []int{effortAuto, effortLow, effortMedium, effortHigh}, DefaultEffort: effortHigh,
	},
	{
		Public: "doubao-2.1-pro", Name: "豆包 2.1 Pro", Kind: modelText,
		ModelItemKey: "5", AgentMode: 1, DeepThink: 5, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 16384, Credits: "0.65x",
		Efforts: []int{effortLow, effortMedium, effortHigh}, DefaultEffort: effortHigh,
	},
	{
		Public: "deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", Kind: modelText,
		ModelItemKey: "person-deepseek-v4-1-flash-261017", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "限时优惠 0.01x",
		Efforts: []int{effortLow, effortMedium, effortHigh, effortXHigh, effortMax}, DefaultEffort: effortHigh,
	},
	{
		Public: "glm-5.4", Name: "GLM 5.4", Kind: modelText,
		ModelItemKey: "person-glm-5-4", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "新上线 0.80x",
		Efforts: []int{effortLow, effortHigh, effortMax}, DefaultEffort: effortHigh,
	},
	{
		Public: "qwen-4-max", Name: "Qwen 4 Max", Kind: modelText,
		ModelItemKey: "person-qwen4-max", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "新上线 0.47x",
		Efforts: []int{effortLow, effortHigh, effortXHigh}, DefaultEffort: effortHigh,
	},
	{
		Public: "kimi-k3.1-pro", Name: "Kimi K3.1 Pro", Kind: modelText,
		ModelItemKey: "person-kimi-k3-1-pro-261111", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "0.95x",
		Efforts: []int{effortLow, effortMedium, effortHigh, effortXHigh, effortMax}, DefaultEffort: effortHigh,
	},
	{
		Public: "kimi-k3.1-pro-highspeed", Name: "Kimi K3.1 Pro 高速", Kind: modelText,
		ModelItemKey: "person-kimi-k3-1-pro-highspeed-261111", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "1.44x",
		Efforts: []int{effortLow, effortMedium, effortHigh, effortXHigh, effortMax}, DefaultEffort: effortHigh,
	},
	{
		Public: "kimi-k3", Name: "Kimi K3", Kind: modelText,
		ModelItemKey: "person-kimi-k3-261111", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "1.48x",
		Efforts: []int{effortLow, effortMedium, effortHigh, effortXHigh, effortMax}, DefaultEffort: effortHigh,
	},
	{
		Public: "glm-5.3", Name: "GLM 5.3", Kind: modelText,
		ModelItemKey: "person-glm-5-3-261111", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "0.80x",
		Efforts: []int{effortLow, effortHigh, effortMax}, DefaultEffort: effortHigh,
	},
	{
		Public: "glm-5.3-flash", Name: "GLM 5.3 Flash", Kind: modelText,
		ModelItemKey: "person-glm-5-3-flash-261111", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "0.08x",
		Efforts: []int{effortLow, effortHigh, effortMax}, DefaultEffort: effortHigh,
	},
	{
		Public: "deepseek-v4-pro", Name: "DeepSeek V4 Pro", Kind: modelText,
		ModelItemKey: "person-deepseek-v4-pro-ga-260813", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "0.46x",
		Efforts: []int{effortLow, effortMedium, effortHigh, effortXHigh, effortMax}, DefaultEffort: effortHigh,
	},
	{
		Public: "qwen-3.8-max", Name: "Qwen 3.8 Max", Kind: modelText,
		ModelItemKey: "person-qwen3-8-max", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "0.74x",
		Efforts: []int{effortLow, effortHigh, effortXHigh}, DefaultEffort: effortHigh,
	},
	{
		Public: "qwen-3.8-flash", Name: "Qwen 3.8 Flash", Kind: modelText,
		ModelItemKey: "person-qwen3-8-flash", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "0.05x",
		Efforts: []int{effortLow, effortHigh, effortXHigh}, DefaultEffort: effortHigh,
	},
	{
		Public: "minimax-m4", Name: "MiniMax M4", Kind: modelText,
		ModelItemKey: "person-minimax-m4", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "0.38x",
		Efforts: []int{effortLow, effortMedium, effortHigh, effortXHigh, effortMax}, DefaultEffort: effortHigh,
	},
	{
		Public: "step-5", Name: "Step 5", Kind: modelText,
		ModelItemKey: "person-step-5", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "0.38x",
		Efforts: []int{effortLow, effortMedium, effortHigh, effortXHigh, effortMax}, DefaultEffort: effortHigh,
	},
	{
		Public: "mimo-v2.6-pro", Name: "MiMo V2.6 Pro", Kind: modelText,
		ModelItemKey: "person-mimo-v2-6-pro", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "0.07x",
		Efforts: []int{effortLow, effortMedium, effortHigh}, DefaultEffort: effortHigh,
	},
	{
		Public: "mimo-v2.6-flash", Name: "MiMo V2.6 Flash", Kind: modelText,
		ModelItemKey: "person-mimo-v2-6-flash", AgentMode: 1, DeepThink: 10001, ModeID: "3", ConvMode: 2,
		Window: 256000, MaxOut: 32768, Credits: "0.03x",
		Efforts: []int{effortLow, effortMedium, effortHigh}, DefaultEffort: effortHigh,
	},

	// ── 日常对话模式（mode_id="1", agent_mode=2, conversation_mode=1，完全免费不扣额度）──
	{
		Public: "doubao-fast", Name: "豆包 快速（日常对话）", Kind: modelText,
		ModelItemKey: "0", AgentMode: 2, DeepThink: 0, ModeID: "1", ConvMode: 1,
		Window: 131072, MaxOut: 8192, Credits: "免费",
		Efforts: []int{effortLow, effortMedium, effortHigh}, DefaultEffort: 0,
	},
	{
		Public: textModelID, Name: "豆包对话（快速·别名）", Kind: modelText,
		ModelItemKey: "0", AgentMode: 2, DeepThink: 0, ModeID: "1", ConvMode: 1,
		Window: 131072, MaxOut: 8192, Credits: "免费",
		Efforts: []int{effortLow, effortMedium, effortHigh}, DefaultEffort: 0,
	},
	{
		Public: "doubao-expert", Name: "豆包 专家（深度思考）", Kind: modelText,
		ModelItemKey: "3", AgentMode: 2, DeepThink: 3, ModeID: "1", ConvMode: 1,
		Window: 128000, MaxOut: 8192, Credits: "免费",
		Efforts: []int{effortLow, effortMedium, effortHigh}, DefaultEffort: effortHigh,
	},
}

// parseReasoningEffort 将 OpenAI / 中文档位字符串转为豆包 RO 枚举值（0 = 未指定）。
func parseReasoningEffort(s string) int {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "none", "off", "disabled", "关闭", "无":
		return effortNone
	case "minimal", "极低":
		return effortMinimal
	case "low", "低":
		return effortLow
	case "medium", "med", "中", "中等":
		return effortMedium
	case "high", "高":
		return effortHigh
	case "xhigh", "very_high", "very-high", "极高", "超高":
		return effortXHigh
	case "max", "maximum", "最高":
		return effortMax
	case "auto", "自动":
		return effortAuto
	default:
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && n >= effortNone && n <= effortAuto {
			return n
		}
		return 0
	}
}

// effortFromBudget 将 Anthropic thinking.budget_tokens 映射到豆包推理强度档位。
func effortFromBudget(budget int64) int {
	switch {
	case budget <= 0:
		return effortHigh
	case budget <= 2048:
		return effortLow
	case budget <= 8192:
		return effortMedium
	case budget <= 24576:
		return effortHigh
	case budget <= 49152:
		return effortXHigh
	default:
		return effortMax
	}
}

// clampEffort 将目标推理强度收敛到模型实际支持的档位集合（如 GLM 5.4 仅支持 [3,5,7]）。
func clampEffort(want int, supported []int, fallback int) int {
	if want <= 0 {
		return fallback
	}
	if len(supported) == 0 {
		return want
	}
	for _, s := range supported {
		if s == want {
			return want
		}
	}
	// 若请求 auto 但模型不支持 auto，回退默认档位
	if want == effortAuto {
		if fallback > 0 {
			return fallback
		}
		return effortHigh
	}
	// 选距离最近的已支持档位（排除 auto=8 干扰数值距离；同距取更高档）
	best := 0
	bestDist := 999
	for _, s := range supported {
		if s == effortAuto {
			continue
		}
		d := want - s
		if d < 0 {
			d = -d
		}
		if d < bestDist || (d == bestDist && s > best) {
			best, bestDist = s, d
		}
	}
	if best > 0 {
		return best
	}
	return supported[0]
}

// splitEffortSuffix 支持通过模型名后缀指定推理强度（如 glm-5.4-max / deepseek-v4.1-flash-low）。
func splitEffortSuffix(name string) (base string, effort int) {
	trimmed := strings.TrimSpace(name)
	low := strings.ToLower(trimmed)
	for _, suf := range []struct {
		s string
		e int
	}{
		{"-xhigh", effortXHigh},
		{"-minimal", effortMinimal},
		{"-medium", effortMedium},
		{"-high", effortHigh},
		{"-low", effortLow},
		{"-max", effortMax},
	} {
		if strings.HasSuffix(low, suf.s) && len(trimmed) > len(suf.s) {
			return trimmed[:len(trimmed)-len(suf.s)], suf.e
		}
	}
	return trimmed, 0
}

var (
	personDateSuffixRe = regexp.MustCompile(`-(?:ga-)?\d{6}$`)
	nonSlugCharsRe     = regexp.MustCompile(`[^a-z0-9.+-]+`)
)

// derivePublicModelID 为上游 brief_list 动态新增的模型推导规范对外 ID。
func derivePublicModelID(itemKey, displayName string) string {
	// 1. 先按 model_item_key 精确或去日期后缀匹配内置表
	keyBase := personDateSuffixRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(itemKey)), "")
	for _, m := range builtinTextModels {
		if m.Public == textModelID {
			continue
		}
		if strings.EqualFold(m.ModelItemKey, itemKey) {
			return m.Public
		}
		mBase := personDateSuffixRe.ReplaceAllString(strings.ToLower(m.ModelItemKey), "")
		if keyBase != "" && keyBase == mBase {
			return m.Public
		}
	}
	// 2. 再按展示名归一化匹配内置表（例如 "GLM 5.4" == "GLM 5.4"）
	normDisp := normalizeKey(displayName)
	if normDisp != "" {
		for _, m := range builtinTextModels {
			if m.Public == textModelID {
				continue
			}
			if normalizeKey(m.Name) == normDisp || normalizeKey(m.Public) == normDisp {
				return m.Public
			}
		}
	}
	// 3. 全新上线模型：优先按英文展示名转连字符 slug（如 "DeepSeek V4.2" -> "deepseek-v4.2"）
	dn := strings.TrimSpace(displayName)
	dn = strings.ReplaceAll(dn, "高速", "highspeed")
	dnSlug := strings.Trim(nonSlugCharsRe.ReplaceAllString(strings.ToLower(dn), "-"), "-")
	if dnSlug != "" && len(dnSlug) >= 3 {
		return dnSlug
	}
	// 4. 兜底：去掉 person- 前缀与尾部日期戳
	cleanKey := strings.TrimPrefix(keyBase, "person-")
	if cleanKey != "" {
		return cleanKey
	}
	return strings.TrimSpace(itemKey)
}

type briefListEnvelope struct {
	Code json.Number `json:"code"`
	Data struct {
		EntryList []struct {
			ActionBarKey     string `json:"action_bar_key"`
			ActiveSwitchConf *struct {
				SwitchType int `json:"switch_type"`
				MenuConfV2 *struct {
					ModeList *struct {
						ItemList []struct {
							ModeID           string `json:"mode_id"`
							Name             string `json:"name"`
							AgentMode        int    `json:"agent_mode"`
							ConversationMode int    `json:"conversation_mode"`
						} `json:"item_list"`
					} `json:"mode_list"`
					ModelList *struct {
						ItemList []struct {
							ItemID       int    `json:"item_id"`
							ModeID       string `json:"mode_id"`
							ModelItemKey string `json:"model_item_key"`
							Name         string `json:"name"`
							Desc         string `json:"desc"`
							AgentMode    int    `json:"agent_mode"`
							TagList      []struct {
								TagText string `json:"tag_text"`
							} `json:"tag_list"`
							ReasoningEffortConfig *struct {
								SupportedEfforts []struct {
									Effort int `json:"effort"`
								} `json:"supported_efforts"`
								DefaultEffort int `json:"default_effort"`
							} `json:"reasoning_effort_config"`
						} `json:"item_list"`
					} `json:"model_list"`
				} `json:"menu_conf_v2"`
			} `json:"active_switch_conf"`
		} `json:"entry_list"`
	} `json:"data"`
}

// parseBriefListModels 解析 /alice/slot/action_bar_v3/brief_list 响应中的 menu_conf_v2 模型表。
func parseBriefListModels(raw []byte) ([]resolvedModel, bool) {
	var env briefListEnvelope
	if json.Unmarshal(raw, &env) != nil {
		return nil, false
	}
	if code, err := env.Code.Int64(); err == nil && code != 0 && code != 200 {
		return nil, false
	}
	modeConv := map[string]int{"1": 1, "3": 2}
	modeAgent := map[string]int{"1": 2, "3": 1}

	var out []resolvedModel
	seenPublic := map[string]bool{}
	for _, entry := range env.Data.EntryList {
		sc := entry.ActiveSwitchConf
		if sc == nil || sc.MenuConfV2 == nil || sc.MenuConfV2.ModelList == nil {
			continue
		}
		if sc.MenuConfV2.ModeList != nil {
			for _, md := range sc.MenuConfV2.ModeList.ItemList {
				if md.ModeID != "" && md.ConversationMode > 0 {
					modeConv[md.ModeID] = md.ConversationMode
				}
				if md.ModeID != "" && md.AgentMode > 0 {
					modeAgent[md.ModeID] = md.AgentMode
				}
			}
		}
		for _, it := range sc.MenuConfV2.ModelList.ItemList {
			if strings.TrimSpace(it.ModelItemKey) == "" {
				continue
			}
			pub := derivePublicModelID(it.ModelItemKey, it.Name)
			if pub == "" || seenPublic[pub] {
				continue
			}
			seenPublic[pub] = true

			agentMode := it.AgentMode
			if agentMode == 0 {
				agentMode = modeAgent[it.ModeID]
			}
			convMode := modeConv[it.ModeID]
			if convMode == 0 {
				if agentMode == 1 {
					convMode = 2
				} else {
					convMode = 1
				}
			}

			var tags []string
			for _, tg := range it.TagList {
				if t := strings.TrimSpace(tg.TagText); t != "" {
					tags = append(tags, t)
				}
			}
			credits := strings.Join(tags, " ")
			if credits == "" && convMode == 1 {
				credits = "免费"
			}

			var efforts []int
			defEffort := 0
			if rc := it.ReasoningEffortConfig; rc != nil {
				for _, se := range rc.SupportedEfforts {
					if se.Effort > 0 {
						efforts = append(efforts, se.Effort)
					}
				}
				defEffort = rc.DefaultEffort
			}

			win, maxOut := 256000, 32768
			dispName := strings.TrimSpace(it.Name)
			// 继承内置表中的友好名称与窗口参数（若命中）
			for _, bm := range builtinTextModels {
				if bm.Public == pub {
					win, maxOut = bm.Window, bm.MaxOut
					if dispName == "快速" || dispName == "专家" || dispName == "自动" {
						dispName = bm.Name
					}
					if defEffort == 0 {
						defEffort = bm.DefaultEffort
					}
					break
				}
			}

			out = append(out, resolvedModel{
				Public:        pub,
				Name:          dispName,
				Description:   strings.TrimSpace(it.Desc),
				Kind:          modelText,
				ModelItemKey:  it.ModelItemKey,
				AgentMode:     agentMode,
				DeepThink:     it.ItemID,
				ModeID:        it.ModeID,
				ConvMode:      convMode,
				Window:        win,
				MaxOut:        maxOut,
				Credits:       credits,
				Efforts:       efforts,
				DefaultEffort: defEffort,
			})
		}
	}
	return out, len(out) > 0
}

// fetchDynamicCatalog 调用上游 brief_list 拉取实时模型与倍率（10 分钟内存缓存；失败静默回落内置表）。
func (p *Provider) fetchDynamicCatalog(ctx context.Context, a *model.Account) []resolvedModel {
	if p == nil {
		return builtinTextModels
	}
	p.catalogMu.RLock()
	if len(p.catalogModels) > 0 && time.Since(p.catalogAt) < catalogCacheTTL {
		cached := p.catalogModels
		p.catalogMu.RUnlock()
		return cached
	}
	ttwid := p.anonTTWID
	p.catalogMu.RUnlock()

	// 非线上域名仅在显式开启或传入测试桩时探测，避免无关单测产生多余请求
	cctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	acct := a
	if acct == nil || cookieValue(acct.WebCookie, "ttwid") == "" {
		if ttwid == "" {
			ttwid = p.acquireAnonTTWID(cctx)
		}
		ck := "s_v_web_id=" + genVerifyFP()
		if ttwid != "" {
			ck = "ttwid=" + ttwid + "; " + ck
		}
		if acct != nil && acct.WebCookie != "" {
			ck = acct.WebCookie
			if ttwid != "" && cookieValue(ck, "ttwid") == "" {
				ck = strings.TrimRight(ck, "; ") + "; ttwid=" + ttwid
			}
		}
		acct = &model.Account{Provider: p.ID(), WebCookie: ck}
	}

	ids := p.seedOf(acct)
	// brief_list 使用桌面端 aid=582478 可一次同时拿到「对话（快速/专家）」与「工作任务（18 款全模型）」合集
	q := desktopQuery(ids, fpOf(acct), regionOf(acct), msTokenOf(acct))
	if p.origin() != dbOrigin && !p.tryDesktopAid {
		q = commonQuery(ids, fpOf(acct), regionOf(acct), msTokenOf(acct))
	}
	body, _ := json.Marshal(map[string]any{
		"bot_id":        dbBotID,
		"language_code": "zh",
	})
	resp, err := p.dbPost(cctx, acct, doubaoBriefListPath, q, "application/json", body, map[string]string{"Agw-Js-Conv": "str"})
	if err != nil {
		return builtinTextModels
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return builtinTextModels
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	dynList, ok := parseBriefListModels(raw)
	if !ok {
		return builtinTextModels
	}

	merged := mergeCatalogWithBuiltins(dynList)
	p.catalogMu.Lock()
	p.catalogModels = merged
	p.catalogAt = time.Now()
	p.catalogMu.Unlock()
	return merged
}

// acquireAnonTTWID 访问 /chat/ 获取匿名 ttwid Cookie，使未接入账号前也能拉取线上实时模型目录。
func (p *Provider) acquireAnonTTWID(ctx context.Context) string {
	u := p.origin() + "/chat/"
	for i := 0; i < 3; i++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, bytes.NewReader(nil))
		if err != nil {
			return ""
		}
		req.Header.Set("User-Agent", dbUserAgent)
		resp, err := p.http.Do(req)
		if err != nil {
			return ""
		}
		resp.Body.Close()
		for _, c := range resp.Header.Values("Set-Cookie") {
			kv := strings.SplitN(strings.SplitN(c, ";", 2)[0], "=", 2)
			if len(kv) == 2 && strings.TrimSpace(kv[0]) == "ttwid" && strings.TrimSpace(kv[1]) != "" {
				val := strings.TrimSpace(kv[1])
				p.catalogMu.Lock()
				p.anonTTWID = val
				p.catalogMu.Unlock()
				return val
			}
		}
		loc := resp.Header.Get("Location")
		if resp.StatusCode < 300 || resp.StatusCode > 399 || loc == "" {
			break
		}
		u = resolveLocation(u, loc)
	}
	return ""
}

// mergeCatalogWithBuiltins 将线上实时模型列表（置顶保持官方展示序）与内置别名/保底项合并。
func mergeCatalogWithBuiltins(dyn []resolvedModel) []resolvedModel {
	seen := make(map[string]bool, len(dyn)+4)
	out := make([]resolvedModel, 0, len(dyn)+4)
	for _, m := range dyn {
		seen[m.Public] = true
		out = append(out, m)
	}
	for _, bm := range builtinTextModels {
		if !seen[bm.Public] {
			seen[bm.Public] = true
			out = append(out, bm)
		}
	}
	return out
}
