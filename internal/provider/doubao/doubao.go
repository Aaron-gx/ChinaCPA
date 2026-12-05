// Package doubao 实现豆包 / 豆包工作（www.doubao.com 网页与桌面端互通）provider：
// 静默桌面扫码登录（内嵌高清二维码 + BDTicket/DPoP 票据持久化，Cookie 导入兜底）、
// 每日 +200 额度全自动签到、工作任务实时额度查询（套餐 + 活动激励包）、
// 全系对话与工作任务模型（20+ 模型，支持 reasoning_effort 与函数工具调用）、
// Seedream 图片生成、Seedance 视频生成。
// 协议为「提交 + 轮询」模型：POST /chat/completion（SSE 读到 SSE_ACK 拿
// conversation_id）→ 轮询 POST /im/chain/single 取增量文本 / 生成产物。
// 协议依据：Doora v0.8.2 逆向（复刻与反代协议文档.md）+ 社区 doubao2api 实测。
package doubao

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"chinacpa/internal/model"
	"chinacpa/internal/provider"
)

const (
	dbUserAgent        = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/147.0.7727.149 Safari/537.36"
	dbDesktopUserAgent = dbUserAgent + " SamanthaDoubao/2.37.18"
	dbWorkUserAgent    = dbUserAgent + " SamanthaDoubaoWork/2.39.21"
)

// Provider 豆包实现。无浏览器依赖：扫码登录走字节 passport 协议（StartLogin，
// 打开链接 → 豆包 App 扫码 → 自动回调纳管）；生成请求以整串 Cookie + 生成的
// 设备标识直连网页 API（fp=s_v_web_id 随 Cookie 自带，msToken 可为空）。
type Provider struct {
	http *http.Client // 重定向不跟随：登录链路需手动收每跳 Set-Cookie；登录失效时上游会 302
	// apiOrigin 默认指向豆包网页 API；测试和本地协议回放可替换为模拟服务地址。
	apiOrigin     string
	tryDesktopAid bool // 测试桩显式启用桌面端/网页双 aid 回退探测

	// streamHTTP 同步对话内联 SSE 长连接专用：http.Client.Timeout 覆盖 Body 读取
	// 全程，30s 默认值会掐断流，这里不设请求级超时（靠 ctx 与空闲判定）。
	streamHTTP *http.Client

	// DataDir 数据根目录（持久化豆包桌面端无头会话配置目录 data/doubao_profiles/<uid>）
	DataDir string

	// ImageDailyLimit / VideoDailyLimit 每账号每日生成上限（本地计数，config 注入）
	ImageDailyLimit int64
	VideoDailyLimit int64

	// chatMu 同一账号串行提交（上游会话/风控约束；不同账号可并行）。
	chatMu     sync.Map // uid -> *sync.Mutex
	lastSubmit sync.Map // uid -> time.Time（单账号高频多轮工具调用节流）
	cdpMu      sync.Map // uid -> *sync.Mutex（串行访问单账号无头浏览器 profile 目录）

	cdpTestPort int // 单测注入本地模拟 CDP 调试端口（0 表示生产自动拉起无头客户端）

	// qrSessions 扫码登录会话表（StartLogin 建、PollLogin 驱动、面板扫码页只读）。
	qrMu       sync.Mutex
	qrSessions map[string]*qrSession

	// catalogMu 动态模型目录缓存（对齐客户端 /alice/slot/action_bar_v3/brief_list）。
	catalogMu     sync.RWMutex
	catalogModels []resolvedModel
	catalogAt     time.Time
	anonTTWID     string

	// convMu 多轮对话同会话映射缓存：同一对话跨多轮复用同一个豆包 conversation_id 追加消息，
	// 避免每轮对话都在侧边栏新建独立会话、重复上传全量上下文及触发高频新建会话风控。
	convMu       sync.Mutex
	convSessions map[string]*doubaoConvState
}

const (
	convSessionTTL = 6 * time.Hour
	convSessionMax = 512
)

type doubaoConvState struct {
	ConversationID   string
	SectionID        string
	LastMessageIndex *int64
	SyncedTurnCount  int    // 已同步到该豆包会话的非前导消息数（含上一轮生成的 assistant 回复）
	FirstUserAnchor  string // 首轮用户提问锚点（校验历史未被重写或清空）
	ToolsInjected    bool   // 该豆包会话内是否已注入过 <tools> 协议说明
	UpdatedAt        time.Time
}

// New 构造；imageLimit/videoLimit 为每日生成上限（<=0 用默认 50/10）。
func New(imageLimit, videoLimit int64) *Provider {
	if imageLimit <= 0 {
		imageLimit = 50
	}
	if videoLimit <= 0 {
		videoLimit = 10
	}
	baseTransport := func() *http.Transport {
		return &http.Transport{
			// 豆包为国内服务，显式禁用从环境变量读取海外系统代理（如 127.0.0.1:7897），避免出口 IP 漂移触发风控
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 15 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       15 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}
	return &Provider{
		http: &http.Client{
			Timeout:   30 * time.Second,
			Transport: baseTransport(),
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		apiOrigin: dbOrigin,
		streamHTTP: &http.Client{
			Timeout:   0,
			Transport: baseTransport(),
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		ImageDailyLimit: imageLimit,
		VideoDailyLimit: videoLimit,
		qrSessions:      map[string]*qrSession{},
		convSessions:    map[string]*doubaoConvState{},
	}
}

func (p *Provider) getConvState(key string) *doubaoConvState {
	if key == "" {
		return nil
	}
	p.convMu.Lock()
	defer p.convMu.Unlock()
	if p.convSessions == nil {
		return nil
	}
	st, ok := p.convSessions[key]
	if !ok || st == nil {
		return nil
	}
	if time.Since(st.UpdatedAt) > convSessionTTL {
		delete(p.convSessions, key)
		return nil
	}
	cp := *st
	if st.LastMessageIndex != nil {
		v := *st.LastMessageIndex
		cp.LastMessageIndex = &v
	}
	return &cp
}

func (p *Provider) putConvState(key string, st *doubaoConvState) {
	if key == "" || st == nil || st.ConversationID == "" {
		return
	}
	st.UpdatedAt = time.Now()
	p.convMu.Lock()
	defer p.convMu.Unlock()
	if p.convSessions == nil {
		p.convSessions = map[string]*doubaoConvState{}
	}
	if len(p.convSessions) >= convSessionMax {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range p.convSessions {
			if time.Since(v.UpdatedAt) > convSessionTTL {
				delete(p.convSessions, k)
				continue
			}
			if oldestKey == "" || v.UpdatedAt.Before(oldestAt) {
				oldestKey, oldestAt = k, v.UpdatedAt
			}
		}
		if len(p.convSessions) >= convSessionMax && oldestKey != "" {
			delete(p.convSessions, oldestKey)
		}
	}
	cp := *st
	if st.LastMessageIndex != nil {
		v := *st.LastMessageIndex
		cp.LastMessageIndex = &v
	}
	p.convSessions[key] = &cp
}

func (p *Provider) deleteConvState(key string) {
	if key == "" {
		return
	}
	p.convMu.Lock()
	if p.convSessions != nil {
		delete(p.convSessions, key)
	}
	p.convMu.Unlock()
}

func (p *Provider) origin() string {
	if p.apiOrigin != "" {
		return p.apiOrigin
	}
	return dbOrigin
}

func (p *Provider) ID() string          { return "doubao" }
func (p *Provider) DisplayName() string { return "豆包 Doubao" }

// lockAccount 单账号互斥锁。
func (p *Provider) lockAccount(uid string) *sync.Mutex {
	m, _ := p.chatMu.LoadOrStore(uid, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// paceAccountSubmit 对线上同一豆包账号的连续对话提交做平滑节流（最小间隔 1.5s），
// 防止 Agent 高频连续工具调用（毫秒级回传 tool_result）触发上游 710022002 rate limited。
func (p *Provider) paceAccountSubmit(ctx context.Context, uid string) bool {
	if p.origin() != dbOrigin || uid == "" {
		return true
	}
	const minGap = 1500 * time.Millisecond
	if prev, ok := p.lastSubmit.Load(uid); ok {
		if t, tok := prev.(time.Time); tok {
			if wait := minGap - time.Since(t); wait > 0 {
				if !waitPoll(ctx, wait) {
					return false
				}
			}
		}
	}
	p.lastSubmit.Store(uid, time.Now())
	return true
}

func (p *Provider) lockCDP(uid string) *sync.Mutex {
	m, _ := p.cdpMu.LoadOrStore(uid, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// ── 设备标识 / Cookie 工具 ───────────────────────────────

// seedOf 取（或生成）账号设备标识（生成形态对齐上游风控 SDK：device_id 16 位首位 7、
// web_id 19 位前缀 76）。
func (p *Provider) seedOf(a *model.Account) deviceIDs {
	if a.DoubaoSeed != "" {
		var ids deviceIDs
		if json.Unmarshal([]byte(a.DoubaoSeed), &ids) == nil && ids.DeviceID != "" {
			return ids
		}
	}
	ids := deviceIDs{DeviceID: genDeviceID(), WebID: genWebID()}
	if raw, err := json.Marshal(ids); err == nil {
		a.DoubaoSeed = string(raw)
	}
	return ids
}

// cookieValue 从账号 Cookie 串取字段（URL 解码尽力而为）。
func cookieValue(cookie, name string) string {
	for _, item := range strings.Split(cookie, ";") {
		kv := strings.SplitN(strings.TrimSpace(item), "=", 2)
		if len(kv) == 2 && kv[0] == name {
			return strings.TrimSpace(kv[1])
		}
	}
	return ""
}

// fpOf 设备指纹（s_v_web_id Cookie；风控关键字段，缺失上游会拒）。
func fpOf(a *model.Account) string { return cookieValue(a.WebCookie, "s_v_web_id") }

// msTokenOf 字节风控令牌（Cookie 里的 msToken）。缺失时返回空串——
// query 侧必须整个省略该参数，发空值会被上游判为伪造触发限流（710022002）。
func msTokenOf(a *model.Account) string { return cookieValue(a.WebCookie, "msToken") }

// regionOf 账号区域（cookie flow_user_country / store-country-code，兜底 CN）。
func regionOf(a *model.Account) string {
	for _, name := range []string{"flow_user_country", "store-country-code"} {
		if v := strings.ToUpper(cookieValue(a.WebCookie, name)); len(v) == 2 {
			return v
		}
	}
	return "CN"
}

// dbHeaders 通用请求头（同源页面 fetch 等价形态）。
func dbHeaders(a *model.Account, contentType string) map[string]string {
	h := map[string]string{
		"Content-Type": contentType,
		"User-Agent":   dbUserAgent,
		"Origin":       dbOrigin,
		"Referer":      dbOrigin + "/chat/",
		"Cookie":       a.WebCookie,
	}
	return h
}

func isTransientNetErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "eof") ||
		strings.Contains(msg, "forcibly closed") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe")
}

// dbPost POST JSON（SSE/JSON 通用；桌面端 aid=582478/1044603 自动携带 SamanthaDoubao 客户端 UA，遇到空闲连接 EOF 自动换新连接重试）。
func (p *Provider) dbPost(ctx context.Context, a *model.Account, path string, query url.Values, contentType string, body []byte, extra map[string]string) (*http.Response, error) {
	u := p.origin() + path + "?" + query.Encode()
	maxAttempts := 2
	if path == "/chat/completion" {
		maxAttempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		if attempt > 0 {
			req.Close = true
		}
		for k, v := range dbHeaders(a, contentType) {
			req.Header.Set(k, v)
		}
		switch query.Get("aid") {
		case dbWorkAid:
			ver := pick(query.Get("pc_version"), "2.39.21")
			req.Header.Set("User-Agent", dbUserAgent+" SamanthaDoubaoWork/"+ver)
			req.Header.Set("Referer", dbOrigin+"/pc/agent-explore")
		case dbDesktopAid:
			ver := pick(query.Get("pc_version"), "2.37.18")
			req.Header.Set("User-Agent", dbUserAgent+" SamanthaDoubao/"+ver)
			req.Header.Set("Referer", dbOrigin+"/pc/agent-explore")
		}
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		resp, err := p.http.Do(req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !isTransientNetErr(err) || ctx.Err() != nil {
			break
		}
		time.Sleep(180 * time.Millisecond)
	}
	return nil, lastErr
}

// classifyStatus HTTP 状态 → 错误分类。
func classifyStatus(code int) provider.ErrKind {
	switch {
	case code == http.StatusTooManyRequests:
		return provider.ErrQuota
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return provider.ErrAuth
	case code >= 500:
		return provider.ErrUpstream
	}
	return provider.ErrClient
}

// authExpiredError 统一的凭证失效提示。
func authExpiredError(code int, body string) *provider.Error {
	return &provider.Error{
		Kind:   provider.ErrAuth,
		Status: code,
		Msg:    "豆包 Cookie 已失效或被风控（登录 www.doubao.com → F12 → Network → 任一请求 → 复制完整 Cookie 重新导入）。上游响应: " + truncateRunes(body, 120),
	}
}

// ── 登录（扫码，qrlogin.go）/ 导入（Cookie 兜底）────────

// StartLogin / PollLogin 实现见 qrlogin.go（字节 passport 扫码协议）。

var (
	psCookieRe    = regexp.MustCompile(`System\.Net\.Cookie\(\s*"([^"]+)"\s*,\s*"([^"]*)"`)
	curlCookieRe  = regexp.MustCompile(`(?i)(?:-b|--cookie)\s+['"]([^'"]+)['"]`)
	curlHdrCookRe = regexp.MustCompile(`(?i)-H\s+['"]cookie\s*:\s*([^'"]+)['"]`)
	fetchCookRe   = regexp.MustCompile(`(?i)["']cookie["']\s*:\s*["']([^"']+)["']`)
	bareSessionRe = regexp.MustCompile(`^[0-9a-fA-F]{20,64}$`)
)

// extractDoubaoCookie 兼容所有常见的浏览器复制格式：
//  1. F12 Network 右键「以 PowerShell / cURL(bash/cmd) / fetch 格式复制」或「复制请求标头」
//  2. F12 Application → Cookies 直接双击复制单个 sessionid 值（纯十六进制串）
//  3. Cookie-Editor 导出的 JSON 数组 [{"name":"sessionid","value":"..."}] 或 JSON 对象
//  4. 整串 Cookie（兼容带或不带 "Cookie:" 前缀）
func extractDoubaoCookie(raw string) (cookieStr, devID, webID string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", "", fmt.Errorf("凭证为空")
	}
	// 1) Cookie-Editor JSON 数组
	if strings.HasPrefix(s, "[") {
		var items []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		}
		if jerr := json.Unmarshal([]byte(s), &items); jerr == nil && len(items) > 0 {
			var parts []string
			for _, it := range items {
				if strings.TrimSpace(it.Name) != "" && it.Value != "" {
					parts = append(parts, strings.TrimSpace(it.Name)+"="+strings.TrimSpace(it.Value))
				}
			}
			return strings.Join(parts, "; "), "", "", nil
		}
	}
	// 2) PowerShell「以 PowerShell 格式复制」: New-Object System.Net.Cookie("k", "v", ...)
	if matches := psCookieRe.FindAllStringSubmatch(s, -1); len(matches) > 0 {
		var parts []string
		for _, m := range matches {
			if m[1] != "" && m[2] != "" {
				parts = append(parts, m[1]+"="+m[2])
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "; "), "", "", nil
		}
	}
	// 3) JSON 对象（排除 fetch(..., { ... }) 片段，仅纯 JSON 对象）
	if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
		var m map[string]any
		if jerr := json.Unmarshal([]byte(s), &m); jerr == nil {
			strOf := func(keys ...string) string {
				for _, k := range keys {
					if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
						return strings.TrimSpace(v)
					}
				}
				return ""
			}
			devID = strOf("device_id", "deviceID")
			webID = strOf("web_id", "webID")
			if ck := strOf("cookie", "Cookie"); ck != "" {
				return stripCookiePrefix(ck), devID, webID, nil
			}
			if sid := strOf("sessionid", "sessionid_ss"); sid != "" {
				return "sessionid=" + sid, devID, webID, nil
			}
		}
	}
	// 4) cURL (cmd / bash) — 先清理 Windows cmd 的 ^ 转义符
	if strings.Contains(s, "curl ") || strings.Contains(s, "curl.exe") {
		un := strings.ReplaceAll(s, "^\r\n", " ")
		un = strings.ReplaceAll(un, "^\n", " ")
		un = strings.ReplaceAll(un, `^"`, `"`)
		un = strings.ReplaceAll(un, "^%", "%")
		un = strings.ReplaceAll(un, "^;", ";")
		un = strings.ReplaceAll(un, "^&", "&")
		un = strings.ReplaceAll(un, "^=", "=")
		un = strings.ReplaceAll(un, "^^", "^")
		if m := curlCookieRe.FindStringSubmatch(un); len(m) == 2 {
			return stripCookiePrefix(m[1]), "", "", nil
		}
		if m := curlHdrCookRe.FindStringSubmatch(un); len(m) == 2 {
			return stripCookiePrefix(m[1]), "", "", nil
		}
	}
	// 5) Copy as fetch / Node.js fetch
	if m := fetchCookRe.FindStringSubmatch(s); len(m) == 2 && strings.Contains(m[1], "=") {
		return stripCookiePrefix(m[1]), "", "", nil
	}
	// 6) 多行「复制请求标头 (Copy request headers)」中提取 Cookie: 行
	if strings.ContainsAny(s, "\r\n") {
		for _, line := range strings.Split(s, "\n") {
			line = strings.TrimSpace(line)
			if len(line) > 7 && strings.EqualFold(line[:7], "cookie:") {
				return stripCookiePrefix(line[7:]), "", "", nil
			}
		}
	}
	// 7) 单个裸 sessionid 值（Application → Cookies 双击复制 Value）
	s = stripCookiePrefix(s)
	if bareSessionRe.MatchString(s) {
		return "sessionid=" + s, "", "", nil
	}
	return s, "", "", nil
}

func stripCookiePrefix(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `"'`)
	if len(s) >= 7 && strings.EqualFold(s[:7], "cookie:") {
		s = strings.TrimSpace(s[7:])
	}
	return s
}

// ImportCredential 解析并校验凭证。支持整串 Cookie、cURL/PowerShell/fetch 复制内容、Cookie JSON 或单个 sessionid 值。
func (p *Provider) ImportCredential(ctx context.Context, raw string) (*model.Account, error) {
	cookieStr, devID, webID, err := extractDoubaoCookie(raw)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(cookieStr, "=") {
		return nil, fmt.Errorf("未识别的凭证格式：请在 www.doubao.com 按 F12 → Network 右键任意请求「复制为 cURL / PowerShell」，或复制 sessionid 值粘贴")
	}
	if cookieValue(cookieStr, "sessionid") == "" && cookieValue(cookieStr, "sessionid_ss") == "" && cookieValue(cookieStr, "sid_guard") == "" {
		return nil, fmt.Errorf("凭证中未找到登录态 sessionid；请确认已在浏览器登录 www.doubao.com 后再复制")
	}
	if cookieValue(cookieStr, "sessionid") == "" && cookieValue(cookieStr, "sessionid_ss") != "" {
		cookieStr = strings.TrimRight(cookieStr, "; ") + "; sessionid=" + cookieValue(cookieStr, "sessionid_ss")
	}
	if cookieValue(cookieStr, "s_v_web_id") == "" {
		// 桌面端/部分浏览器环境 s_v_web_id 存于 localStorage，缺失时自动合成客户端同款指纹
		cookieStr = strings.TrimRight(strings.TrimSpace(cookieStr), ";") + "; s_v_web_id=" + genVerifyFP()
	}
	a := &model.Account{
		Provider:  p.ID(),
		Source:    "web",
		WebCookie: cookieStr,
	}
	if devID != "" || webID != "" {
		if devID == "" {
			devID = genDeviceID()
		}
		if webID == "" {
			webID = genWebID()
		}
		if rawIDs, err := json.Marshal(deviceIDs{DeviceID: devID, WebID: webID}); err == nil {
			a.DoubaoSeed = string(rawIDs)
		}
	}
	// 校验：素材库首页需登录态（302/401 = Cookie 失效）
	ctxv, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := p.validate(ctxv, a); err != nil {
		return nil, err
	}
	p.seedOf(a) // 生成并保存设备标识
	if a.UID == "" {
		sum := sha256.Sum256([]byte("doubao:" + pick(cookieValue(cookieStr, "sessionid"), cookieStr)))
		a.UID = fmt.Sprintf("doubao-%x", sum[:4])
	}
	return a, nil
}

// validate 校验登录态并尽力取用户名（POST /samantha/aispace/homepage，网络波动时自动回退 Passport 权威核验）。
func (p *Provider) validate(ctx context.Context, a *model.Account) error {
	ids := p.seedOf(a)
	q := commonQuery(ids, fpOf(a), regionOf(a), msTokenOf(a))
	if p.origin() == dbOrigin && a.Source == "desktop" {
		q = desktopQuery(ids, fpOf(a), regionOf(a), msTokenOf(a))
	}
	body, _ := json.Marshal(map[string]any{})
	resp, err := p.dbPost(ctx, a, "/samantha/aispace/homepage", q, "application/json", body, nil)
	if err != nil {
		if p.origin() == dbOrigin {
			p.populateAccountProfile(ctx, a)
			if a.UID != "" {
				return nil
			}
		}
		return fmt.Errorf("校验请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
		resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return authExpiredError(resp.StatusCode, string(raw))
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("校验失败 HTTP %d: %s", resp.StatusCode, truncateRunes(string(raw), 160))
	}
	if err := classifyJSONErrorBody(string(raw)); err != nil {
		return err
	}
	// 尽力取昵称与真实 UID（aispace 缺失时回落 /alice/user/get_account_info）
	var data any
	if json.Unmarshal(raw, &data) == nil {
		if nick := firstNonEmptyStr(
			deepFindString(data, "nickname", 6),
			deepFindString(data, "screen_name", 6),
		); nick != "" {
			a.Nickname = nick
		}
		if a.UID == "" {
			if uid := deepFindString(data, "user_id", 6); uid != "" && uid != "0" {
				a.UID = "doubao-" + uid
			}
		}
	}
	if a.Nickname == "" || a.UID == "" {
		p.populateAccountProfile(ctx, a)
	}
	return nil
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// populateAccountProfile 调用 Passport 官方 GET /passport/account/info/v2/ 补齐真实昵称（如「仁王祭司」）与 UID。
func (p *Provider) populateAccountProfile(ctx context.Context, a *model.Account) {
	if p.origin() != dbOrigin && a.Nickname != "" {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	// 1) 首选客户端同款 GET /passport/account/info/v2/（biz.pak rid=94 CHECK_LOGIN）
	u := p.origin() + "/passport/account/info/v2/?aid=" + dbAid + "&device_platform=web"
	if req, err := http.NewRequestWithContext(pctx, http.MethodGet, u, nil); err == nil {
		req.Header.Set("User-Agent", dbDesktopUserAgent)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Referer", p.origin()+"/chat/")
		req.Header.Set("Cookie", a.WebCookie)
		if resp, rerr := p.http.Do(req); rerr == nil {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
			resp.Body.Close()
			if resp.StatusCode < 300 {
				var info struct {
					Data struct {
						UserIDStr  string `json:"user_id_str"`
						ScreenName string `json:"screen_name"`
						Name       string `json:"name"`
					} `json:"data"`
				}
				if json.Unmarshal(raw, &info) == nil {
					if a.Nickname == "" {
						a.Nickname = firstNonEmptyStr(info.Data.ScreenName, info.Data.Name)
					}
					if a.UID == "" && strings.TrimSpace(info.Data.UserIDStr) != "" && info.Data.UserIDStr != "0" {
						a.UID = "doubao-" + strings.TrimSpace(info.Data.UserIDStr)
					}
					if a.Nickname != "" && a.UID != "" {
						return
					}
				}
			}
		}
	}

	// 2) 兜底 POST /alice/user/get_account_info（兼容本地测试桩）
	q := desktopQuery(p.seedOf(a), fpOf(a), regionOf(a), msTokenOf(a))
	if p.origin() != dbOrigin {
		q = commonQuery(p.seedOf(a), fpOf(a), regionOf(a), msTokenOf(a))
	}
	resp, err := p.dbPost(pctx, a, "/alice/user/get_account_info", q, "application/json", []byte("{}"), map[string]string{"Agw-Js-Conv": "str"})
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	var root any
	if json.Unmarshal(raw, &root) != nil {
		return
	}
	if a.Nickname == "" {
		if nick := firstNonEmptyStr(
			deepFindString(root, "screen_name", 6),
			deepFindString(root, "nickname", 6),
			deepFindString(root, "name", 6),
		); nick != "" {
			a.Nickname = nick
		}
	}
	if a.UID == "" {
		if uid := firstNonEmptyStr(
			deepFindString(root, "user_id_str", 6),
			deepFindString(root, "user_id", 6),
		); uid != "" && uid != "0" {
			a.UID = "doubao-" + uid
		}
	}
}

// inspectPassportSession 查询当前账号 Cookie 在 Passport 侧绑定的真实会话 app_id 与 device_id：
// 网页端 /chat/ 登录签发的会话 app_id=497858、device_id=0；桌面端 /client-login-modal 登录签发的会话
// 绑定桌面 app_id=1044603/582478 与非零桌面 device_id（签到接口 /alice/ug/campaign/landing/checkin 的前置条件）。
func (p *Provider) inspectPassportSession(ctx context.Context, a *model.Account) (appID, deviceID int64, ok bool) {
	ictx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	u := p.origin() + "/passport/account/info/v2/?aid=" + dbWorkAid + "&device_platform=desktop"
	req, err := http.NewRequestWithContext(ictx, http.MethodGet, u, nil)
	if err != nil {
		return 0, 0, false
	}
	req.Header.Set("User-Agent", dbWorkUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", p.origin()+"/pc/agent-explore")
	req.Header.Set("Cookie", a.WebCookie)
	resp, err := p.http.Do(req)
	if err != nil {
		return 0, 0, false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return 0, 0, false
	}
	var parsed struct {
		Message string `json:"message"`
		Data    struct {
			AppID    json.Number `json:"app_id"`
			DeviceID json.Number `json:"device_id"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.Message != "success" {
		return 0, 0, false
	}
	aid, err1 := parsed.Data.AppID.Int64()
	did, _ := parsed.Data.DeviceID.Int64()
	if err1 != nil || aid <= 0 {
		return 0, 0, false
	}
	return aid, did, true
}

type workQuotaSummary struct {
	remaining int64
	used      int64
	limit     int64
	packs     int
}

func parseFormattedInt(v any) (int64, bool) {
	switch t := v.(type) {
	case string:
		clean := strings.ReplaceAll(strings.TrimSpace(t), ",", "")
		if clean == "" {
			return 0, false
		}
		n, err := strconv.ParseInt(clean, 10, 64)
		return n, err == nil
	default:
		return numberValue(v)
	}
}

// fetchWorkQuota 查询豆包 / 豆包工作真实「工作任务额度」（套餐额度 + 每日签到活动赠送额度）：
//  1. 首选 POST /alice/commerce/sale/subscription/quota/summary/（返回 quota_remaining_amount 如 "9,733" 及套餐/赠送总计与已用）；
//  2. 次选 POST /alice/commerce/sale/subscription/quota_balance/detail/（返回 total_remaining_amount 与赠送包明细）；
//  3. 兜底 POST /commerce/benefit_supply/credit/get_credit_num_optional_tasks。
func (p *Provider) fetchWorkQuota(ctx context.Context, a *model.Account) (workQuotaSummary, bool) {
	ids := p.ensureRegisteredDevice(ctx, a)
	fp, region, ms := fpOf(a), regionOf(a), msTokenOf(a)
	var queries []url.Values
	if p.origin() == dbOrigin {
		queries = []url.Values{desktopQuery(ids, fp, region, ms), workQuery(ids, fp, region, ms)}
	} else {
		queries = []url.Values{commonQuery(ids, fp, region, ms)}
	}
	for _, q := range queries {
		if qs, ok := p.fetchSubscriptionQuotaSummary(ctx, a, q); ok {
			return qs, true
		}
		if qs, ok := p.fetchSubscriptionQuotaDetail(ctx, a, q); ok {
			return qs, true
		}
	}
	for _, q := range queries {
		if n, ok := p.fetchCreditBalanceWithQuery(ctx, a, q); ok {
			return workQuotaSummary{remaining: n}, true
		}
	}
	return workQuotaSummary{}, false
}

func (p *Provider) fetchSubscriptionQuotaSummary(ctx context.Context, a *model.Account, q url.Values) (workQuotaSummary, bool) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := p.dbPost(cctx, a, "/alice/commerce/sale/subscription/quota/summary/",
		q, "application/json", []byte(`{"product_line":"membership"}`), map[string]string{"Agw-Js-Conv": "str"})
	if err != nil {
		return workQuotaSummary{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return workQuotaSummary{}, false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	var parsed struct {
		Code json.Number `json:"code"`
		Data struct {
			QuotaRemainingAmount any `json:"quota_remaining_amount"`
			IncentiveSection     *struct {
				EntitlementCount int `json:"entitlement_count"`
			} `json:"incentive_quota_section"`
			QuotaBalanceUsage []struct {
				TotalAmount any `json:"total_amount"`
				UsedAmount  any `json:"used_amount"`
			} `json:"quota_blance_usage"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return workQuotaSummary{}, false
	}
	if code, err := parsed.Code.Int64(); err == nil && code != 0 && code != 200 {
		return workQuotaSummary{}, false
	}
	rem, ok := parseFormattedInt(parsed.Data.QuotaRemainingAmount)
	if !ok {
		return workQuotaSummary{}, false
	}
	var total, used int64
	for _, u := range parsed.Data.QuotaBalanceUsage {
		if t, tok := parseFormattedInt(u.TotalAmount); tok && t > 0 {
			total += t
		}
		if ud, uok := parseFormattedInt(u.UsedAmount); uok && ud > 0 {
			used += ud
		}
	}
	packs := 0
	if parsed.Data.IncentiveSection != nil && parsed.Data.IncentiveSection.EntitlementCount > 0 {
		packs = parsed.Data.IncentiveSection.EntitlementCount
	}
	return workQuotaSummary{remaining: rem, used: used, limit: total, packs: packs}, true
}

func (p *Provider) fetchSubscriptionQuotaDetail(ctx context.Context, a *model.Account, q url.Values) (workQuotaSummary, bool) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := p.dbPost(cctx, a, "/alice/commerce/sale/subscription/quota_balance/detail/",
		q, "application/json", []byte("{}"), map[string]string{"Agw-Js-Conv": "str"})
	if err != nil {
		return workQuotaSummary{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return workQuotaSummary{}, false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	var parsed struct {
		Code json.Number `json:"code"`
		Data struct {
			TotalRemainingAmount any `json:"total_remaining_amount"`
			Groups               []struct {
				Items []struct {
					TotalAmount any `json:"total_amount"`
					UsedAmount  any `json:"used_amount"`
				} `json:"items"`
			} `json:"groups"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return workQuotaSummary{}, false
	}
	if code, err := parsed.Code.Int64(); err == nil && code != 0 && code != 200 {
		return workQuotaSummary{}, false
	}
	rem, ok := parseFormattedInt(parsed.Data.TotalRemainingAmount)
	if !ok {
		return workQuotaSummary{}, false
	}
	var total, used int64
	var packs int
	for _, g := range parsed.Data.Groups {
		for _, it := range g.Items {
			packs++
			if t, tok := parseFormattedInt(it.TotalAmount); tok && t > 0 {
				total += t
			}
			if ud, uok := parseFormattedInt(it.UsedAmount); uok && ud > 0 {
				used += ud
			}
		}
	}
	return workQuotaSummary{remaining: rem, used: used, limit: total, packs: packs}, true
}

func (p *Provider) fetchCreditBalanceWithQuery(ctx context.Context, a *model.Account, q url.Values) (int64, bool) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := p.dbPost(cctx, a, "/commerce/benefit_supply/credit/get_credit_num_optional_tasks",
		q, "application/json", []byte(`{"need_tasks":false}`), map[string]string{"Agw-Js-Conv": "str"})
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
			CreditInfo map[string]any `json:"credit_info"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parsed) != nil || parsed.Data.CreditInfo == nil {
		return 0, false
	}
	if code, err := parsed.Code.Int64(); err == nil && code != 0 && code != 200 {
		return 0, false
	}
	for _, key := range []string{"total_credit_num", "credit_num", "available_credit_num"} {
		if v, ok := parsed.Data.CreditInfo[key]; ok {
			if n, nok := numberValue(v); nok && n >= 0 {
				return n, true
			}
		}
	}
	return 0, false
}

// deepFindString 递归找指定键的字符串值（限深度防爆）。
func deepFindString(v any, key string, depth int) string {
	if depth <= 0 {
		return ""
	}
	switch t := v.(type) {
	case map[string]any:
		if s, ok := t[key].(string); ok && s != "" {
			return s
		}
		for _, vv := range t {
			if s := deepFindString(vv, key, depth-1); s != "" {
				return s
			}
		}
	case []any:
		for _, vv := range t {
			if s := deepFindString(vv, key, depth-1); s != "" {
				return s
			}
		}
	}
	return ""
}

// pick 第一个非空串。
func pick(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ── 刷新 / 额度 / 签到 ───────────────────────────────────

// RefreshToken Cookie 长效，无可刷新令牌（返回不变更）。
func (p *Provider) RefreshToken(_ context.Context, _ *model.Account) (bool, error) {
	return false, nil
}

// Quota 查询豆包工作任务实时额度（套餐 + 每日签到激励包）+ 本地多模态日生成计数（图片/视频/对话）。
func (p *Provider) Quota(ctx context.Context, a *model.Account) (*model.QuotaInfo, error) {
	qctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	healthy := true
	if err := p.validate(qctx, a); err != nil {
		if pe, ok := err.(*provider.Error); ok && pe.Kind == provider.ErrAuth {
			healthy = false
		} else {
			return nil, err
		}
	}
	detail := p.buildQuotaDetail(a.UID)
	wq, hasWorkCredits := p.fetchWorkQuota(qctx, a)
	if hasWorkCredits {
		detail["work_credits"] = wq.remaining
		if wq.used > 0 {
			detail["work_used"] = wq.used
		}
		if wq.limit > 0 {
			detail["work_limit"] = wq.limit
		}
		if wq.packs > 0 {
			detail["packs"] = wq.packs
		}
	}
	c := usageToday(a.UID)
	// 剩余额度取图片/视频两类中较小者（日生成限额）；若查到真实工作任务额度则一并写入 Credits 与 Detail
	remaining := int64(-1)
	if r := p.ImageDailyLimit - c.images; p.ImageDailyLimit > 0 && (remaining < 0 || r < remaining) {
		remaining = r
	}
	if r := p.VideoDailyLimit - c.videos; p.VideoDailyLimit > 0 && (remaining < 0 || r < remaining) {
		remaining = r
	}
	if remaining < 0 {
		remaining = 0
	}
	usedVal := float64(c.images + c.videos)
	if hasWorkCredits && wq.used > 0 {
		usedVal = float64(wq.used)
	}
	qi := &model.QuotaInfo{
		Provider:  p.ID(),
		UID:       a.UID,
		Used:      usedVal,
		Limit:     float64(p.ImageDailyLimit + p.VideoDailyLimit),
		Remaining: float64(remaining),
		Unit:      "generations/day",
		Daily:     true,
		Healthy:   healthy && (remaining > 0 || wq.remaining > 0),
		Detail:    detail,
	}
	if hasWorkCredits {
		qi.Credits = wq.remaining
	}
	return qi, nil
}

// ── 模型目录 ─────────────────────────────────────────────

// InvalidateCatalog 清空动态模型目录缓存，供面板「强制刷新」实时重拉上游 brief_list。
func (p *Provider) InvalidateCatalog() {
	p.catalogMu.Lock()
	p.catalogModels = nil
	p.catalogAt = time.Time{}
	p.catalogMu.Unlock()
}

// resolveModelWithCatalog 结合线上实时 brief_list 缓存解析模型（支持新上线模型与动态日期后缀）。
func (p *Provider) resolveModelWithCatalog(ctx context.Context, a *model.Account, name string) resolvedModel {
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
	p.catalogMu.RLock()
	catalog := p.catalogModels
	p.catalogMu.RUnlock()
	if len(catalog) == 0 && p.origin() == dbOrigin {
		catalog = p.fetchDynamicCatalog(ctx, a)
	}
	if len(catalog) == 0 {
		catalog = builtinTextModels
	}
	return textModelByNameFrom(name, catalog)
}

// Models 统一模型目录：豆包 / 豆包工作全系对话与工作任务模型（含实时倍率标签）+ Seedream 图片 + Seedance 视频。
func (p *Provider) Models(ctx context.Context, a *model.Account) ([]model.ModelInfo, error) {
	textCatalog := p.fetchDynamicCatalog(ctx, a)
	out := make([]model.ModelInfo, 0, len(textCatalog)+len(imageModels)+len(videoModels))
	for _, m := range textCatalog {
		win := int64(m.Window)
		if win <= 0 {
			win = 256000
		}
		maxOut := int64(m.MaxOut)
		if maxOut <= 0 {
			maxOut = 16384
		}
		out = append(out, model.ModelInfo{
			ID:            m.Public,
			Name:          m.Name,
			Description:   m.Description,
			Provider:      p.ID(),
			Kind:          "chat",
			ContextWindow: win,
			MaxTokens:     maxOut,
			SupportsTools: true,
			Credits:       m.Credits,
		})
	}
	for _, m := range imageModels {
		out = append(out, model.ModelInfo{
			ID: m.Public, Name: m.Upstream, Provider: p.ID(),
			Kind: "image", SupportsImages: true, Credits: "日限额免费",
		})
	}
	for _, m := range videoModels {
		out = append(out, model.ModelInfo{
			ID: m.Public, Name: m.Upstream, Provider: p.ID(),
			Kind: "video", Credits: "日限额免费",
		})
	}
	return out, nil
}

// ── 提交与轮询引擎 ───────────────────────────────────────

// submit 提交生成请求：POST /chat/completion（SSE 读到 SSE_ACK 即收流）。
func (p *Provider) submit(ctx context.Context, a *model.Account, payload map[string]any) (*sseAck, error) {
	// ext.fp 注入（buildPayload 留空）
	if ext, ok := payload["ext"].(map[string]any); ok {
		ext["fp"] = fpOf(a)
	}
	ids := p.seedOf(a)
	q := commonQuery(ids, fpOf(a), regionOf(a), msTokenOf(a))
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	extra := map[string]string{
		"agw-js-conv":   "str, str",
		"last-event-id": "undefined",
		"x-flow-trace":  flowTrace(),
		"Accept":        "text/event-stream",
	}
	reqCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := p.dbPost(reqCtx, a, "/chat/completion", q, "application/json", body, extra)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
			(resp.StatusCode >= 300 && resp.StatusCode < 400) {
			return nil, authExpiredError(resp.StatusCode, string(raw))
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, &provider.Error{Kind: provider.ErrQuota, Status: resp.StatusCode,
				Msg: "上游限流: " + truncateRunes(string(raw), 160)}
		}
		return nil, &provider.Error{Kind: classifyStatus(resp.StatusCode), Status: resp.StatusCode,
			Msg: fmt.Sprintf("提交失败 HTTP %d: %s", resp.StatusCode, truncateRunes(string(raw), 200))}
	}
	packets, err := readSSEUntilAckPacket(bufio.NewReader(resp.Body))
	if err != nil {
		return nil, err
	}
	return parseSseAck(packets)
}

// liveAck submitKeep 的返回：SSE_ACK 解析结果 + 尚未消费的剩余流。
// 上游在 ACK 之后立刻推送文本事件，读 ACK 时缓冲的尾部字节必须续读，不能丢。
type liveAck struct {
	ack  *sseAck
	read *bufio.Reader // 活的响应流（ACK 之后的事件从这里继续读）
	body io.ReadCloser // 原始 Body（调用方负责 Close）
}

// submitKeep 提交对话并保持 SSE 连接：读到 SSE_ACK 即返回（含已缓冲的后续字节），
// 供内联流式解析续读。HTTP ≥300 / STREAM_ERROR 时返回错误并已关闭连接。
func (p *Provider) submitKeep(ctx context.Context, a *model.Account, payload map[string]any) (*liveAck, error) {
	return p.submitKeepWithMode(ctx, a, payload, false)
}

func (p *Provider) submitKeepWithMode(ctx context.Context, a *model.Account, payload map[string]any, desktopMode bool) (*liveAck, error) {
	if ext, ok := payload["ext"].(map[string]any); ok {
		ext["fp"] = fpOf(a)
	}
	ids := p.seedOf(a)
	q := commonQuery(ids, fpOf(a), regionOf(a), msTokenOf(a))
	if desktopMode && p.origin() == dbOrigin {
		q = desktopQuery(ids, fpOf(a), regionOf(a), msTokenOf(a))
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		p.origin()+"/chat/completion?"+q.Encode(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range dbHeaders(a, "application/json") {
		req.Header.Set(k, v)
	}
	if desktopMode && p.origin() == dbOrigin {
		req.Header.Set("User-Agent", dbDesktopUserAgent)
	}
	req.Header.Set("agw-js-conv", "str, str")
	req.Header.Set("last-event-id", "undefined")
	req.Header.Set("x-flow-trace", flowTrace())
	req.Header.Set("Accept", "text/event-stream")
	resp, err := p.streamHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
			(resp.StatusCode >= 300 && resp.StatusCode < 400) {
			return nil, authExpiredError(resp.StatusCode, string(raw))
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, &provider.Error{Kind: provider.ErrQuota, Status: resp.StatusCode,
				Msg: "上游限流: " + truncateRunes(string(raw), 160)}
		}
		return nil, &provider.Error{Kind: classifyStatus(resp.StatusCode), Status: resp.StatusCode,
			Msg: fmt.Sprintf("提交失败 HTTP %d: %s", resp.StatusCode, truncateRunes(string(raw), 200))}
	}
	rd := bufio.NewReader(resp.Body)
	packets, err := readSSEUntilAckPacket(rd)
	if err != nil {
		resp.Body.Close()
		return nil, err
	}
	ack, err := parseSseAck(packets)
	if err != nil {
		resp.Body.Close()
		return nil, err
	}
	return &liveAck{ack: ack, read: rd, body: resp.Body}, nil
}

// readSSEUntilAckPacket 逐 packet 读到 SSE_ACK / STREAM_ERROR（含已缓冲的后续字节
// 一并返回，交给 parseSseAck 提取 conversation_id；续读从 rd 接着来）。
// io.EOF 是流正常结束信号，吞掉并返回已收集内容：登录失效时上游返回纯 JSON 错误体
// （无 event/data、无结尾空行），此时 packets 即该 JSON，由 parseSseAck →
// classifyJSONErrorBody 归类为 ErrAuth；若流在 ACK 前断开，parseSseAck 报"缺少 SSE_ACK"。
func readSSEUntilAckPacket(rd *bufio.Reader) (string, error) {
	var sb strings.Builder
	for {
		pkt, err := readSSEPacket(rd)
		if pkt != "" {
			sb.WriteString(pkt)
			sb.WriteString("\n\n")
		}
		if err == io.EOF {
			return sb.String(), nil
		}
		if err != nil {
			return sb.String(), err
		}
		if ev := sseEventName(pkt); ev == "SSE_ACK" || ev == "STREAM_ERROR" {
			return sb.String(), nil
		}
		if sb.Len() > 4<<20 {
			return sb.String(), fmt.Errorf("SSE_ACK 前响应过大（疑似异常流）")
		}
	}
}

// sseEventName 取 packet 的 event: 字段值。
func sseEventName(pkt string) string {
	for _, line := range strings.Split(pkt, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "event:") {
			return strings.TrimSpace(strings.TrimPrefix(t, "event:"))
		}
	}
	return ""
}

// readSSEPacket 读到空行为止，返回 packet 原文（含换行，行尾 \r 归一）。
func readSSEPacket(rd *bufio.Reader) (string, error) {
	const maxPacket = 4 << 20
	var sb strings.Builder
	continuing := false
	for {
		line, prefix, err := rd.ReadLine()
		if sb.Len()+len(line) > maxPacket {
			return "", fmt.Errorf("豆包 SSE 事件超过大小限制")
		}
		if err != nil {
			return sb.String(), err
		}
		if len(line) == 0 && !continuing && !prefix {
			if sb.Len() != 0 {
				return strings.TrimSuffix(sb.String(), "\n"), nil
			}
			continue
		}
		sb.Write(line)
		if !prefix {
			sb.WriteByte('\n')
		}
		continuing = prefix
	}
}

// pollChain 轮询一次会话链。
func (p *Provider) pollChain(ctx context.Context, a *model.Account, conversationID string) (*chainResponse, error) {
	ids := p.seedOf(a)
	q := commonQuery(ids, fpOf(a), regionOf(a), msTokenOf(a))
	body, err := json.Marshal(chainBody(conversationID))
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, err := p.dbPost(reqCtx, a, "/im/chain/single", q, "application/json; encoding=utf-8", body, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
			(resp.StatusCode >= 300 && resp.StatusCode < 400) {
			return nil, authExpiredError(resp.StatusCode, string(raw))
		}
		return nil, fmt.Errorf("轮询失败 HTTP %d: %s", resp.StatusCode, truncateRunes(string(raw), 160))
	}
	if err := classifyJSONErrorBody(string(raw)); err != nil {
		return nil, err
	}
	var cr chainResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return nil, fmt.Errorf("轮询响应解析失败: %v", err)
	}
	return &cr, nil
}

// sendConfirm 发送确认轮消息（上游反问参数时）。
func (p *Provider) sendConfirm(ctx context.Context, a *model.Account, conversationID, text string) error {
	payload := confirmPayload(conversationID, text)
	_, err := p.submit(ctx, a, payload)
	return err
}

// ── ChatStream（语言模型）────────────────────────────────

// openAsyncChunkStream 连接 2026 异步工作任务子流 POST /chat/async/chunk_stream（对齐 55264.js）。
func (p *Provider) openAsyncChunkStream(ctx context.Context, a *model.Account, taskID string, appendScene int) (io.ReadCloser, *bufio.Reader, error) {
	ids := p.seedOf(a)
	q := commonQuery(ids, fpOf(a), regionOf(a), msTokenOf(a))
	if p.origin() == dbOrigin {
		q = desktopQuery(ids, fpOf(a), regionOf(a), msTokenOf(a))
	}
	body, _ := json.Marshal(map[string]any{
		"task_id":      taskID,
		"append_scene": appendScene,
		"seq_start":    0,
		"ext":          map[string]any{},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		p.origin()+"/chat/async/chunk_stream?"+q.Encode(), bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	for k, v := range dbHeaders(a, "application/json") {
		req.Header.Set(k, v)
	}
	if p.origin() == dbOrigin {
		req.Header.Set("User-Agent", dbDesktopUserAgent)
	}
	req.Header.Set("agw-js-conv", "str, str")
	req.Header.Set("last-event-id", "undefined")
	req.Header.Set("x-flow-trace", flowTrace())
	req.Header.Set("Accept", "text/event-stream")
	resp, err := p.streamHTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		resp.Body.Close()
		return nil, nil, fmt.Errorf("chunk_stream HTTP %d: %s", resp.StatusCode, truncateRunes(string(raw), 160))
	}
	return resp.Body, bufio.NewReader(resp.Body), nil
}

// ChatStream OpenAI 兼容对话 → 豆包 / 豆包工作助手（完整支持日常对话、20+ 款工作任务第三方模型、推理强度控制、工具调用与思考链分流）。
func (p *Provider) ChatStream(ctx context.Context, a *model.Account, modelName string, body []byte) (*provider.ChatResult, error) {
	rm := p.resolveModelWithCatalog(ctx, a, modelName)
	var req struct {
		Stream          *bool           `json:"stream"`
		Messages        []chatMessage   `json:"messages"`
		Tools           []chatTool      `json:"tools"`
		ToolChoice      json.RawMessage `json:"tool_choice"`
		ReasoningEffort string          `json:"reasoning_effort"`
		EnableThinking  *bool           `json:"enable_thinking"`
		Thinking        *struct {
			Enabled      *bool  `json:"enabled"`
			Type         string `json:"type"`
			BudgetTokens int64  `json:"budget_tokens"`
		} `json:"thinking"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("请求体不是合法 JSON: %w", err)
	}
	useTools := toolsEnabled(req.Tools, req.ToolChoice)
	multiTurn := isMultiTurnMessages(req.Messages)
	fullPrompt := buildPrompt(req.Messages, req.Tools, req.ToolChoice)
	promptTokens := estimateTokens(fullPrompt)

	// 会话级多轮续接键：优先取网关对话级 sessionKey，缺失时按前导 system + 首轮 user 推导
	skey := provider.SessionKeyFromContext(ctx)
	if skey == "" {
		skey = deriveLocalSessionKey(req.Messages)
	}
	_, convTurns := splitLeadingSystemMessages(req.Messages)
	anchor := firstUserAnchor(convTurns)
	convKey := ""
	if skey != "" && a != nil {
		convKey = skey + "\x00" + a.UID + "\x00" + pick(rm.ModelItemKey, rm.Public)
	}

	// 推理强度（reasoning_effort）与思考开关映射：
	// 1. 显式传 OpenAI reasoning_effort（low/medium/high/xhigh/max/auto 或中文）：自动按模型支持集合收敛；
	// 2. 传 Anthropic thinking.budget_tokens / enable_thinking：工作任务模型映射为对应推理档位，日常对话模型切换快速(0)↔专家(3)。
	if eff := parseReasoningEffort(req.ReasoningEffort); eff > 0 {
		if rm.AgentMode == 1 {
			rm.ReasoningEffort = clampEffort(eff, rm.Efforts, rm.DefaultEffort)
		} else if eff <= effortMinimal {
			rm.DeepThink = 0
			rm.ReasoningEffort = 0
		} else {
			rm.DeepThink = 3
			rm.ReasoningEffort = clampEffort(eff, rm.Efforts, effortHigh)
		}
	} else if req.EnableThinking != nil || req.Thinking != nil {
		hasExplicit := false
		want := false
		if req.EnableThinking != nil {
			hasExplicit, want = true, *req.EnableThinking
		}
		if req.Thinking != nil {
			if req.Thinking.Enabled != nil {
				hasExplicit, want = true, *req.Thinking.Enabled
			} else if req.Thinking.Type != "" {
				hasExplicit = true
				want = !strings.EqualFold(req.Thinking.Type, "disabled")
			} else if req.Thinking.BudgetTokens > 0 {
				hasExplicit, want = true, true
			}
		}
		if hasExplicit {
			if rm.AgentMode == 1 {
				if !want {
					rm.ReasoningEffort = clampEffort(effortLow, rm.Efforts, rm.DefaultEffort)
				} else if req.Thinking != nil && req.Thinking.BudgetTokens > 0 {
					rm.ReasoningEffort = clampEffort(effortFromBudget(req.Thinking.BudgetTokens), rm.Efforts, rm.DefaultEffort)
				} else {
					rm.ReasoningEffort = clampEffort(effortHigh, rm.Efforts, rm.DefaultEffort)
				}
			} else {
				if want {
					rm.DeepThink = 3
				} else {
					rm.DeepThink = 0
				}
			}
		}
	}

	unlock := p.lockAccount(a.UID)
	unlock.Lock()
	defer unlock.Unlock()

	stream := req.Stream != nil && *req.Stream

	// 判断是否可在已有豆包 conversation_id 内增量续接多轮消息（1 个客户端会话 = 1 个豆包会话）
	submitMeta := convContinueMeta{}
	submitPrompt := fullPrompt
	toolsInjectedAfterTurn := useTools
	usedContinuation := false
	if prev := p.getConvState(convKey); prev != nil &&
		prev.SyncedTurnCount >= 2 &&
		len(convTurns) > prev.SyncedTurnCount &&
		convTurns[prev.SyncedTurnCount-1].Role == "assistant" &&
		prev.FirstUserAnchor == anchor {
		deltaPrompt, inj := buildDeltaPrompt(convTurns[prev.SyncedTurnCount:], req.Tools, req.ToolChoice, prev.ToolsInjected, req.Messages)
		submitMeta = convContinueMeta{
			ConversationID:   prev.ConversationID,
			SectionID:        prev.SectionID,
			LastMessageIndex: prev.LastMessageIndex,
		}
		submitPrompt = deltaPrompt
		toolsInjectedAfterTurn = inj
		usedContinuation = true
	}

	submitOnce := func(meta convContinueMeta, prm string) (*liveAck, error) {
		var lv *liveAck
		var sErr error
		for attempt := 0; attempt < 2; attempt++ {
			if !p.paceAccountSubmit(ctx, a.UID) {
				return nil, ctx.Err()
			}
			lv, sErr = p.submitKeepWithMode(ctx, a, textSubmitPayloadWithMeta(meta, prm, rm), rm.AgentMode == 1)
			if sErr == nil {
				return lv, nil
			}
			var pe *provider.Error
			// 仅对纯瞬时频率限制 710022002 退避重试 1 次；710022004（需人机验证）立即返回避免加重风控
			if p.origin() == dbOrigin && attempt == 0 && errors.As(sErr, &pe) && pe.Kind == provider.ErrRate && pe.Code == "710022002" {
				if !waitPoll(ctx, 3500*time.Millisecond) {
					return nil, ctx.Err()
				}
				continue
			}
			return nil, sErr
		}
		return lv, sErr
	}

	live, err := submitOnce(submitMeta, submitPrompt)
	if err != nil && usedContinuation {
		// 若原豆包会话已在客户端被删除或失效（非鉴权/风控错误），清理缓存并自动回退新建会话兜底
		p.deleteConvState(convKey)
		var pe *provider.Error
		if !errors.As(err, &pe) || (pe.Kind != provider.ErrAuth && pe.Kind != provider.ErrRate) {
			usedContinuation = false
			toolsInjectedAfterTurn = useTools
			live, err = submitOnce(convContinueMeta{}, fullPrompt)
		}
	}
	if err != nil {
		return nil, err
	}
	countChat(a.UID)

	recordConvSuccess := func(secID string, lastIdx *int64) {
		if convKey == "" || live == nil || live.ack == nil || live.ack.ConversationID == "" {
			return
		}
		finalSec := pick(secID, live.ack.SectionID, submitMeta.SectionID)
		finalIdx := lastIdx
		if finalIdx == nil {
			finalIdx = live.ack.MessageIndex
		}
		if finalIdx == nil {
			finalIdx = submitMeta.LastMessageIndex
		}
		p.putConvState(convKey, &doubaoConvState{
			ConversationID:   live.ack.ConversationID,
			SectionID:        finalSec,
			LastMessageIndex: finalIdx,
			SyncedTurnCount:  len(convTurns) + 1,
			FirstUserAnchor:  anchor,
			ToolsInjected:    toolsInjectedAfterTurn,
		})
	}

	if !stream {
		defer live.body.Close()
		text, reasoning, fetchID, fetchScene, secID, msgIdx, ierr := p.inlineAwaitFullMeta(ctx, live.read, 240*time.Second)
		if (ierr != nil || strings.TrimSpace(text) == "") && fetchID != "" {
			if abody, ard, aerr := p.openAsyncChunkStream(ctx, a, fetchID, fetchScene); aerr == nil {
				t2, r2, _, _, sec2, idx2, err2 := p.inlineAwaitFullMeta(ctx, ard, 240*time.Second)
				abody.Close()
				if err2 == nil && strings.TrimSpace(t2) != "" {
					text = t2
					if reasoning == "" {
						reasoning = r2
					}
					if sec2 != "" {
						secID = sec2
					}
					if idx2 != nil {
						msgIdx = idx2
					}
					ierr = nil
				}
			}
		}
		if (ierr != nil || strings.TrimSpace(text) == "") && rm.AgentMode == 1 {
			if tChain, rChain, cerr := p.awaitReply(ctx, a, live.ack.ConversationID, 240*time.Second); cerr == nil && strings.TrimSpace(tChain) != "" {
				text = tChain
				if reasoning == "" {
					reasoning = rChain
				}
				ierr = nil
			} else if ierr == nil {
				ierr = cerr
			}
		}
		if ierr != nil {
			p.deleteConvState(convKey)
			return nil, ierr
		}
		recordConvSuccess(secID, msgIdx)
		if multiTurn && !usedContinuation {
			trimmed := strings.TrimLeft(text, " \t\r")
			if strings.HasPrefix(trimmed, "Assistant:\n") {
				text = trimmed[len("Assistant:\n"):]
			}
		}
		out, _ := json.Marshal(openAICompletionWithUsage(rm.Public, text, reasoning, useTools, promptTokens))
		return &provider.ChatResult{
			Body:        io.NopCloser(bytes.NewReader(out)),
			ContentType: "application/json",
		}, nil
	}
	pr, pw := io.Pipe()
	go func() {
		p.streamChatWithCallbacks(ctx, a, live, rm, useTools, multiTurn && !usedContinuation, promptTokens, pw, recordConvSuccess, func() {
			p.deleteConvState(convKey)
		})
	}()
	return &provider.ChatResult{Body: pr, ContentType: "text/event-stream"}, nil
}

// inlineTextAcc 内联 SSE 累积器：区分正文（content）与深度思考链（reasoning_content），
// 并捕获异步工作任务的 FETCH_STREAM 续流句柄。
type inlineTextAcc struct {
	sb             strings.Builder
	reasonSb       strings.Builder
	brief          string // SSE_REPLY_END end_type=1 权威全文
	thinkingIDs    map[string]bool
	activeThinking bool
	fetchTaskID    string
	fetchScene     int
	sectionID      string
	lastMsgIndex   *int64
}

func (t *inlineTextAcc) text() string      { return t.sb.String() }
func (t *inlineTextAcc) reasoning() string { return t.reasonSb.String() }

// feedPacket 向后兼容包装（仅返回正文增量）。
func (t *inlineTextAcc) feedPacket(event, data string) (string, bool, string) {
	addText, _, done, errMsg := t.feedPacketFull(event, data)
	return addText, done, errMsg
}

// feedPacketFull 解析一个 SSE packet，返回（正文增量, 思考链增量, 是否结束, 错误消息）。
func (t *inlineTextAcc) feedPacketFull(event, data string) (addText, addReason string, done bool, errMsg string) {
	if t.thinkingIDs == nil {
		t.thinkingIDs = map[string]bool{}
	}
	switch event {
	case "STREAM_ERROR":
		return "", "", true, truncateRunes(data, 300)
	case "FETCH_STREAM":
		var j struct {
			FetchKey    string `json:"fetch_key"`
			AppendScene int    `json:"append_scene"`
		}
		if json.Unmarshal([]byte(data), &j) == nil && j.FetchKey != "" {
			t.fetchTaskID = j.FetchKey
			t.fetchScene = j.AppendScene
		}
		return "", "", false, ""
	case "FULL_MSG_NOTIFY":
		var fm struct {
			SectionID   string `json:"section_id"`
			IndexInConv *int64 `json:"index_in_conv"`
			Message     struct {
				SectionID   string `json:"section_id"`
				IndexInConv *int64 `json:"index_in_conv"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(data), &fm) == nil {
			if fm.Message.SectionID != "" {
				t.sectionID = fm.Message.SectionID
			} else if fm.SectionID != "" {
				t.sectionID = fm.SectionID
			}
			if fm.Message.IndexInConv != nil {
				v := *fm.Message.IndexInConv
				t.lastMsgIndex = &v
			} else if fm.IndexInConv != nil {
				v := *fm.IndexInConv
				t.lastMsgIndex = &v
			}
		}
		return "", "", false, ""
	case "STREAM_MSG_NOTIFY":
		var j struct {
			SectionID   string `json:"section_id"`
			IndexInConv *int64 `json:"index_in_conv"`
			Message     struct {
				SectionID   string `json:"section_id"`
				IndexInConv *int64 `json:"index_in_conv"`
			} `json:"message"`
			Content struct {
				ContentBlock []struct {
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
					} `json:"content"`
				} `json:"content_block"`
			} `json:"content"`
		}
		if json.Unmarshal([]byte(data), &j) != nil {
			return "", "", false, ""
		}
		if j.Message.SectionID != "" {
			t.sectionID = j.Message.SectionID
		} else if j.SectionID != "" {
			t.sectionID = j.SectionID
		}
		if j.Message.IndexInConv != nil {
			v := *j.Message.IndexInConv
			t.lastMsgIndex = &v
		} else if j.IndexInConv != nil {
			v := *j.IndexInConv
			t.lastMsgIndex = &v
		}
		for _, b := range j.Content.ContentBlock {
			switch b.BlockType {
			case blockTypeThinking:
				if b.BlockID != "" {
					t.thinkingIDs[b.BlockID] = true
				}
				t.activeThinking = true
				if b.Content.ThinkBlock.Text != "" {
					addReason += b.Content.ThinkBlock.Text
				} else {
					addReason += b.Content.TextBlock.Text
				}
			case blockTypeText:
				pid := strings.TrimSpace(b.ParentID)
				if (pid != "" && pid != "0") || t.thinkingIDs[pid] {
					t.activeThinking = true
					addReason += b.Content.TextBlock.Text
				} else {
					t.activeThinking = false
					addText += b.Content.TextBlock.Text
				}
			case blockTypeCode:
				t.activeThinking = false
				addText += b.Content.CodeBlock.Code
			}
		}
		return addText, addReason, false, ""
	case "STREAM_CHUNK":
		var j struct {
			PatchOp []struct {
				PatchObject int `json:"patch_object"`
				PatchValue  struct {
					ContentBlock []struct {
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
						} `json:"content"`
					} `json:"content_block"`
				} `json:"patch_value"`
			} `json:"patch_op"`
		}
		if json.Unmarshal([]byte(data), &j) != nil {
			return "", "", false, ""
		}
		for _, po := range j.PatchOp {
			if po.PatchObject != 1 {
				continue // tts/状态类补丁
			}
			for _, b := range po.PatchValue.ContentBlock {
				switch b.BlockType {
				case blockTypeThinking:
					if b.BlockID != "" {
						t.thinkingIDs[b.BlockID] = true
					}
					t.activeThinking = true
					if b.Content.ThinkBlock.Text != "" {
						addReason += b.Content.ThinkBlock.Text
					} else {
						addReason += b.Content.TextBlock.Text
					}
				case blockTypeText:
					pid := strings.TrimSpace(b.ParentID)
					if (pid != "" && pid != "0") || t.thinkingIDs[pid] {
						t.activeThinking = true
						addReason += b.Content.TextBlock.Text
					} else {
						t.activeThinking = false
						addText += b.Content.TextBlock.Text
					}
				case blockTypeCode:
					t.activeThinking = false
					addText += b.Content.CodeBlock.Code
				}
			}
		}
		return addText, addReason, false, ""
	case "CHUNK_DELTA":
		var j struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(data), &j) != nil {
			return "", "", false, ""
		}
		if t.activeThinking {
			return "", j.Text, false, ""
		}
		return j.Text, "", false, ""
	case "SSE_REPLY_END":
		var j struct {
			EndType       int `json:"end_type"`
			MsgFinishAttr struct {
				Brief string `json:"brief"`
			} `json:"msg_finish_attr"`
		}
		if json.Unmarshal([]byte(data), &j) == nil && j.EndType == 1 {
			t.brief = j.MsgFinishAttr.Brief
			return "", "", true, ""
		}
		return "", "", false, ""
	}
	return "", "", false, ""
}

// reconcile 用权威 brief 校正累积文本，返回需补发的差额。
func (t *inlineTextAcc) reconcile() string {
	acc := t.text()
	switch {
	case t.brief == "":
		return ""
	case t.brief == acc:
		return ""
	case strings.HasPrefix(t.brief, acc):
		return t.brief[len(acc):]
	case acc == "":
		return t.brief
	default:
		// 三路拼接与 brief 对不上（如 brief 被上游截断、分片乱序）：信任已流出的文本。
		return ""
	}
}

// inlineAwait 非流式：读内联 SSE 到结束，返回全文。
func (p *Provider) inlineAwait(ctx context.Context, rd *bufio.Reader, timeout time.Duration) (string, error) {
	text, _, _, _, err := p.inlineAwaitFull(ctx, rd, timeout)
	return text, err
}

func (p *Provider) inlineAwaitFull(ctx context.Context, rd *bufio.Reader, timeout time.Duration) (text, reasoning, fetchID string, fetchScene int, err error) {
	text, reasoning, fetchID, fetchScene, _, _, err = p.inlineAwaitFullMeta(ctx, rd, timeout)
	return
}

func (p *Provider) inlineAwaitFullMeta(ctx context.Context, rd *bufio.Reader, timeout time.Duration) (text, reasoning, fetchID string, fetchScene int, secID string, msgIdx *int64, err error) {
	deadline := time.Now().Add(timeout)
	t := &inlineTextAcc{}
	for {
		if time.Now().After(deadline) {
			if t.text() != "" || t.brief != "" {
				break
			}
			return "", t.reasoning(), t.fetchTaskID, t.fetchScene, t.sectionID, t.lastMsgIndex, &provider.Error{Kind: provider.ErrUpstream, Msg: "豆包回复超时"}
		}
		if ctx.Err() != nil {
			return "", t.reasoning(), t.fetchTaskID, t.fetchScene, t.sectionID, t.lastMsgIndex, ctx.Err()
		}
		pkt, rerr := readSSEPacket(rd)
		if pkt != "" {
			event, data := splitSSEPacket(pkt)
			addText, addReason, done, errMsg := t.feedPacketFull(event, data)
			t.sb.WriteString(addText)
			t.reasonSb.WriteString(addReason)
			if errMsg != "" {
				if kw, quota := hitFailKeyword(errMsg); kw != "" {
					kind := provider.ErrUpstream
					if quota {
						kind = provider.ErrQuota
					}
					return "", t.reasoning(), t.fetchTaskID, t.fetchScene, t.sectionID, t.lastMsgIndex, &provider.Error{Kind: kind, Msg: "上游失败: " + truncateRunes(errMsg, 300)}
				}
				return "", t.reasoning(), t.fetchTaskID, t.fetchScene, t.sectionID, t.lastMsgIndex, &provider.Error{Kind: provider.ErrUpstream, Msg: "上游流内错误: " + truncateRunes(errMsg, 300)}
			}
			if done {
				break
			}
		}
		if rerr != nil {
			break // EOF：有文本就用
		}
	}
	text = t.text()
	if len(t.brief) > len(text) && strings.HasPrefix(t.brief, text) {
		text = t.brief
	}
	if text == "" && t.brief != "" {
		text = t.brief
	}
	if text == "" {
		return "", t.reasoning(), t.fetchTaskID, t.fetchScene, t.sectionID, t.lastMsgIndex, &provider.Error{Kind: provider.ErrUpstream, Msg: "豆包回复为空"}
	}
	if kw, quota := hitFailKeyword(text); kw != "" {
		kind := provider.ErrUpstream
		if quota {
			kind = provider.ErrQuota
		}
		return "", t.reasoning(), t.fetchTaskID, t.fetchScene, t.sectionID, t.lastMsgIndex, &provider.Error{Kind: kind, Msg: "上游失败: " + truncateRunes(text, 300)}
	}
	return text, t.reasoning(), t.fetchTaskID, t.fetchScene, t.sectionID, t.lastMsgIndex, nil
}

// splitSSEPacket 拆 packet 为 event 名与合并后的 data 文本。
func splitSSEPacket(pkt string) (string, string) {
	var event, data strings.Builder
	for _, line := range strings.Split(pkt, "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "event:"):
			event.WriteString(strings.TrimSpace(strings.TrimPrefix(t, "event:")))
		case strings.HasPrefix(t, "data:"):
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(t, "data:")))
		}
	}
	return event.String(), data.String()
}

// streamInline 向后兼容入口（纯同步流测试用）。
func (p *Provider) streamInline(ctx context.Context, live *liveAck, modelName string, pw *io.PipeWriter) {
	p.streamChat(ctx, nil, live, resolvedModel{Public: modelName, AgentMode: 2}, false, pw)
}

// streamChat 统一流式引擎（兼容旧签名）。
func (p *Provider) streamChat(ctx context.Context, a *model.Account, live *liveAck, rm resolvedModel, useTools bool, pw *io.PipeWriter) {
	p.streamChatWithOpts(ctx, a, live, rm, useTools, false, 0, pw)
}

// streamChatWithOpts 统一流式引擎（兼容无回调调用）。
func (p *Provider) streamChatWithOpts(ctx context.Context, a *model.Account, live *liveAck, rm resolvedModel, useTools, multiTurn bool, promptTokens int, pw *io.PipeWriter) {
	p.streamChatWithCallbacks(ctx, a, live, rm, useTools, multiTurn, promptTokens, pw, nil, nil)
}

// streamChatWithCallbacks 统一流式引擎：支持内联 SSE 思考链（reasoning_content）+ 正文实时输出、
// 异步 FETCH_STREAM（/chat/async/chunk_stream）续流、会话链兜底轮询、实时非阻塞 <tool_call> 解析、Token 计量与多轮会话状态提交。
func (p *Provider) streamChatWithCallbacks(ctx context.Context, a *model.Account, live *liveAck, rm resolvedModel, useTools, multiTurn bool, promptTokens int, pw *io.PipeWriter, onSuccess func(secID string, lastIdx *int64), onAbort func()) {
	defer live.body.Close()
	defer pw.CloseWithError(nil)

	modelName := rm.Public
	chunkID := "chatcmpl-doubao-" + live.ack.ConversationID
	created := time.Now().Unix()
	emit := func(delta map[string]any, finish string) {
		choice := map[string]any{"index": 0, "delta": delta}
		if finish != "" {
			choice["finish_reason"] = finish
		}
		chunk := map[string]any{
			"id": chunkID, "object": "chat.completion.chunk", "model": modelName,
			"created": created, "choices": []any{choice},
		}
		raw, _ := json.Marshal(chunk)
		_, _ = pw.Write(append(append([]byte("data: "), raw...), '\n', '\n'))
	}
	emitUsage := func(compText, reasonText string) {
		compTok := estimateTokens(compText) + estimateTokens(reasonText)
		if promptTokens <= 0 && compTok <= 0 {
			return
		}
		chunk := map[string]any{
			"id": chunkID, "object": "chat.completion.chunk", "model": modelName,
			"created": created, "choices": []any{},
			"usage": map[string]any{
				"prompt_tokens":     promptTokens,
				"completion_tokens": compTok,
				"total_tokens":      promptTokens + compTok,
			},
		}
		raw, _ := json.Marshal(chunk)
		_, _ = pw.Write(append(append([]byte("data: "), raw...), '\n', '\n'))
	}
	fail := func(msg string) {
		if onAbort != nil {
			onAbort()
		}
		errPayload, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
		_, _ = pw.Write(append(append([]byte("data: "), errPayload...), '\n', '\n'))
		_, _ = pw.Write([]byte("data: [DONE]\n\n"))
	}

	filter := newToolStreamFilter(useTools, multiTurn)
	var totalText, totalReason strings.Builder
	var lastSecID string
	var lastMsgIdx *int64
	emittedAnyContent := false
	pushText := func(s string) {
		if s == "" {
			return
		}
		totalText.WriteString(s)
		if out := filter.Feed(s); out != "" {
			emittedAnyContent = true
			emit(map[string]any{"content": out}, "")
		}
	}
	finishStream := func() {
		if onSuccess != nil {
			onSuccess(lastSecID, lastMsgIdx)
		}
		tail, calls := filter.Finish()
		if tail != "" {
			emittedAnyContent = true
			emit(map[string]any{"content": tail}, "")
		}
		if len(calls) > 0 {
			emit(map[string]any{"tool_calls": openAIToolCallsDeltaJSON(calls)}, "")
			emit(map[string]any{}, "tool_calls")
			emitUsage(totalText.String(), totalReason.String())
			_, _ = pw.Write([]byte("data: [DONE]\n\n"))
			return
		}
		emit(map[string]any{}, "stop")
		emitUsage(totalText.String(), totalReason.String())
		_, _ = pw.Write([]byte("data: [DONE]\n\n"))
	}

	consumeReader := func(rd *bufio.Reader, acc *inlineTextAcc) (ok bool, errText string) {
		deadline := time.Now().Add(240 * time.Second)
		for {
			if time.Now().After(deadline) {
				return false, "豆包回复超时"
			}
			if ctx.Err() != nil {
				return false, ""
			}
			pkt, err := readSSEPacket(rd)
			if pkt != "" {
				event, data := splitSSEPacket(pkt)
				addText, addReason, done, errMsg := acc.feedPacketFull(event, data)
				if acc.sectionID != "" {
					lastSecID = acc.sectionID
				}
				if acc.lastMsgIndex != nil {
					v := *acc.lastMsgIndex
					lastMsgIdx = &v
				}
				if errMsg != "" {
					return false, "上游失败：" + errMsg
				}
				if addReason != "" {
					acc.reasonSb.WriteString(addReason)
					totalReason.WriteString(addReason)
					emit(map[string]any{"reasoning_content": addReason}, "")
				}
				if addText != "" {
					if kw, _ := hitFailKeyword(addText); kw != "" && !emittedAnyContent {
						return false, "上游失败：" + truncateRunes(acc.text()+addText, 200)
					}
					acc.sb.WriteString(addText)
					pushText(addText)
				}
				if done {
					if tail := acc.reconcile(); tail != "" {
						pushText(tail)
					}
					return true, ""
				}
			}
			if err != nil {
				if acc.text() != "" || acc.brief != "" {
					if tail := acc.reconcile(); tail != "" {
						pushText(tail)
					}
					return true, ""
				}
				return false, "豆包连接中断"
			}
		}
	}

	acc := &inlineTextAcc{}
	ok, errMsg := consumeReader(live.read, acc)
	if ctx.Err() != nil {
		if onAbort != nil {
			onAbort()
		}
		return
	}
	if ok && (acc.text() != "" || acc.brief != "") {
		finishStream()
		return
	}
	// 若收到了异步子流句柄 FETCH_STREAM，续接 /chat/async/chunk_stream
	if a != nil && acc.fetchTaskID != "" {
		if abody, ard, aerr := p.openAsyncChunkStream(ctx, a, acc.fetchTaskID, acc.fetchScene); aerr == nil {
			acc2 := &inlineTextAcc{}
			ok2, errMsg2 := consumeReader(ard, acc2)
			abody.Close()
			if ctx.Err() != nil {
				if onAbort != nil {
					onAbort()
				}
				return
			}
			if ok2 && (acc2.text() != "" || acc2.brief != "") {
				finishStream()
				return
			}
			if errMsg2 != "" {
				errMsg = errMsg2
			}
		}
	}
	// 异步工作任务模型兜底：轮询 /im/chain/single
	if a != nil && rm.AgentMode == 1 {
		p.streamTextWithToolsOpts(ctx, a, live.ack.ConversationID, modelName, useTools, promptTokens, pw)
		if onSuccess != nil && ctx.Err() == nil {
			onSuccess(lastSecID, lastMsgIdx)
		}
		return
	}
	if errMsg == "" {
		errMsg = "豆包回复为空"
	}
	fail(errMsg)
}

func (p *Provider) streamTextWithTools(ctx context.Context, a *model.Account, conversationID, modelName string, useTools bool, w io.Writer) {
	p.streamTextWithToolsOpts(ctx, a, conversationID, modelName, useTools, 0, w)
}

func (p *Provider) streamTextWithToolsOpts(ctx context.Context, a *model.Account, conversationID, modelName string, useTools bool, promptTokens int, w io.Writer) {
	if !useTools {
		p.streamTextOpts(ctx, a, conversationID, modelName, promptTokens, w)
		return
	}
	text, reasoning, err := p.awaitReply(ctx, a, conversationID, 240*time.Second)
	if err != nil {
		errPayload, _ := json.Marshal(map[string]any{"error": map[string]any{"message": err.Error(), "type": "upstream_error"}})
		_, _ = w.Write(append(append([]byte("data: "), errPayload...), '\n', '\n'))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		return
	}
	chunkID := "chatcmpl-doubao-" + conversationID
	created := time.Now().Unix()
	emit := func(delta map[string]any, finish string) {
		choice := map[string]any{"index": 0, "delta": delta}
		if finish != "" {
			choice["finish_reason"] = finish
		}
		raw, _ := json.Marshal(map[string]any{
			"id": chunkID, "object": "chat.completion.chunk", "model": modelName,
			"created": created, "choices": []any{choice},
		})
		_, _ = w.Write(append(append([]byte("data: "), raw...), '\n', '\n'))
	}
	if reasoning != "" {
		emit(map[string]any{"reasoning_content": reasoning}, "")
	}
	clean, calls := extractToolCalls(text)
	if clean != "" {
		emit(map[string]any{"content": clean}, "")
	}
	if len(calls) > 0 {
		emit(map[string]any{"tool_calls": openAIToolCallsDeltaJSON(calls)}, "")
		emit(map[string]any{}, "tool_calls")
	} else {
		emit(map[string]any{}, "stop")
	}
	if compTok := estimateTokens(text) + estimateTokens(reasoning); promptTokens > 0 || compTok > 0 {
		uRaw, _ := json.Marshal(map[string]any{
			"id": chunkID, "object": "chat.completion.chunk", "model": modelName,
			"created": created, "choices": []any{},
			"usage": map[string]any{
				"prompt_tokens": promptTokens, "completion_tokens": compTok, "total_tokens": promptTokens + compTok,
			},
		})
		_, _ = w.Write(append(append([]byte("data: "), uRaw...), '\n', '\n'))
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
}

// streamText 轮询文本并增量写 OpenAI SSE（出错时写错误事件后 [DONE]）。
func (p *Provider) streamText(ctx context.Context, a *model.Account, conversationID, modelName string, w io.Writer) {
	p.streamTextOpts(ctx, a, conversationID, modelName, 0, w)
}

func (p *Provider) streamTextOpts(ctx context.Context, a *model.Account, conversationID, modelName string, promptTokens int, w io.Writer) {
	chunkID := "chatcmpl-doubao-" + conversationID
	created := time.Now().Unix()
	emit := func(delta map[string]any, finish string) {
		choice := map[string]any{"index": 0, "delta": delta}
		if finish != "" {
			choice["finish_reason"] = finish
		}
		chunk := map[string]any{
			"id": chunkID, "object": "chat.completion.chunk", "model": modelName,
			"created": created, "choices": []any{choice},
		}
		raw, _ := json.Marshal(chunk)
		_, _ = w.Write(append(append([]byte("data: "), raw...), '\n', '\n'))
	}
	sent := ""
	sentReason := ""
	stable := 0
	deadline := time.Now().Add(240 * time.Second)
	confirmRounds := 0
	fail := func(msg string) {
		errPayload, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
		_, _ = w.Write(append(append([]byte("data: "), errPayload...), '\n', '\n'))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}
	for time.Now().Before(deadline) && ctx.Err() == nil {
		cr, err := p.pollChain(ctx, a, conversationID)
		if err != nil {
			if pe, ok := err.(*provider.Error); ok && pe.Kind == provider.ErrAuth {
				fail(err.Error())
				return
			}
			if !waitPoll(ctx, 3*time.Second) {
				break
			}
			continue
		}
		if readClarifyState(cr) && confirmRounds < 4 {
			confirmRounds++
			_ = p.sendConfirm(ctx, a, conversationID, "确认")
			if !waitPoll(ctx, 2*time.Second) {
				break
			}
			continue
		}
		text, reasoning := parseConversationReply(cr)
		if len(reasoning) > len(sentReason) {
			emit(map[string]any{"reasoning_content": reasoning[len(sentReason):]}, "")
			sentReason = reasoning
		}
		if text != "" {
			if kw, _ := hitFailKeyword(text); kw != "" {
				fail("上游失败：" + text)
				return
			}
			if len(text) > len(sent) {
				delta := text[len(sent):]
				sent = text
				stable = 0
				emit(map[string]any{"content": delta}, "")
			} else if len(text) == len(sent) && sent != "" {
				// 文本连续两轮不变视为完成（豆包文本通常整段刷新）
				stable++
				if stable >= 2 {
					emit(map[string]any{}, "stop")
					if compTok := estimateTokens(sent) + estimateTokens(sentReason); promptTokens > 0 || compTok > 0 {
						uRaw, _ := json.Marshal(map[string]any{
							"id": chunkID, "object": "chat.completion.chunk", "model": modelName,
							"created": created, "choices": []any{},
							"usage": map[string]any{
								"prompt_tokens": promptTokens, "completion_tokens": compTok, "total_tokens": promptTokens + compTok,
							},
						})
						_, _ = w.Write(append(append([]byte("data: "), uRaw...), '\n', '\n'))
					}
					_, _ = w.Write([]byte("data: [DONE]\n\n"))
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2500 * time.Millisecond):
		}
	}
	if ctx.Err() == nil {
		fail("豆包回复超时")
	}
}

// awaitText 阻塞轮询直到助手文本稳定（或超时）。
func (p *Provider) awaitText(ctx context.Context, a *model.Account, conversationID string, timeout time.Duration) (string, error) {
	ans, _, err := p.awaitReply(ctx, a, conversationID, timeout)
	return ans, err
}

func (p *Provider) awaitReply(ctx context.Context, a *model.Account, conversationID string, timeout time.Duration) (string, string, error) {
	deadline := time.Now().Add(timeout)
	sent, sentReason, stable := "", "", 0
	confirmRounds := 0
	for time.Now().Before(deadline) && ctx.Err() == nil {
		cr, err := p.pollChain(ctx, a, conversationID)
		if err != nil {
			if pe, ok := err.(*provider.Error); ok && pe.Kind == provider.ErrAuth {
				return "", "", err
			}
			if !waitPoll(ctx, 3*time.Second) {
				break
			}
			continue
		}
		if readClarifyState(cr) && confirmRounds < 4 {
			confirmRounds++
			_ = p.sendConfirm(ctx, a, conversationID, "确认")
			if !waitPoll(ctx, 2*time.Second) {
				break
			}
			continue
		}
		text, reasoning := parseConversationReply(cr)
		if reasoning != "" {
			sentReason = reasoning
		}
		if text != "" {
			if kw, quota := hitFailKeyword(text); kw != "" {
				kind := provider.ErrUpstream
				if quota {
					kind = provider.ErrQuota
				}
				return "", "", &provider.Error{Kind: kind, Msg: "上游失败: " + truncateRunes(text, 300)}
			}
			if text == sent {
				stable++
				if stable >= 2 {
					return sent, sentReason, nil
				}
			} else {
				sent, stable = text, 0
			}
		}
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(2500 * time.Millisecond):
		}
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	if sent != "" {
		return sent, sentReason, nil
	}
	return "", "", &provider.Error{Kind: provider.ErrUpstream, Msg: "豆包回复超时"}
}

func waitPoll(ctx context.Context, delay time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}

// flattenContent OpenAI / Responses / Anthropic 转换后的分段数组 → 纯文本。
func flattenContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var arr []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Content  string `json:"content"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url,omitempty"`
		File *struct {
			Filename string `json:"filename"`
			FileData string `json:"file_data"`
		} `json:"file,omitempty"`
	}
	if json.Unmarshal(raw, &arr) == nil {
		var out []string
		for _, part := range arr {
			switch {
			case part.Text != "":
				out = append(out, part.Text)
			case part.Content != "":
				out = append(out, part.Content)
			case part.ImageURL != nil && part.ImageURL.URL != "":
				if strings.HasPrefix(part.ImageURL.URL, "http") {
					out = append(out, "[图片: "+part.ImageURL.URL+"]")
				} else if strings.HasPrefix(part.ImageURL.URL, "data:image/") {
					out = append(out, "[用户上传了一张图片附件]")
				}
			case part.File != nil && part.File.FileData != "":
				name := part.File.Filename
				if name == "" {
					name = "attachment"
				}
				if idx := strings.Index(part.File.FileData, ";base64,"); idx > 0 {
					mime := strings.TrimPrefix(part.File.FileData[:idx], "data:")
					if strings.HasPrefix(mime, "text/") || strings.Contains(mime, "json") || strings.Contains(mime, "xml") {
						if dec, err := base64.StdEncoding.DecodeString(part.File.FileData[idx+8:]); err == nil && len(dec) > 0 {
							out = append(out, fmt.Sprintf("[文件 %s]:\n%s", name, string(dec)))
							continue
						}
					}
				}
				out = append(out, "[附件: "+name+"]")
			}
		}
		return strings.Join(out, "\n")
	}
	return ""
}

// openAICompletion 非流式响应体（无工具/无思考链兼容入口）。
func openAICompletion(modelName, text string) map[string]any {
	return openAICompletionFull(modelName, text, "", false)
}

func openAICompletionFull(modelName, text, reasoning string, useTools bool) map[string]any {
	return openAICompletionWithUsage(modelName, text, reasoning, useTools, 0)
}

func openAICompletionWithUsage(modelName, text, reasoning string, useTools bool, promptTokens int) map[string]any {
	finishReason := "stop"
	msg := map[string]any{"role": "assistant", "content": text}
	if reasoning != "" {
		msg["reasoning_content"] = reasoning
	}
	if useTools {
		clean, calls := extractToolCalls(text)
		if len(calls) > 0 {
			if clean == "" {
				msg["content"] = nil
			} else {
				msg["content"] = clean
			}
			msg["tool_calls"] = openAIToolCallsJSON(calls)
			finishReason = "tool_calls"
		}
	}
	promptEst := promptTokens
	compEst := estimateTokens(text) + estimateTokens(reasoning)
	return map[string]any{
		"id":      "chatcmpl-doubao-" + randomLocalId(),
		"object":  "chat.completion",
		"created": timeNowMs() / 1000,
		"model":   modelName,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       msg,
			"finish_reason": finishReason,
		}},
		"usage": map[string]any{
			"prompt_tokens":     promptEst,
			"completion_tokens": compEst,
			"total_tokens":      promptEst + compEst,
		},
	}
}
