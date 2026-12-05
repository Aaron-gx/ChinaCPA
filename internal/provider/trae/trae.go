// Package trae 实现字节 Trae（CN SOLO 免费通道）provider。
// 2026-10 起上游切换到 PKCE 授权码登录流（client ono9krqynydwx5 / auth_from=trae /
// IDE 3.3.62 / 设备密钥证明），登录回调携带 AuthCode，经
// POST /trae/api/v3/oauth/ExchangeToken（PKCE verifier + DeviceInfo）换取令牌。
// 对话经 scene 路由：主 scene chat_v3，回退 solo_work_lite。
// 接口口径移植自 cli2api（internal/providers/trae）与 trae2api-web 的实测结论。
package trae

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"chinacpa/internal/model"
	"chinacpa/internal/provider"
)

const (
	agentHost   = "https://trae-api-cn.mchost.guru"
	ugHost      = "https://api.trae.cn"
	oauthHost   = "https://api.trae.com.cn"
	consoleHost = "https://www.trae.cn"
	// 国际版预留（trae.ai 家族；上游无公开反代实测，host 可按回调覆盖）
	consoleHostIntl = "https://www.trae.ai"

	clientID       = "ono9krqynydwx5" // PKCE 登录客户端
	legacyClientID = "en1oxy7wnw8j9n" // 旧 refresh token 的签发客户端
	authFrom       = "trae"
	appID          = "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8"
	ideVersion     = "3.4.28"
	ideVersionCode = "20260811"
	deviceBrand    = "83DG"
	osVersion      = "Windows 11 Pro"
	primaryScene   = "chat_v3"        // 主 scene：目录超集
	fallbackScene  = "solo_work_lite" // 回退 scene
	pluginVersion  = "2.3.110868"

	epChat          = "/api/agent/v3/llm_utils_chat"
	epModels        = "/api/ide/v1/get_detail_param"
	epExchange      = "/cloudide/api/v3/trae/oauth/ExchangeToken"
	epExchangeCode  = "/trae/api/v3/oauth/ExchangeToken"
	epUserInfo      = "/cloudide/api/v3/trae/GetUserInfo"
	epCheckinStatus = "/trae/api/v2/ug/checkin_credits/status"
	epCheckinClaim  = "/trae/api/v2/ug/checkin_credits/claim"
	epEntUsage      = "/trae/api/v2/pay/ide_user_ent_usage"
)

// Provider Trae 实现。
type Provider struct {
	http            *http.Client
	streamHTTP      *http.Client
	deviceRegistrar func(context.Context) (string, error)

	mu       sync.Mutex
	sessions map[string]*loginPending // trace -> 登录会话

	// catalogMu 模型目录缓存（model → scene）
	catalogMu sync.Mutex
	catalog   map[string]string
}

type loginPending struct {
	session    *model.LoginSession
	trace      string
	machine    string
	device     string
	deviceKey  string
	verifier   string
	done       bool
	failed     bool
	exchanging bool // 回调已到，令牌交换进行中（防重复回调）
	message    string
	acct       *model.Account
	createdAt  time.Time
	finishedAt time.Time
}

// purgeStaleLocked 清理过期登录会话（调用方持锁）：未完成 >30 分钟、
// 已完成/失败 >10 分钟。完成态会话必须保留一段时间——回调先到、面板轮询
// 后到，立即删除会让轮询永远读不到「成功」，误报会话过期。
func (p *Provider) purgeStaleLocked() {
	now := time.Now()
	for k, v := range p.sessions {
		if v.finishedAt.IsZero() {
			if now.Sub(v.createdAt) > 30*time.Minute {
				delete(p.sessions, k)
			}
			continue
		}
		if now.Sub(v.finishedAt) > 10*time.Minute {
			delete(p.sessions, k)
		}
	}
}

// New 构造。
func New() *Provider {
	tr := &http.Transport{
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
	}
	regHTTP := &http.Client{Timeout: 8 * time.Second, Transport: tr}
	return &Provider{
		http:       &http.Client{Timeout: 120 * time.Second, Transport: tr},
		streamHTTP: &http.Client{Transport: tr},
		deviceRegistrar: func(ctx context.Context) (string, error) {
			return registerDesktopDevice(ctx, regHTTP)
		},
		sessions: map[string]*loginPending{},
		catalog:  map[string]string{},
	}
}

func (p *Provider) ID() string          { return "trae" }
func (p *Provider) DisplayName() string { return "Trae（字节 SOLO 免费通道）" }

// ── 请求头 ───────────────────────────────────────────────

func clientUA() string { return "Trae/" + ideVersion }

func (p *Provider) soloHeaders(req *http.Request, a *model.Account, stream bool) {
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("User-Agent", clientUA())
	if a.AccessToken != "" {
		req.Header.Set("Authorization", "Cloud-IDE-JWT "+a.AccessToken)
		req.Header.Set("X-Cloudide-Token", a.AccessToken)
		req.Header.Set("X-Ide-Token", a.AccessToken)
	}
	if a.UID != "" {
		req.Header.Set("X-Uid", a.UID)
	}
	req.Header.Set("X-App-Id", appID)
	req.Header.Set("X-App-Version", "default")
	req.Header.Set("X-Ide-Version", ideVersion)
	req.Header.Set("X-Ide-Version-Code", ideVersionCode)
	req.Header.Set("X-App-Version-Code", ideVersionCode)
	req.Header.Set("X-Ide-Version-Type", "stable")
	req.Header.Set("X-Device-Type", "windows")
	req.Header.Set("X-OS-Version", osVersion)
	req.Header.Set("X-Device-Brand", deviceBrand)
	req.Header.Set("Request-Traffic-Type", "prod")
	if a.MachineID != "" {
		req.Header.Set("X-Machine-Id", a.MachineID)
	}
	if a.DeviceID != "" {
		req.Header.Set("X-Device-Id", a.DeviceID)
	}
}

func ugDeviceIDOf(a *model.Account) string {
	if a == nil {
		return ""
	}
	if a.UgDeviceID != "" {
		return a.UgDeviceID
	}
	return a.DeviceID
}

func (p *Provider) registerDevice(ctx context.Context) (string, error) {
	if p.deviceRegistrar != nil {
		return p.deviceRegistrar(ctx)
	}
	return registerDesktopDevice(ctx, nil)
}

func (p *Provider) allocDeviceID(ctx context.Context) string {
	if did, err := p.registerDevice(ctx); err == nil && isValidRegisteredDeviceID(did) {
		return did
	}
	// 离线兜底对齐 Trae CN localDeviceId 形态（aha-<32hex>）
	return "aha-" + hex32()
}

// ensureUgDeviceID 为旧版 32 位 hex 伪设备号的已纳管账号补齐真实字节 did，
// 同时不改动其绑定了设备公钥的 OAuth DeviceID。
func (p *Provider) ensureUgDeviceID(ctx context.Context, a *model.Account) bool {
	if a == nil || !isLegacyHex32(a.DeviceID) || isValidRegisteredDeviceID(a.UgDeviceID) {
		return false
	}
	did, err := p.registerDevice(ctx)
	if err != nil || !isValidRegisteredDeviceID(did) {
		return false
	}
	a.UgDeviceID = did
	return true
}

func (p *Provider) ugHeaders(req *http.Request, a *model.Account) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", clientUA())
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+a.AccessToken)
	req.Header.Set("X-User-Region", "CN")
	req.Header.Set("X-Device-Brand", deviceBrand)
	req.Header.Set("X-Device-Type", "windows")
	req.Header.Set("X-OS-Version", osVersion)
	req.Header.Set("X-App-Version", ideVersion)
	if did := ugDeviceIDOf(a); did != "" {
		req.Header.Set("X-Device-Id", did)
	}
}

func oauthHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", clientUA())
}

// ── 登录（PKCE 授权码流，2026-10 新流程） ─────────────────

func hex32() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func hex16() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// buildLoginURL 构造默认 TRAE CN 3.4.28 授权 URL（豆包通行证统一入口）。
func buildLoginURL(machineID, deviceID, callbackURL, trace, verifier string) string {
	return buildLoginURLWithMode(machineID, deviceID, callbackURL, trace, verifier, "doubao")
}

// buildLoginURLWithMode 支持两套官方登录口并存：
// - mode="doubao"（默认）：带 doubao_passport=1&loginScope=toc，进入新版豆包通行证融合登录口；
// - mode="legacy"：不带 doubao_passport，进入旧版独立 MarsCode/Trae 登录口（同手机号可拥有独立旧版积分池与每日 +100 签到）。
func buildLoginURLWithMode(machineID, deviceID, callbackURL, trace, verifier, mode string) string {
	v := url.Values{}
	v.Set("login_version", "1")
	v.Set("auth_from", authFrom)
	v.Set("login_channel", "native_ide")
	v.Set("plugin_version", pluginVersion)
	v.Set("auth_type", "local")
	v.Set("client_id", clientID)
	v.Set("redirect", "0")
	v.Set("login_trace_id", trace)
	v.Set("auth_callback_url", callbackURL)
	v.Set("machine_id", machineID)
	v.Set("device_id", deviceID)
	v.Set("x_device_id", deviceID)
	v.Set("x_machine_id", machineID)
	v.Set("x_device_brand", "PC")
	v.Set("x_device_type", "windows")
	v.Set("x_os_version", "10.0.22631")
	v.Set("x_app_version", ideVersion)
	v.Set("x_app_type", "stable")
	if !strings.EqualFold(mode, "legacy") {
		v.Set("doubao_passport", "1")
		v.Set("loginScope", "toc")
	}
	if verifier != "" {
		v.Set("code_challenge", pkceChallenge(verifier))
		v.Set("code_challenge_method", "S256")
	}
	return consoleHost + "/authorization?" + v.Encode()
}

func normalizeCallbackBase(base string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return "http://127.0.0.1:8313"
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return strings.TrimSuffix(base, "/")
	}
	h := u.Hostname()
	if strings.EqualFold(h, "localhost") || h == "::1" {
		if port := u.Port(); port != "" {
			u.Host = "127.0.0.1:" + port
		} else {
			u.Host = "127.0.0.1"
		}
	}
	return strings.TrimSuffix(u.String(), "/")
}

// StartLogin 发起默认（豆包通行证）PKCE 登录。
func (p *Provider) StartLogin(ctx context.Context, callbackBase string) (*model.LoginSession, error) {
	return p.StartLoginWithMode(ctx, callbackBase, "doubao")
}

// StartLoginWithMode 按指定登录口（doubao / legacy）发起 PKCE 登录：
// 先向字节设备中心注册独立真实 did + 生成设备密钥对 + code_verifier，等浏览器回调。
func (p *Provider) StartLoginWithMode(ctx context.Context, callbackBase, mode string) (*model.LoginSession, error) {
	machineID := hex32() + hex32()
	deviceID := p.allocDeviceID(ctx)
	deviceKey, _, err := generateDeviceKey()
	if err != nil {
		return nil, fmt.Errorf("生成设备密钥失败: %w", err)
	}
	callbackURL := normalizeCallbackBase(callbackBase) + "/authorize"
	trace := hex16()
	verifier := ""
	if v, _, err := pkcePair(); err == nil {
		verifier = v
	}
	s := &model.LoginSession{
		Provider:    p.ID(),
		ID:          trace,
		URL:         buildLoginURLWithMode(machineID, deviceID, callbackURL, trace, verifier, mode),
		CallbackURL: callbackURL,
		State:       trace,
	}
	p.mu.Lock()
	p.purgeStaleLocked()
	p.sessions[trace] = &loginPending{
		session: s, trace: trace, machine: machineID, device: deviceID,
		deviceKey: deviceKey, verifier: verifier, createdAt: time.Now(),
	}
	p.mu.Unlock()
	return s, nil
}

// PollLogin 轮询登录（回调侧完成后这里返回成功）。
func (p *Provider) PollLogin(ctx context.Context, s *model.LoginSession) (*model.PollResult, error) {
	p.mu.Lock()
	p.purgeStaleLocked()
	pend := p.sessions[s.State]
	p.mu.Unlock()
	if pend == nil {
		return &model.PollResult{Status: model.LoginFailed, Message: "登录会话已过期（若账号已出现在列表中即纳管成功），请重新发起"}, nil
	}
	if pend.failed {
		return &model.PollResult{Status: model.LoginFailed, Message: pend.message}, nil
	}
	if pend.done && pend.acct != nil {
		return &model.PollResult{Status: model.LoginDone, Account: pend.acct}, nil
	}
	if pend.exchanging {
		return &model.PollResult{Status: model.LoginPending, Message: "已收到授权回调，正在交换令牌并纳管…"}, nil
	}
	return &model.PollResult{Status: model.LoginPending, Message: "等待浏览器授权完成（成功后自动回调纳管）"}, nil
}

// callbackInfo 回调解析结果。
type callbackInfo struct {
	AuthCode     string
	RefreshToken string
	AccessToken  string
	Trace        string
	APIHost      string
	UID          string
	Nickname     string
	ExpiresAt    int64
}

// parseCallback 解析回调 URL：授权码（含 authCodeInfo 嵌套）、legacy refreshToken、
// userInfo、userJwt、host 区域提示。
func parseCallback(rawURL string) (callbackInfo, error) {
	var info callbackInfo
	u, err := url.Parse(rawURL)
	if err != nil {
		return info, fmt.Errorf("解析回调 URL 失败: %w", err)
	}
	q := u.Query()
	info.AuthCode = firstNonEmpty(q.Get("code"), q.Get("authCode"), q.Get("auth_code"))
	info.RefreshToken = firstNonEmpty(q.Get("refreshToken"), q.Get("refresh_token"))
	info.AccessToken = firstNonEmpty(q.Get("accessToken"))
	info.Trace = firstNonEmpty(q.Get("loginTraceID"), q.Get("login_trace_id"))
	if info.AuthCode == "" {
		if raw := firstNonEmpty(q.Get("authCodeInfo"), q.Get("auth_code_info")); raw != "" {
			var nested struct {
				AuthCode string `json:"AuthCode"`
				Code     string `json:"code"`
			}
			if json.Unmarshal([]byte(raw), &nested) == nil {
				info.AuthCode = firstNonEmpty(nested.AuthCode, nested.Code)
			}
		}
	}
	if host := strings.TrimSpace(q.Get("host")); host != "" &&
		(strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://")) {
		info.APIHost = strings.TrimRight(host, "/")
	}
	if ui := q.Get("userInfo"); ui != "" {
		for i := 0; i < 2; i++ { // 可能双重 URL 编码
			if dec, e := url.QueryUnescape(ui); e == nil && dec != ui {
				ui = dec
			}
		}
		var nested struct {
			UserID        string `json:"UserID"`
			ScreenName    string `json:"ScreenName"`
			UID           string `json:"uid"`
			Nickname      string `json:"nickname"`
			TenantID      string `json:"TenantID"`
			UIDFusionInfo struct {
				OldUID string `json:"OldUID"`
			} `json:"UIDFusionInfo"`
		}
		if json.Unmarshal([]byte(ui), &nested) == nil {
			info.UID = firstNonEmpty(nested.UIDFusionInfo.OldUID, nested.UserID, nested.UID)
			info.Nickname = firstNonEmpty(nested.ScreenName, nested.Nickname)
			_ = nested.TenantID
		}
	}
	if uj := q.Get("userJwt"); uj != "" {
		var jwt struct {
			Token         string `json:"Token"`
			RefreshToken  string `json:"RefreshToken"`
			TokenExpireAt int64  `json:"TokenExpireAt"`
		}
		if json.Unmarshal([]byte(uj), &jwt) == nil {
			if info.RefreshToken == "" {
				info.RefreshToken = jwt.RefreshToken
			}
			if jwt.Token != "" {
				info.AccessToken = jwt.Token
			}
			if jwt.TokenExpireAt != 0 {
				info.ExpiresAt = normExpires(jwt.TokenExpireAt)
			}
		}
	}
	if info.AuthCode == "" && info.RefreshToken == "" && info.AccessToken == "" {
		return info, fmt.Errorf("回调缺少授权码 / refreshToken / userJwt")
	}
	return info, nil
}

// HandleCallback 处理 /trae/callback：优先 PKCE 授权码兑换，回退 legacy refresh。
func (p *Provider) HandleCallback(q url.Values) (*model.PollResult, error) {
	rawURL := ""
	if len(q) > 0 {
		rawURL = "?"
	}
	_ = rawURL
	// 直接用 Values 重建解析（复用 parseCallback 逻辑）
	fake := url.Values{}
	for k, v := range q {
		for _, item := range v {
			fake.Set(k, item)
		}
	}
	info, err := parseCallback("/callback?" + fake.Encode())
	if err != nil {
		return nil, err
	}
	// 找到 pending（trace 匹配优先，否则最早的）
	p.mu.Lock()
	var pend *loginPending
	if info.Trace != "" {
		pend = p.sessions[info.Trace]
	}
	if pend == nil {
		for _, v := range p.sessions {
			pend = v
			break
		}
	}
	p.mu.Unlock()
	// 有 pending 会话：后台异步交换令牌（授权码交换+用户信息是多次网络调用，
	// 同步做会让回调页面干等数十秒，浏览器表现像卡死），面板轮询会取到最终结果。
	if pend != nil {
		p.mu.Lock()
		if pend.exchanging {
			p.mu.Unlock()
			return &model.PollResult{Status: model.LoginPending, Message: "已收到授权回调，正在交换令牌并纳管…"}, nil
		}
		pend.exchanging = true
		p.mu.Unlock()
		infoCopy, pendRef := info, pend
		go func() {
			var res *model.Account
			var err error
			func() {
				defer func() {
					if r := recover(); r != nil {
						err = fmt.Errorf("令牌交换异常: %v", r)
					}
				}()
				res, err = p.finishCallback(pendRef, infoCopy)
			}()
			p.mu.Lock()
			if err != nil {
				pendRef.failed, pendRef.message, pendRef.finishedAt = true, err.Error(), time.Now()
			} else {
				pendRef.done, pendRef.acct, pendRef.finishedAt = true, res, time.Now()
			}
			p.mu.Unlock()
		}()
		return &model.PollResult{Status: model.LoginPending, Message: "已收到授权回调，正在交换令牌并纳管…"}, nil
	}
	// 无 pending（票据丢失，如服务重启后回调）：同步完成，账号仍可纳管
	a, err := p.finishCallback(nil, info)
	if err != nil {
		return nil, err
	}
	return &model.PollResult{Status: model.LoginDone, Account: a}, nil
}

// finishCallback 交换令牌并构建账号（pend 为 nil 时不再写回 pending 状态）。
func (p *Provider) finishCallback(pend *loginPending, info callbackInfo) (*model.Account, error) {
	a := &model.Account{Provider: p.ID(), UID: info.UID, Nickname: info.Nickname, AuthHost: info.APIHost}
	if pend != nil {
		a.MachineID, a.DeviceID, a.DevicePrivateKey = pend.machine, pend.device, pend.deviceKey
	}
	if a.MachineID == "" {
		a.MachineID = hex32() + hex32()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if a.DeviceID == "" {
		a.DeviceID = p.allocDeviceID(ctx)
	}
	switch {
	case info.AuthCode != "":
		a.RefreshClientID = clientID
		if _, err := p.exchangeAuthCode(ctx, a, info.AuthCode, pendVerifier(pend)); err != nil {
			return nil, fmt.Errorf("授权码兑换失败: %w", err)
		}
	case info.RefreshToken != "":
		a.AccessToken = info.AccessToken
		a.RefreshToken = info.RefreshToken
		a.ExpiresAt = info.ExpiresAt
		a.RefreshClientID = legacyClientID
		if _, err := p.refreshTokenExchange(ctx, a, true); err != nil {
			return nil, fmt.Errorf("令牌交换失败: %w", err)
		}
	default:
		a.AccessToken = info.AccessToken
		a.ExpiresAt = info.ExpiresAt
	}
	// 对齐 Trae CN convertCredentialToUserInfo：兑换令牌后优先调用 GetUserInfo（含 GetUIDFusionInfo）
	// 获取豆包融合后的真实 UID 与昵称（如「仁王祭司」），失败时回退回调携带的 userInfo。
	if a.AccessToken != "" {
		if uid, nick, _, err := p.getUserInfo(ctx, a); err == nil {
			if uid != "" {
				a.UID = uid
			}
			if nick != "" {
				a.Nickname = nick
			}
		}
	}
	if a.UID == "" {
		a.UID = "trae-" + hex16()
	}
	return a, nil
}

func pendVerifier(p *loginPending) string {
	if p == nil {
		return ""
	}
	return p.verifier
}

func (p *Provider) failPending(pend *loginPending, msg string) {
	if pend == nil {
		return
	}
	p.mu.Lock()
	pend.failed, pend.message, pend.finishedAt = true, msg, time.Now()
	p.mu.Unlock()
}

func buildDeviceInfo(a *model.Account) map[string]any {
	deviceInfo := map[string]any{
		"DeviceID":      a.DeviceID,
		"MachineID":     a.MachineID,
		"PlatformCode":  "IDE_PC",
		"DeviceType":    "PC",
		"DeviceName":    "ChinaCPA",
		"ClientVersion": ideVersion,
		"OSInfo":        "windows",
		"OSVersion":     osVersion,
		"DeviceBrand":   deviceBrand,
	}
	if pub := devicePublicKeyPEM(a.DevicePrivateKey); pub != "" {
		deviceInfo["DevicePublicKey"] = pub
	}
	return deviceInfo
}

func oauthCandidateHosts(a *model.Account, primary string) []string {
	hosts := []string{primary}
	add := func(h string) {
		h = strings.TrimRight(strings.TrimSpace(h), "/")
		if h == "" {
			return
		}
		for _, ex := range hosts {
			if ex == h {
				return
			}
		}
		hosts = append(hosts, h)
	}
	if a != nil {
		add(a.AuthHost)
	}
	add(ugHost)
	add(oauthHost)
	return hosts
}

// exchangeAuthCode PKCE 授权码兑换（DeviceInfo + DevicePublicKey）。
func (p *Provider) exchangeAuthCode(ctx context.Context, a *model.Account, authCode, verifier string) (bool, error) {
	body, _ := json.Marshal(map[string]any{
		"ClientID":     clientID,
		"AuthCode":     authCode,
		"CodeVerifier": verifier,
		"IDEVersion":   ideVersion,
		"DeviceInfo":   buildDeviceInfo(a),
	})
	var lastErr error
	for _, host := range oauthCandidateHosts(a, ugHost) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+epExchangeCode, bytes.NewReader(body))
		if err != nil {
			return false, err
		}
		oauthHeaders(req)
		data, err := p.doJSON(req)
		if err == nil {
			if err := applyExchangeResult(a, data); err != nil {
				return false, err
			}
			return true, nil
		}
		lastErr = err
	}
	return false, lastErr
}

// refreshTokenExchange 刷新访问令牌：
// - v3 PKCE 账号（ono9krqynydwx5 + DevicePrivateKey）：调用 POST /trae/api/v3/oauth/ExchangeToken，
//   携带 DeviceInfo 与 EC P-256 DeviceProof 签名（对齐 Trae CN 3.4.28 exchangeTokenByRefreshToken）；
// - 旧版 refresh token（en1oxy7wnw8j9n）：回退 /cloudide/api/v3/trae/oauth/ExchangeToken。
func (p *Provider) refreshTokenExchange(ctx context.Context, a *model.Account, force bool) (bool, error) {
	ugChanged := p.ensureUgDeviceID(ctx, a)
	if strings.TrimSpace(a.RefreshToken) == "" {
		return ugChanged, nil
	}
	if !force && a.ExpiresAt > 0 && time.Now().Add(10*time.Minute).Unix() < a.ExpiresAt && a.AccessToken != "" {
		return ugChanged, nil
	}
	cid := a.RefreshClientID
	if cid == "" {
		if a.DevicePrivateKey != "" {
			cid = clientID
		} else {
			cid = legacyClientID
		}
	}
	if cid == clientID && a.DevicePrivateKey != "" {
		proof, err := signDeviceProof(http.MethodPost, epExchangeCode, cid, a.RefreshToken, a.DevicePrivateKey)
		if err != nil {
			return ugChanged, fmt.Errorf("生成设备签名失败: %w", err)
		}
		body, _ := json.Marshal(map[string]any{
			"ClientID":     cid,
			"ClientSecret": "",
			"RefreshToken": a.RefreshToken,
			"DeviceInfo":   buildDeviceInfo(a),
			"DeviceProof":  proof,
			"IDEVersion":   ideVersion,
		})
		var lastErr error
		for _, host := range oauthCandidateHosts(a, ugHost) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+epExchangeCode, bytes.NewReader(body))
			if err != nil {
				return ugChanged, err
			}
			oauthHeaders(req)
			if a.AccessToken != "" {
				req.Header.Set("x-cloudide-token", a.AccessToken)
			}
			data, err := p.doJSON(req)
			if err == nil {
				if err := applyExchangeResult(a, data); err != nil {
					return ugChanged, err
				}
				return true, nil
			}
			lastErr = err
		}
		return ugChanged, lastErr
	}

	host := oauthHost
	if a.AuthHost != "" {
		host = a.AuthHost
	}
	body, _ := json.Marshal(map[string]any{
		"ClientID":     cid,
		"RefreshToken": a.RefreshToken,
		"ClientSecret": "-",
		"UserID":       "",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+epExchange, bytes.NewReader(body))
	if err != nil {
		return ugChanged, err
	}
	oauthHeaders(req)
	data, err := p.doJSON(req)
	if err != nil {
		return ugChanged, err
	}
	if err := applyExchangeResult(a, data); err != nil {
		return ugChanged, err
	}
	return true, nil
}

// applyExchangeResult 应用 ExchangeToken/授权码兑换响应。
func applyExchangeResult(a *model.Account, data json.RawMessage) error {
	var resp struct {
		Result struct {
			Token               string `json:"Token"`
			TokenExpireAt       int64  `json:"TokenExpireAt"`
			TokenExpireDuration int64  `json:"TokenExpireDuration"`
			RefreshToken        string `json:"RefreshToken"`
			RefreshExpireAt     int64  `json:"RefreshExpireAt"`
		} `json:"Result"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("兑换响应解析失败: %w", err)
	}
	if strings.TrimSpace(resp.Result.Token) == "" {
		return fmt.Errorf("兑换响应无 token（可能授权码过期或重复使用），请重新登录")
	}
	a.AccessToken = resp.Result.Token
	if resp.Result.RefreshToken != "" {
		a.RefreshToken = resp.Result.RefreshToken
	}
	if resp.Result.TokenExpireAt != 0 {
		a.ExpiresAt = normExpires(resp.Result.TokenExpireAt)
	} else if resp.Result.TokenExpireDuration > 0 {
		a.ExpiresAt = time.Now().Add(time.Duration(resp.Result.TokenExpireDuration) * time.Second).Unix()
	}
	return nil
}

func normExpires(v int64) int64 {
	if v > 1e12 {
		return v / 1000
	}
	return v
}

// ImportCredential 支持粘贴 refreshToken（或 JSON：refresh_token/device 信息），
// 前缀 global: 切国际版 host。
func (p *Provider) ImportCredential(ctx context.Context, raw string) (*model.Account, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("凭证为空")
	}
	a := &model.Account{Provider: p.ID(), RefreshClientID: legacyClientID}
	region := ""
	if strings.HasPrefix(strings.ToLower(raw), "global:") || strings.HasPrefix(strings.ToLower(raw), "intl:") {
		region = "global"
		raw = raw[strings.Index(raw, ":")+1:]
	}
	if strings.HasPrefix(raw, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return nil, fmt.Errorf("JSON 解析失败: %v", err)
		}
		str := func(keys ...string) string {
			for _, k := range keys {
				if v, ok := m[k].(string); ok && v != "" {
					return v
				}
			}
			return ""
		}
		a.AccessToken = str("access_token", "accessToken", "Token", "token")
		a.RefreshToken = str("refresh_token", "refreshToken", "RefreshToken")
		a.UID = str("uid", "userId", "UserID", "UserId")
		a.Nickname = str("nickname", "nickName", "ScreenName", "NickName")
		a.MachineID = str("machine_id", "machineId", "MachineID")
		a.DeviceID = str("device_id", "deviceId", "DeviceID")
		a.UgDeviceID = str("ug_device_id", "ugDeviceId")
		a.DevicePrivateKey = str("device_private_key", "devicePrivateKey", "privateKeyPEM")
		a.AuthHost = str("auth_host", "authHost", "host")
		if cid := str("refresh_client_id", "refreshClientId", "clientId", "ClientID"); cid != "" {
			a.RefreshClientID = cid
		} else if a.DevicePrivateKey != "" {
			a.RefreshClientID = clientID
		}
		if r := str("region", "realm"); r != "" {
			region = r
		}
	} else {
		a.RefreshToken = raw
	}
	if region == "global" || strings.EqualFold(a.Realm, "global") {
		a.Realm = "global"
		if a.AuthHost == "" {
			a.AuthHost = ugHost // 结构预留；国际版 host 以后续实测为准
		}
	}
	if a.AccessToken == "" && a.RefreshToken == "" {
		return nil, fmt.Errorf("凭证中未找到 refreshToken")
	}
	if a.MachineID == "" {
		a.MachineID = hex32() + hex32()
	}
	if a.DeviceID == "" {
		a.DeviceID = p.allocDeviceID(ctx)
	}
	if _, err := p.refreshTokenExchange(ctx, a, a.AccessToken == ""); err != nil && a.AccessToken == "" {
		return nil, err
	}
	if a.AccessToken != "" && (a.UID == "" || a.Nickname == "") {
		if uid, nick, _, err := p.getUserInfo(ctx, a); err == nil {
			if a.UID == "" && uid != "" {
				a.UID = uid
			}
			if a.Nickname == "" && nick != "" {
				a.Nickname = nick
			}
		}
	}
	if a.UID == "" {
		a.UID = "trae-" + hex16()
	}
	return a, nil
}

// RefreshToken 临期刷新（绑定签发客户端）。
func (p *Provider) RefreshToken(ctx context.Context, a *model.Account) (bool, error) {
	return p.refreshTokenExchange(ctx, a, false)
}

func (p *Provider) getUserInfo(ctx context.Context, a *model.Account) (uid, nickname, enterpriseID string, err error) {
	body, _ := json.Marshal(map[string]any{
		"ReqSource":        "IDE",
		"IDEVersion":       ideVersion,
		"GetUIDFusionInfo": true,
	})
	var data json.RawMessage
	var lastErr error
	for _, host := range oauthCandidateHosts(a, ugHost) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, host+epUserInfo, bytes.NewReader(body))
		if reqErr != nil {
			return "", "", "", reqErr
		}
		oauthHeaders(req)
		req.Header.Set("X-Cloudide-Token", a.AccessToken)
		data, lastErr = p.doJSON(req)
		if lastErr == nil {
			break
		}
	}
	if lastErr != nil {
		return "", "", "", lastErr
	}
	var raw struct {
		Result map[string]any `json:"Result"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", "", "", fmt.Errorf("userinfo 解析失败: %w", err)
	}
	str := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	res := raw.Result
	var oldUID string
	if fusion, ok := res["UIDFusionInfo"].(map[string]any); ok {
		oldUID = str(fusion, "OldUID", "oldUid")
	}
	uid = firstNonEmpty(oldUID, str(res, "UserID", "UserId", "userId", "uid"))
	nickname = str(res, "ScreenName", "NickName", "nickName", "nickname")
	enterpriseID = str(res, "EnterpriseId", "TenantID", "enterpriseId")
	return uid, nickname, enterpriseID, nil
}

// ── 额度查询 ─────────────────────────────────────────────

// entPack 权益包（user_entitlement_pack_list 的单项）。
type entPack struct {
	EntitlementBaseInfo struct {
		Quota struct {
			CreditsLimit int64 `json:"credits_limit"`
		} `json:"quota"`
	} `json:"entitlement_base_info"`
	Usage struct {
		CreditsAmount float64 `json:"credits_amount"`
	} `json:"usage"`
}

// sumPacks 汇总权益包额度；credits_limit<=0 的包（仅功能开关、无数值）跳过。
func sumPacks(list []entPack) (remain, limit, used int64, packs int) {
	for _, pk := range list {
		l := pk.EntitlementBaseInfo.Quota.CreditsLimit
		if l <= 0 {
			continue
		}
		u := int64(pk.Usage.CreditsAmount)
		limit += l
		used += u
		remain += l - u
		packs++
	}
	return
}

// Quota 额度：对齐 Trae CN 3.4.28 _fetchEntitlementUsageRaw + Kit() 统一口径。
// 请求携带 {"require_usage":true,"req_source":1}：
// 1. 优先读取新版豆包融合积分池 total_balance / balance_summary（与客户端右上角 ✨ 积分数值完全一致）；
// 2. 次选服务端 usage_summary（旧版账号）；
// 3. 回落累加 user_entitlement_pack_list；
// 4. 全部为空时再用签到池 / 对话流 notify_usage 兜底。
func (p *Provider) Quota(ctx context.Context, a *model.Account) (*model.QuotaInfo, error) {
	p.ensureUgDeviceID(ctx, a)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ugHost+epEntUsage, bytes.NewReader([]byte(`{"require_usage":true,"req_source":1}`)))
	if err != nil {
		return nil, err
	}
	p.ugHeaders(req, a)
	data, err := p.doJSON(req)
	if err != nil {
		return nil, err
	}
	var resp struct {
		TotalBalance     *json.Number `json:"total_balance"`
		IsCreditsBilling bool         `json:"is_credits_billing"`
		BalanceSummary   []struct {
			Source       int         `json:"source"` // 1=Trae, 2=Doubao
			TotalBalance json.Number `json:"total_balance"`
		} `json:"balance_summary"`
		UsageSummary struct {
			TotalAmount    json.Number `json:"total_amount"`
			ConsumedAmount json.Number `json:"consumed_amount"`
		} `json:"usage_summary"`
		UserEntitlementPackList []entPack `json:"user_entitlement_pack_list"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("额度解析失败: %w", err)
	}

	remain, limit, used, packs := sumPacks(resp.UserEntitlementPackList)
	source := "entitlement_packs"
	detail := map[string]any{"packs": packs}

	hasBalanceSummary := resp.TotalBalance != nil || len(resp.BalanceSummary) > 0
	if hasBalanceSummary {
		var totalBal float64
		if resp.TotalBalance != nil {
			if v, berr := resp.TotalBalance.Float64(); berr == nil {
				totalBal = v
			}
		} else {
			for _, b := range resp.BalanceSummary {
				if v, berr := b.TotalBalance.Float64(); berr == nil {
					totalBal += v
				}
			}
		}
		for _, b := range resp.BalanceSummary {
			if v, berr := b.TotalBalance.Float64(); berr == nil {
				switch b.Source {
				case 1:
					detail["trae_balance"] = v
				case 2:
					detail["doubao_balance"] = v
				}
			}
		}
		remain = int64(totalBal)
		if limit < remain+used {
			limit = remain + used
		}
		detail["is_credits_billing"] = resp.IsCreditsBilling
		source = "balance_summary"
	} else if total, terr := resp.UsageSummary.TotalAmount.Float64(); terr == nil && total > 0 {
		consumed, _ := resp.UsageSummary.ConsumedAmount.Float64()
		limit = int64(total)
		used = int64(consumed)
		remain = limit - used
		source = "usage_summary"
	}

	free, checkedIn := int64(0), (*bool)(nil)
	if limit == 0 && !hasBalanceSummary {
		// 无任何额度（老版免费号，权益包仅功能开关）：回落签到池
		free, checkedIn = p.freeCredits(ctx, a)
		if free == 0 {
			if ide, _, ok := p.LastIdeCredits(a.UID); ok && ide > 0 {
				free = int64(ide)
			}
		}
		remain += free
		limit += free
		source = "checkin_pool"
	}
	detail["free_credits"] = free
	detail["source"] = source
	if checkedIn != nil {
		detail["checked_in"] = *checkedIn
	}
	return &model.QuotaInfo{
		Provider:   p.ID(),
		UID:        a.UID,
		Used:       float64(used),
		Limit:      float64(limit),
		Remaining:  float64(remain),
		IdeCredits: float64(remain),
		Unit:       "ide_credits",
		Healthy:    remain > 0,
		Detail:     detail,
	}, nil
}

// freeCredits 仅用于额度查询的兜底，不吞掉签到流程本身的错误。
func (p *Provider) freeCredits(ctx context.Context, a *model.Account) (int64, *bool) {
	status, err := p.checkinStatus(ctx, a)
	if err != nil {
		return 0, nil
	}
	checked := status.signed()
	return max(0, status.Credits), &checked
}

// ReportIdeCredits 对话流 notify_usage 实时上报（SOLO 通道真实余额）。
func (p *Provider) ReportIdeCredits(uid string, ideCredits, workCredits float64) {
	ideReportMu.Lock()
	ideReport[uid] = ideReportEntry{ts: time.Now().Unix(), ide: ideCredits, work: workCredits}
	ideReportMu.Unlock()
}

var (
	ideReportMu sync.Mutex
	ideReport   = map[string]ideReportEntry{}
)

type ideReportEntry struct {
	ts   int64
	ide  float64
	work float64
}

// LastIdeCredits 最近一次对话流上报。
func (p *Provider) LastIdeCredits(uid string) (ide, work float64, ok bool) {
	ideReportMu.Lock()
	defer ideReportMu.Unlock()
	e, exists := ideReport[uid]
	return e.ide, e.work, exists && time.Now().Unix()-e.ts < 86400
}

// ── 模型列表（双 scene 合并） ────────────────────────────

// Models 拉取 chat_v3（主）+ solo_work_lite（回退）两个 scene 的模型表并合并。
func (p *Provider) Models(ctx context.Context, a *model.Account) ([]model.ModelInfo, error) {
	seen := map[string]bool{}
	var out []model.ModelInfo
	scenes := map[string]string{}
	for _, scene := range []string{primaryScene, fallbackScene} {
		list, err := p.fetchScene(ctx, a, scene)
		if err != nil {
			continue
		}
		for _, m := range list {
			if m.ID == "" || seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			out = append(out, m)
			scenes[m.ID] = scene
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("模型表为空（两个 scene 均失败）")
	}
	p.catalogMu.Lock()
	if p.catalog == nil {
		p.catalog = map[string]string{}
	}
	for k, v := range scenes {
		p.catalog[k] = v
	}
	p.catalogMu.Unlock()
	return out, nil
}

func (p *Provider) fetchScene(ctx context.Context, a *model.Account, scene string) ([]model.ModelInfo, error) {
	body, _ := json.Marshal(map[string]any{
		"function":            scene,
		"config_names":        nil,
		"need_prompt":         false,
		"current_config_info": nil,
		"poly_prompt":         true,
		"mode_type":           nil,
		"agent_type":          nil,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, agentHost+epModels, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	p.soloHeaders(req, a, false)
	data, err := p.doJSON(req)
	if err != nil {
		return nil, err
	}
	var resp struct {
		ConfigInfoList []struct {
			ConfigName    string `json:"config_name"`
			DisplayConfig struct {
				DisplayName string `json:"display_name"`
			} `json:"display_config"`
			DisplayContactConfig json.RawMessage `json:"display_contact_config"`
		} `json:"config_info_list"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("模型表解析失败: %w", err)
	}
	var out []model.ModelInfo
	for _, cfg := range resp.ConfigInfoList {
		if cfg.ConfigName == "" {
			continue
		}
		out = append(out, model.ModelInfo{
			ID: cfg.ConfigName, Name: cfg.DisplayConfig.DisplayName,
			Provider: p.ID(), Credits: traeCredits(cfg.DisplayContactConfig),
		})
	}
	return out, nil
}

// traeCredits 从 display_contact_config（可能是二次 JSON 编码的字符串）提取
// consumption_rate.data.rate，渲染为控制台同款 "x0.78"。enable=false/缺失返回空。
func traeCredits(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	payload := raw
	var encoded string
	if json.Unmarshal(raw, &encoded) == nil && strings.TrimSpace(encoded) != "" {
		payload = json.RawMessage(encoded)
	}
	var contact struct {
		ConsumptionRate struct {
			Enable bool `json:"enable"`
			Data   struct {
				Rate float64 `json:"rate"`
			} `json:"data"`
		} `json:"consumption_rate"`
	}
	if json.Unmarshal(payload, &contact) != nil || !contact.ConsumptionRate.Enable {
		return ""
	}
	r := contact.ConsumptionRate.Data.Rate
	if r <= 0 {
		return ""
	}
	return "x" + strconv.FormatFloat(r, 'f', -1, 64)
}

// sceneFor 模型 → scene（目录缓存，缺省 chat_v3）。
func (p *Provider) sceneFor(modelName string) string {
	p.catalogMu.Lock()
	defer p.catalogMu.Unlock()
	if p.catalog == nil {
		p.catalog = map[string]string{}
	}
	if s, ok := p.catalog[modelName]; ok && s != "" {
		return s
	}
	return primaryScene
}

// ── 对话转发（OpenAI → SOLO，SSE 双向转换） ───────────────

// prepareBody OpenAI → SOLO 请求体改写（function 用 scene）。
func prepareBody(src []byte, modelName, scene string) []byte {
	if len(src) == 0 {
		return src
	}
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return src
	}
	obj["stream"] = true
	obj["function"] = scene
	obj["config_name"] = modelName
	obj["model"] = modelName
	// Trae 上游 FunctionDefinition.parameters 只接受字符串，OpenAI 协议是对象
	provider.NormalizeToolParamsString(obj)
	if msgs, ok := obj["messages"].([]any); ok {
		for _, mi := range msgs {
			m, ok := mi.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			if c, ok := m["content"].(string); ok {
				m["content"] = []any{map[string]any{"type": "text", "text": c}}
			}
			if role == "assistant" {
				if tcs, ok := m["tool_calls"].([]any); ok {
					for _, tci := range tcs {
						tc, ok := tci.(map[string]any)
						if !ok {
							continue
						}
						if fn, ok := tc["function"].(map[string]any); ok {
							tc["function_call"] = fn
							delete(tc, "function")
						}
					}
				}
			}
		}
	}
	if tc, ok := obj["tool_choice"].(string); ok && tc == "none" {
		delete(obj, "tools")
		delete(obj, "tool_choice")
	}
	markCachePrefix(obj)
	out, err := json.Marshal(obj)
	if err != nil {
		return src
	}
	return out
}

// ChatStream 转发对话：恒流式出站，按客户端要求输出 SSE 或聚合 JSON。
func (p *Provider) ChatStream(ctx context.Context, a *model.Account, modelName string, body []byte) (*provider.ChatResult, error) {
	wantStream := false
	var probe struct {
		Stream bool `json:"stream"`
	}
	if json.Unmarshal(body, &probe) == nil {
		wantStream = probe.Stream
	}
	prepared := prepareBody(body, modelName, p.sceneFor(modelName))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, agentHost+epChat, bytes.NewReader(prepared))
	if err != nil {
		return nil, err
	}
	p.soloHeaders(req, a, true)
	resp, err := p.streamHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		return &provider.ChatResult{Status: resp.StatusCode, RespBody: raw, Err: classify(resp.StatusCode, raw)}, nil
	}
	if wantStream {
		var src io.ReadCloser = resp.Body
		if df := os.Getenv("TRAE_DEBUG"); df != "" {
			if f, err := os.OpenFile(df, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
				src = struct {
					io.Reader
					io.Closer
				}{io.TeeReader(resp.Body, f), resp.Body}
			}
		}
		return &provider.ChatResult{
			Body:        newSoloToOpenAIStream(src, a.UID, p, modelName),
			ContentType: "text/event-stream",
		}, nil
	}
	agg, err := aggregateSolo(resp.Body, a.UID, p, modelName)
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	return &provider.ChatResult{
		Body:        io.NopCloser(bytes.NewReader(agg)),
		ContentType: "application/json",
	}, nil
}

// classify 错误分类（HTTP 状态 + body 业务码）。
func classify(status int, raw []byte) *provider.Error {
	// trae 也转发智谱模型，同样会撞上 11128 风控闸门：先判，避免落入 ErrClient。
	if provider.IsRiskGate(0, string(raw)) {
		return provider.RiskGateError(status)
	}
	msg := truncate(string(raw), 200)
	kind := provider.ErrClient
	switch {
	case status == http.StatusTooManyRequests:
		kind = provider.ErrRate
	case status == http.StatusUnauthorized:
		kind = provider.ErrAuth
	case status >= 500:
		kind = provider.ErrUpstream
	}
	for _, c := range []struct {
		code int64
		kind provider.ErrKind
		text string
	}{
		{1001, provider.ErrAuth, "认证失败"},
		{1005, provider.ErrQuota, "plan 权益不足"},
		{4008, provider.ErrQuota, "配额超限"},
		{4011, provider.ErrRate, "请求频率超限"},
	} {
		if strings.Contains(msg, strconv.FormatInt(c.code, 10)) {
			return &provider.Error{Kind: c.kind, Status: status, Code: strconv.FormatInt(c.code, 10), Msg: c.text + ": " + msg}
		}
	}
	return &provider.Error{Kind: kind, Status: status, Msg: msg}
}

// ── 工具 ─────────────────────────────────────────────────

func (p *Provider) doJSON(req *http.Request) (json.RawMessage, error) {
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, classify(resp.StatusCode, raw)
	}
	return raw, nil
}

func pick(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
