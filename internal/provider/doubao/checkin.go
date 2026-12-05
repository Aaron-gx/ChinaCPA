package doubao

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"chinacpa/internal/model"
	"chinacpa/internal/provider"
)

// 豆包桌面端推送激励气泡使用的国内卡片组 ID（biz.pak rid=9820 QU.checkin）。
// 注意：正常冷启动侧边栏签到气泡请求体为 {"scene":"cold_start"}（返回 chosen_type=3 landing_cards），
// 激励徽章回退路径才携带 target_card_group_id；本模块同时兼容两条路径。
const (
	doubaoCheckinGroup        = "g_1229d8e3a1becc5ab073ebf150db7104"
	doubaoDefaultCheckinScene = "pc_incentive_task_mvp_v3"
)

const (
	doubaoBasicLaunchPath   = "/alice/basic/launch"
	doubaoLandingPath       = "/alice/ug/campaign/landing/get"
	doubaoCheckinPath       = "/alice/ug/campaign/landing/checkin"
	doubaoLandingReportPath = "/alice/ug/campaign/landing/report"
	doubaoQuotaRecordsPath  = "/alice/ug/campaign/quota/records/"
	doubaoCampaignV3Path    = "/alice/ug/campaign/v3/detail/"
)

var (
	htmlTagStripRe        = regexp.MustCompile(`<[^>]+>`)
	checkinTitleCreditsRe = regexp.MustCompile(`(\d+)\s*(?:额度|积分)`)
)

// campaignQueries 按环境返回候选 query：
// 线上真实域名依次尝试豆包桌面端 aid=582478、豆包工作 aid=1044603，最后回退网页 aid=497858；
// 本地测试桩优先走默认 aid=497858 以兼容既有单测契约。
func (p *Provider) campaignQueries(a *model.Account) []url.Values {
	ids := p.ensureRegisteredDevice(context.Background(), a)
	fp, region, ms := fpOf(a), regionOf(a), msTokenOf(a)
	dq := desktopQuery(ids, fp, region, ms)
	wkq := workQuery(ids, fp, region, ms)
	wq := commonQuery(ids, fp, region, ms)
	if p.origin() == dbOrigin {
		if ids.ClientAid == dbWorkAid {
			return []url.Values{wkq, dq, wq}
		}
		return []url.Values{dq, wkq, wq}
	}
	if p.tryDesktopAid {
		return []url.Values{wq, dq, wkq}
	}
	return []url.Values{wq}
}

// Checkin 读取桌面端签到活动（兼容 chosen_type=3 新版 daily_signin 卡片与 chosen_type=1/2 旧版落地页），
// 领取后确认生效并提取奖励额度（如 +200 额度）；若当日已在豆包客户端签过到，通过激励流水记录自动识别为「今天已签到」。
func (p *Provider) Checkin(ctx context.Context, a *model.Account) (*model.CheckinResult, error) {
	if a.Nickname == "" && (p.origin() == dbOrigin || p.tryDesktopAid) {
		p.populateAccountProfile(ctx, a)
	}
	queries := p.campaignQueries(a)
	var (
		landing  campaignResult
		usedQ    url.Values
		firstErr error
	)
	for i, q := range queries {
		res, err := p.fetchCheckinLandingWithQuery(ctx, a, q)
		if err != nil {
			if i == 0 {
				firstErr = err
			}
			if pe, ok := err.(*provider.Error); ok && pe.Kind == provider.ErrAuth {
				return nil, err
			}
			continue
		}
		landing, usedQ = res, q
		firstErr = nil
		if res.checkedIn || res.available {
			break
		}
	}
	if firstErr != nil && usedQ == nil {
		return nil, firstErr
	}
	if landing.checkedIn {
		msg := "今天已签到"
		if landing.credits > 0 {
			msg = fmt.Sprintf("今天已签到 (+%d 额度)", landing.credits)
		}
		return &model.CheckinResult{OK: true, Already: true, Message: msg, CreditsEarned: landing.credits}, nil
	}
	if !landing.available {
		// 当日若已在豆包/豆包工作客户端签完，cold_start landing/get 会返回 chosen_type=0 空卡片；
		// 依次查询 /alice/ug/campaign/quota/records/ 与 /alice/ug/campaign/v3/detail/ 核验今日签到状态。
		if p.origin() == dbOrigin || p.tryDesktopAid {
			if earned, ok := p.checkTodayQuotaRecord(ctx, a, queries[0]); ok {
				msg := "今天已签到"
				if earned > 0 {
					msg = fmt.Sprintf("今天已签到 (+%d 额度)", earned)
				}
				return &model.CheckinResult{OK: true, Already: true, Message: msg, CreditsEarned: earned}, nil
			}
			if v3Checked, v3Avail, v3Credits := p.fetchCampaignV3DailySignin(ctx, a, queries[0]); v3Checked {
				msg := "今天已签到"
				if v3Credits > 0 {
					msg = fmt.Sprintf("今天已签到 (+%d 额度)", v3Credits)
				}
				return &model.CheckinResult{OK: true, Already: true, Message: msg, CreditsEarned: v3Credits}, nil
			} else if v3Avail {
				landing.available = true
				landing.fromCards = true
				landing.scene = doubaoDefaultCheckinScene
				if v3Credits > 0 {
					landing.credits = v3Credits
				}
				usedQ = queries[0]
			}
		}
		if !landing.available {
			return &model.CheckinResult{Info: true, Message: "当前账号暂无可用的豆包签到活动"}, nil
		}
	}

	// 对齐客户端 SidebarPopup (rid=10448 eB)：点击卡片按钮时异步上报一次曝光点击事件
	if landing.cardID != "" && p.origin() == dbOrigin {
		p.reportCheckinClick(ctx, a, usedQ, landing.cardID, landing.buttonID)
	}

	// 构造 DailyCheckIn 请求体候选（对齐客户端 biz.pak rid=10447 ep + rid=10448 VNo.is）：
	// 真实桌面端从 POST /alice/basic/launch 的 data.ug_campaign_info.campaign_group_code
	// 读取活动组码（实测为 "pc_incentive_task_mvp_v3"），作为 DailyCheckIn({scene}) 的参数。
	scene := landing.scene
	if scene == "" && (p.origin() == dbOrigin || p.tryDesktopAid) {
		scene = p.fetchBasicLaunchCampaignCode(ctx, a, usedQ)
	}
	var sceneCandidates []string
	addScene := func(s string) {
		for _, ex := range sceneCandidates {
			if ex == s {
				return
			}
		}
		sceneCandidates = append(sceneCandidates, s)
	}
	if scene != "" {
		addScene(scene)
	}
	if landing.fromCards {
		addScene(doubaoDefaultCheckinScene)
		addScene(doubaoCheckinGroup)
	} else {
		addScene(doubaoCheckinGroup)
		addScene(doubaoDefaultCheckinScene)
	}
	var bodies [][]byte
	for _, sc := range sceneCandidates {
		b, _ := json.Marshal(map[string]string{"scene": sc})
		bodies = append(bodies, b)
	}
	bodies = append(bodies, []byte("{}"))

	var (
		result        campaignResult
		explicitFalse bool
		claimErr      error
	)
	for i, body := range bodies {
		reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		resp, err := p.dbPost(reqCtx, a, doubaoCheckinPath, usedQ, "application/json", body, map[string]string{"Agw-Js-Conv": "str"})
		if err != nil {
			cancel()
			if i == 0 {
				claimErr = err
			}
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		cancel()
		if err := p.checkinHTTPError(resp.StatusCode, raw); err != nil {
			if pe, ok := err.(*provider.Error); ok && pe.Kind == provider.ErrAuth {
				return nil, err
			}
			if i == 0 {
				claimErr = err
			}
			continue
		}
		res, expFalse, perr := parseCampaignResult(raw)
		if perr != nil {
			if i == 0 {
				claimErr = perr
			}
			// 线上域名遇到 710010702（缺少原生客户端 BDTicket 签名）无需重复裸发
			if p.origin() == dbOrigin && (provider.AsError(perr).Code == "710010702" || strings.Contains(perr.Error(), "710010702")) {
				break
			}
			continue
		}
		result, explicitFalse, claimErr = res, expFalse, nil
		if res.checkedIn || expFalse {
			break
		}
	}
	if claimErr != nil {
		// 当纯 HTTP 请求触发 710010702 时：
		//  1) 先复核激励流水确认是否刚在登录会话内完成签到；
		//  2) 静默拉起带 BDTicket 签名的桌面客户端实例（--no-startup-window，零弹窗）完成全自动签到并回写 Cookie；
		//  3) 若仍返回 710010702（如旧版未走 Doubao.exe 签发 BDTicket tssign 票据的会话），明确提示重扫一次完成票据绑定。
		if provider.AsError(claimErr).Code == "710010702" || strings.Contains(claimErr.Error(), "710010702") {
			if earned, ok := p.checkTodayQuotaRecord(ctx, a, usedQ); ok {
				msg := "今天已签到"
				if earned > 0 {
					msg = fmt.Sprintf("今天已签到 (+%d 额度)", earned)
				}
				return &model.CheckinResult{OK: true, Already: true, Message: msg, CreditsEarned: earned}, nil
			}
			reward := landing.credits
			if reward <= 0 {
				reward = 200
			}
			if p.origin() == dbOrigin || p.cdpTestPort > 0 {
				claimed, earned, cerr := p.claimCheckinViaCDP(ctx, a, usedQ, firstNonEmptyStr(scene, doubaoDefaultCheckinScene), reward)
				if claimed {
					if earned <= 0 {
						earned = reward
					}
					return &model.CheckinResult{
						OK:            true,
						Message:       fmt.Sprintf("签到成功 +%d 额度", earned),
						CreditsEarned: earned,
					}, nil
				}
				if cerr != nil && strings.Contains(cerr.Error(), "710010702") {
					idsNow := p.seedOf(a)
					hasBDTicket := false
					if strings.TrimSpace(idsNow.ProfileDir) != "" {
						if _, stErr := os.Stat(filepath.Join(idsNow.ProfileDir, "bdticket", "BDTicketData")); stErr == nil {
							hasBDTicket = true
						}
					}
					if hasBDTicket {
						return &model.CheckinResult{
							OK:      false,
							Message: fmt.Sprintf("豆包官方签到服务异常(710010702 系统错误)，后台每 15 分钟自动重试领 +%d 额度", reward),
						}, nil
					}
					return &model.CheckinResult{
						OK:      false,
						Message: fmt.Sprintf("待领 +%d 额度：当前会话缺少客户端安全票据，请点上方「豆包 Doubao」扫码重登一次完成绑定，绑定后每日全自动签到", reward),
					}, nil
				}
				return &model.CheckinResult{
					OK:      false,
					Message: fmt.Sprintf("豆包自动签到未完成（%v），稍后将自动重试", cerr),
				}, nil
			}
			return &model.CheckinResult{
				OK:      false,
				Message: fmt.Sprintf("待领 +%d 额度：请点上方「豆包 Doubao」重扫一次升级桌面安全票据", reward),
			}, nil
		}
		return nil, claimErr
	}

	if !result.checkedIn && !explicitFalse {
		// 若签到接口返回 0 但未直出 checked_in 字段，优先查今日激励流水或回查 landing 确认
		if earned, ok := p.checkTodayQuotaRecord(ctx, a, usedQ); ok {
			result.checkedIn = true
			if result.credits == 0 {
				result.credits = earned
			}
		} else if verify, verr := p.fetchCheckinLandingWithQuery(ctx, a, usedQ); verr == nil && verify.checkedIn {
			result.checkedIn = true
			if result.credits == 0 {
				result.credits = verify.credits
			}
		}
	}
	if result.checkedIn {
		earned := result.credits
		if earned <= 0 {
			earned = landing.credits
		}
		msg := "签到成功"
		if earned > 0 {
			msg = fmt.Sprintf("签到成功 +%d 额度", earned)
		}
		return &model.CheckinResult{OK: true, Message: msg, CreditsEarned: earned}, nil
	}
	return &model.CheckinResult{OK: false, Message: "豆包签到未确认，稍后将自动重试"}, nil
}

type campaignResult struct {
	checkedIn bool
	available bool
	fromCards bool
	scene     string
	cardID    string
	buttonID  string
	credits   int64
}

func (p *Provider) fetchCheckinLanding(ctx context.Context, a *model.Account) (campaignResult, error) {
	return p.fetchCheckinLandingWithQuery(ctx, a, p.campaignQueries(a)[0])
}

func (p *Provider) fetchCheckinLandingWithQuery(ctx context.Context, a *model.Account, q url.Values) (campaignResult, error) {
	// 真实桌面端冷启动请求体为 {"scene":"cold_start"}（不传 target_card_group_id，返回 chosen_type=3 daily_signin 卡片）；
	// 激励徽章与本地测试桩请求体含 target_card_group_id。桌面 aid 下优先走 cold_start，未命中再回退卡片组查询。
	coldBody := []byte(`{"scene":"cold_start"}`)
	groupBody, _ := json.Marshal(map[string]any{
		"scene":                "cold_start",
		"target_card_group_id": doubaoCheckinGroup,
		"badge_counts":         map[string]int{"incentive": 1},
	})
	var payloads [][]byte
	if q.Get("aid") == dbDesktopAid || q.Get("aid") == dbWorkAid {
		payloads = [][]byte{coldBody, groupBody}
	} else if p.origin() == dbOrigin {
		payloads = [][]byte{groupBody, coldBody}
	} else {
		payloads = [][]byte{groupBody}
	}

	var (
		lastRes  campaignResult
		firstErr error
	)
	for i, body := range payloads {
		reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		resp, err := p.dbPost(reqCtx, a, doubaoLandingPath, q, "application/json", body, map[string]string{"Agw-Js-Conv": "str"})
		if err != nil {
			cancel()
			if i == 0 {
				firstErr = err
			}
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		cancel()
		if err := p.checkinHTTPError(resp.StatusCode, raw); err != nil {
			if pe, ok := err.(*provider.Error); ok && pe.Kind == provider.ErrAuth {
				return campaignResult{}, err
			}
			if i == 0 {
				firstErr = err
			}
			continue
		}
		res, err := parseCampaignLanding(raw)
		if err != nil {
			if i == 0 {
				firstErr = err
			}
			continue
		}
		lastRes = res
		firstErr = nil
		if res.checkedIn || res.available {
			return res, nil
		}
	}
	if firstErr != nil {
		return campaignResult{}, firstErr
	}
	return lastRes, nil
}

func (p *Provider) fetchBasicLaunchCampaignCode(ctx context.Context, a *model.Account, q url.Values) string {
	lctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	resp, err := p.dbPost(lctx, a, doubaoBasicLaunchPath, q, "application/json", []byte("{}"), map[string]string{"Agw-Js-Conv": "str"})
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return ""
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	var parsed struct {
		Data struct {
			UgCampaignInfo struct {
				CampaignGroupCode string `json:"campaign_group_code"`
			} `json:"ug_campaign_info"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Data.UgCampaignInfo.CampaignGroupCode)
}

func (p *Provider) reportCheckinClick(ctx context.Context, a *model.Account, q url.Values, cardID, buttonID string) {
	rctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	ce := map[string]string{
		"card_id":  cardID,
		"event_id": newUUID(),
	}
	if buttonID != "" {
		ce["button_id"] = buttonID
	}
	body, _ := json.Marshal(map[string]any{
		"event_type":     "user_operate",
		"biz_event_name": "check_in",
		"card_event":     ce,
	})
	resp, err := p.dbPost(rctx, a, doubaoLandingReportPath, q, "application/json", body, map[string]string{"Agw-Js-Conv": "str"})
	if err == nil && resp != nil {
		resp.Body.Close()
	}
}

// fetchCampaignV3DailySignin 查询 /alice/ug/campaign/v3/detail/ 中的 daily_signin 任务状态作为兜底核验。
func (p *Provider) fetchCampaignV3DailySignin(ctx context.Context, a *model.Account, q url.Values) (checkedToday, available bool, reward int64) {
	vctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"campaign_group_code": doubaoDefaultCheckinScene})
	resp, err := p.dbPost(vctx, a, doubaoCampaignV3Path, q, "application/json", body, map[string]string{"Agw-Js-Conv": "str"})
	if err != nil {
		return false, false, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return false, false, 0
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	var parsed struct {
		Code json.Number `json:"code"`
		Data struct {
			Tasks []struct {
				CampaignCode string `json:"campaign_code"`
				TaskKind     string `json:"task_kind"`
				DailyCheckin *struct {
					CheckedInToday bool `json:"checked_in_today"`
					Reward         struct {
						RewardAmount any `json:"reward_amount"`
					} `json:"reward"`
				} `json:"daily_checkin"`
			} `json:"tasks"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return false, false, 0
	}
	if code, err := parsed.Code.Int64(); err == nil && code != 0 && code != 200 {
		return false, false, 0
	}
	for _, t := range parsed.Data.Tasks {
		if (t.CampaignCode == "daily_signin" || t.TaskKind == "daily_signin") && t.DailyCheckin != nil {
			amt, _ := parseFormattedInt(t.DailyCheckin.Reward.RewardAmount)
			return t.DailyCheckin.CheckedInToday, !t.DailyCheckin.CheckedInToday, amt
		}
	}
	return false, false, 0
}

// checkTodayQuotaRecord 查询 /alice/ug/campaign/quota/records/ 判断北京时间今日是否已有签到奖励入账。
func (p *Provider) checkTodayQuotaRecord(ctx context.Context, a *model.Account, q url.Values) (int64, bool) {
	rctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	resp, err := p.dbPost(rctx, a, doubaoQuotaRecordsPath, q, "application/json", []byte(`{"page_size":10}`), map[string]string{"Agw-Js-Conv": "str"})
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return 0, false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	var parsed struct {
		Code json.Number `json:"code"`
		Data struct {
			Records []struct {
				Amount       any    `json:"amount"`
				CreateTimeMs int64  `json:"create_time_ms"`
				TaskCode     string `json:"task_code"`
				TaskName     string `json:"task_name"`
			} `json:"records"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return 0, false
	}
	if code, err := parsed.Code.Int64(); err == nil && code != 0 && code != 200 {
		return 0, false
	}
	cst := time.FixedZone("CST", 8*3600)
	nowCST := time.Now().In(cst)
	y, m, d := nowCST.Date()
	for _, rec := range parsed.Data.Records {
		if rec.CreateTimeMs <= 0 {
			continue
		}
		if rec.TaskCode != "daily_signin" && !strings.Contains(rec.TaskName, "签到") {
			continue
		}
		ry, rm, rd := time.UnixMilli(rec.CreateTimeMs).In(cst).Date()
		if ry == y && rm == m && rd == d {
			amt, _ := parseFormattedInt(rec.Amount)
			return amt, true
		}
	}
	return 0, false
}

func (p *Provider) checkinHTTPError(status int, raw []byte) error {
	if status == http.StatusUnauthorized || status == http.StatusForbidden ||
		(status >= 300 && status < 400) {
		return authExpiredError(status, string(raw))
	}
	if status >= 400 {
		return &provider.Error{Kind: classifyStatus(status), Status: status,
			Msg: fmt.Sprintf("豆包签到接口 HTTP %d: %s", status, truncateRunes(string(raw), 200))}
	}
	return nil
}

// parseCampaignLanding 解析 /alice/ug/campaign/landing/get（对齐客户端 biz.pak rid=10448）：
// chosen_type:
//   - 0 = None
//   - 1 = MainPage（旧版待签到页 main_page_info）
//   - 2 = CompleteCheckinPage（旧版今日已签完 complete_page_info）
//   - 3 = Cards（新版侧边栏气泡卡片 landing_cards：CardStyle=1 Sandwitch 待签，CardStyle=2/card_code=auto_checkin 已自动签）。
func parseCampaignLanding(raw []byte) (campaignResult, error) {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return campaignResult{}, fmt.Errorf("豆包签到资格响应解析失败: %w", err)
	}
	if err := campaignCodeError(root); err != nil {
		return campaignResult{}, err
	}
	r := campaignResult{scene: findCampaignScene(root)}
	dataMap, _ := root.(map[string]any)["data"].(map[string]any)
	r.checkedIn = directBool(dataMap, "checked_in")
	hasBtn := hasCheckinButton(root)

	if !r.checkedIn && dataMap != nil {
		if chosen, ok := numberValue(dataMap["chosen_type"]); ok {
			switch chosen {
			case 1:
				if dataMap["main_page_info"] != nil || hasBtn {
					r.available = true
				}
			case 2:
				if !hasBtn && dataMap["main_page_info"] == nil && dataMap["complete_page_info"] != nil {
					r.checkedIn = true
				}
			case 3:
				r.fromCards = true
				if cards, ok := dataMap["landing_cards"].([]any); ok {
					for _, item := range cards {
						cm, ok := item.(map[string]any)
						if !ok {
							continue
						}
						code, _ := cm["card_code"].(string)
						style, _ := numberValue(cm["CardStyle"])
						if style == 0 {
							style, _ = numberValue(cm["card_style"])
						}
						if code == "auto_checkin" || style == 2 {
							r.checkedIn = true
							break
						}
						if code == "daily_signin" || hasCheckinButton(cm) {
							r.available = true
							r.cardID, _ = cm["card_id"].(string)
							if btns, bok := cm["buttons"].([]any); bok {
								for _, b := range btns {
									if bm, ok := b.(map[string]any); ok {
										if it, ok := numberValue(bm["interaction_type"]); ok && it == 2 {
											r.buttonID, _ = bm["button_id"].(string)
											break
										}
									}
								}
							}
							break
						}
					}
				}
			}
		}
	}

	r.credits = findCredits(root)
	if r.credits == 0 {
		r.credits = findCreditsFromCopy(root)
	}
	r.available = r.available || r.checkedIn || r.scene != "" || hasBtn
	return r, nil
}

func parseCampaignResult(raw []byte) (res campaignResult, explicitFalse bool, err error) {
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return campaignResult{}, false, fmt.Errorf("豆包签到领取响应解析失败: %w", err)
	}
	if err := campaignCodeError(root); err != nil {
		return campaignResult{}, false, err
	}
	data, _ := root.(map[string]any)["data"]
	checked := directBool(data, "checked_in")
	if dm, ok := data.(map[string]any); ok {
		if _, exists := dm["checked_in"]; exists && !checked {
			explicitFalse = true
		}
	}
	credits := findCredits(data)
	if credits == 0 {
		credits = findCreditsFromCopy(data)
	}
	return campaignResult{checkedIn: checked, credits: credits}, explicitFalse, nil
}

func findCreditsFromCopy(v any) int64 {
	var credits int64
	walkJSON(v, func(key string, value any) bool {
		s, ok := value.(string)
		if !ok || s == "" {
			return true
		}
		k := strings.ToLower(strings.ReplaceAll(key, "_", ""))
		if k == "title" || k == "subtitle" || k == "content" || k == "text" {
			// 先剥离富文本高亮标签（如 "今日签到领 <font type='highlight'>200</font> 额度"）
			clean := htmlTagStripRe.ReplaceAllString(s, "")
			if m := checkinTitleCreditsRe.FindStringSubmatch(clean); len(m) == 2 {
				if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n > 0 {
					credits = n
					return false
				}
			}
		}
		return true
	})
	return credits
}

func campaignCodeError(root any) error {
	m, ok := root.(map[string]any)
	if !ok {
		return &provider.Error{Kind: provider.ErrUpstream, Msg: "豆包签到响应格式错误"}
	}
	if code, exists := m["code"]; exists {
		if n, ok := numberValue(code); ok && n != 0 && n != 200 {
			raw, _ := json.Marshal(root)
			if err := classifyJSONErrorBody(string(raw)); err != nil {
				return err
			}
			msg := findText(m)
			return &provider.Error{Kind: provider.ErrUpstream, Code: fmt.Sprint(n),
				Msg: "豆包签到活动接口返回错误: " + truncateRunes(msg, 160)}
		}
	}
	return nil
}

func findCampaignScene(v any) string {
	if scene := findStringField(v, "campaigngroupcode"); scene != "" {
		return scene
	}
	return findStringField(v, "scene")
}

func findStringField(v any, field string) string {
	var result string
	walkJSON(v, func(key string, value any) bool {
		if strings.ToLower(strings.ReplaceAll(key, "_", "")) == field {
			if s, ok := value.(string); ok && strings.TrimSpace(s) != "" {
				result = strings.TrimSpace(s)
				return false
			}
		}
		return true
	})
	return result
}

func hasCheckinButton(v any) bool {
	found := false
	walkJSON(v, func(key string, value any) bool {
		k := strings.ToLower(strings.ReplaceAll(key, "_", ""))
		if k == "interactiontype" || k == "buttontype" {
			if n, ok := numberValue(value); ok && n == 2 {
				found = true
				return false
			}
			s, _ := value.(string)
			if strings.Contains(strings.ToLower(s), "check") || strings.Contains(s, "签到") {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func directBool(v any, key string) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	value, ok := m[key]
	if !ok {
		return false
	}
	if b, ok := value.(bool); ok {
		return b
	}
	if n, ok := numberValue(value); ok {
		return n != 0
	}
	if s, ok := value.(string); ok {
		return s == "1" || strings.EqualFold(s, "true")
	}
	return false
}

func findCredits(v any) int64 {
	var credits int64
	walkJSON(v, func(key string, value any) bool {
		k := strings.ToLower(strings.ReplaceAll(key, "_", ""))
		switch k {
		case "credits", "creditsearned", "rewardamount", "rewardcredits", "amount", "rewardnum", "creditnum":
			if n, ok := parseFormattedInt(value); ok && n > 0 {
				credits = n
				return false
			}
		}
		return true
	})
	return credits
}

func findText(v any) string {
	var text string
	walkJSON(v, func(key string, value any) bool {
		if text != "" {
			return false
		}
		if s, ok := value.(string); ok {
			k := strings.ToLower(strings.ReplaceAll(key, "_", ""))
			if k == "msg" || k == "message" || k == "title" || k == "content" || k == "text" {
				text = s
				return false
			}
		}
		return true
	})
	return text
}

func numberValue(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), n == float64(int64(n))
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case string:
		var i int64
		_, err := fmt.Sscan(strings.TrimSpace(n), &i)
		return i, err == nil
	default:
		return 0, false
	}
}

func walkJSON(v any, visit func(string, any) bool) bool {
	switch t := v.(type) {
	case map[string]any:
		for key, value := range t {
			if !visit(key, value) || !walkJSON(value, visit) {
				return false
			}
		}
	case []any:
		for _, value := range t {
			if !walkJSON(value, visit) {
				return false
			}
		}
	}
	return true
}
