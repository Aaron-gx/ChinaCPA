// qrlogin.go 豆包扫码登录（对齐豆包客户端 WebInterfaceSdk v5.1.4 + SecureSDK TicketGuard v2）：
//
//	GET /chat/（跟随重定向至落地页）              收基础 Cookie（ttwid 等）+ 预置 s_v_web_id 与 TicketGuard Cookie
//	GET /passport/safe/csrf_token/?aid=497858    → passport_csrf_token
//	GET /passport/web/get_qrcode/?...            → data.token + data.qrcode（base64 PNG，有效期约 65s）
//	GET /passport/web/check_qrconnect/?...       （带 x-tt-passport-csrf-token + bd-ticket-guard-* 头）
//	                                             → data.status: new → scanned → confirmed（未扫 65s 过期自动无缝续期）
//	confirmed 后收集 check_qrconnect 直出的 Set-Cookie 及 redirect_url 跳转链 Cookie → 校验并拉取昵称/UID
package doubao

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"chinacpa/internal/model"
)

// 扫码会话状态机。
const (
	qrInit      = "waiting_scan" // 初始（含 new）
	qrScanned   = "scanned"      // 已扫码待确认
	qrConfirmed = "confirmed"    // 已确认（账号已就绪）
	qrExpired   = "expired"      // 二维码过期
	qrError     = "error"        // 流程错误
)

const (
	qrSessionMaxTTL     = 5 * time.Minute // 完整扫码会话窗口（覆盖多次 65s 自动续期）
	qrMaxAutoRefreshes  = 4               // 对齐客户端 rid=97 _.current < 5：最多自动续期 4 次
	passportJSSDKVer    = "5.1.4"
	passportJSSDKType   = "lite"
)

// qrSession 一次扫码登录会话（状态由 PollLogin 驱动，多路轮询共享节流）。
type qrSession struct {
	mu           sync.Mutex
	id           string
	token        string
	csrf         string
	tgPubKey     string // base64(65B uncompressed ECDSA P-256 public key)
	cookies      map[string]string
	qrPNG        []byte
	qrRemote     string // 上游直接给二维码 URL 时的兜底
	qrVer        int    // 二维码图像代数（首次为 1，65s 自动续期时递增）
	refreshCount int    // 未扫过期自动续期次数
	everScanned  bool   // 一旦扫过码不再自动换码（对齐客户端 !b.current）
	state        string
	errMsg       string
	account      *model.Account
	cdp          *cdpBrowserSession // 本机真实浏览器 CDP 扫码会话（线上默认启用，彻底规避 2046 风控）
	createdAt    time.Time
	lastCheck    time.Time
}

// initTicketGuard 生成会话级 ECDSA P-256 密钥对并写入 bd_ticket_guard_client_data Cookie。
// 豆包 Passport 将 /passport/web/check_qrconnect/ 列入 SecureSDK providerPathList（signVersion=2）。
func initTicketGuard(sess *qrSession) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return
	}
	raw65 := elliptic.Marshal(elliptic.P256(), priv.PublicKey.X, priv.PublicKey.Y)
	b64Pub := base64.StdEncoding.EncodeToString(raw65)
	sess.tgPubKey = b64Pub
	clientData, err := json.Marshal(map[string]any{
		"bd-ticket-guard-version":           2,
		"bd-ticket-guard-iteration-version": 1,
		"bd-ticket-guard-ree-public-key":    b64Pub,
		"bd-ticket-guard-web-version":       2,
	})
	if err == nil {
		sess.cookies["bd_ticket_guard_client_web_domain"] = "2"
		sess.cookies["bd_ticket_guard_client_data"] = base64.StdEncoding.EncodeToString(clientData)
	}
}

// passportWebSDKQuery 构造豆包 WebInterfaceSdk v5.1.4 标准查询参数（见 biz.pak rid=8726 yz 拦截器）。
func passportWebSDKQuery(nextOrigin, token string) string {
	q := url.Values{}
	q.Set("next", nextOrigin)
	q.Set("aid", dbAid)
	q.Set("account_sdk_source", "web")
	q.Set("passport_jssdk_version", passportJSSDKVer)
	q.Set("passport_jssdk_type", passportJSSDKType)
	q.Set("is_from_ttaccountsdk", "1")
	q.Set("language", "zh")
	q.Set("account_app_language", "zh-CN")
	q.Set("device_platform", "web")
	if token != "" {
		q.Set("token", token)
	}
	return q.Encode()
}

// qrGet 带会话 Cookie 的 GET（不自动跟随重定向，返回状态码/响应体/Location）。
func (p *Provider) qrGet(ctx context.Context, u string, sess *qrSession, withCSRF, withTicketGuard bool) (int, []byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, "", err
	}
	origin := p.origin()
	req.Header.Set("User-Agent", dbUserAgent)
	req.Header.Set("Accept", "application/json, text/javascript, text/plain, */*")
	req.Header.Set("Referer", origin+"/chat/login")
	req.Header.Set("Origin", origin)
	if ck := serializeCookies(sess.cookies); ck != "" {
		req.Header.Set("Cookie", ck)
	}
	csrf := pick(sess.cookies["passport_csrf_token"], sess.cookies["passport_csrf_token_default"], sess.csrf)
	if csrf != "" {
		sess.csrf = csrf
		if withCSRF {
			req.Header.Set("x-tt-passport-csrf-token", csrf)
		}
	}
	if withTicketGuard && sess.tgPubKey != "" {
		req.Header.Set("bd-ticket-guard-ree-public-key", sess.tgPubKey)
		req.Header.Set("bd-ticket-guard-version", "2")
		req.Header.Set("bd-ticket-guard-iteration-version", "1")
		req.Header.Set("bd-ticket-guard-web-version", "2")
		req.Header.Set("bd-ticket-guard-web-sign-type", "0")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	qrAbsorbCookies(resp, sess)
	if latestCSRF := pick(sess.cookies["passport_csrf_token"], sess.cookies["passport_csrf_token_default"]); latestCSRF != "" {
		sess.csrf = latestCSRF
	}
	return resp.StatusCode, body, resp.Header.Get("Location"), nil
}

var protectedAuthCookies = map[string]bool{
	"sessionid":    true,
	"sessionid_ss": true,
	"sid_tt":       true,
	"sid_guard":    true,
	"uid_tt":       true,
	"uid_tt_ss":    true,
	"odin_tt":      true,
}

// qrAbsorbCookies 合并 Set-Cookie 到会话。
// 注意：字节 Passport 在下发 .doubao.com 域 sessionid 时，有时会在同一响应或重定向跳里附带一条
// 空值/deleted 的 host-only Set-Cookie 清理旧同名项，绝不能让空值把已拿到的核心登录态删掉。
func qrAbsorbCookies(resp *http.Response, sess *qrSession) {
	for _, c := range resp.Header.Values("Set-Cookie") {
		kv := strings.SplitN(strings.SplitN(c, ";", 2)[0], "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.TrimSpace(kv[0])
		v := strings.TrimSpace(kv[1])
		if v == "" || strings.EqualFold(v, "deleted") {
			if protectedAuthCookies[k] && sess.cookies[k] != "" {
				continue
			}
			delete(sess.cookies, k)
			continue
		}
		sess.cookies[k] = v
	}
}

func serializeCookies(m map[string]string) string {
	var parts []string
	for k, v := range m {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, "; ")
}

// resolveLocation 相对 Location → 绝对 URL。
func resolveLocation(base, loc string) string {
	if loc == "" {
		return ""
	}
	if strings.HasPrefix(loc, "http://") || strings.HasPrefix(loc, "https://") {
		return loc
	}
	b, err := url.Parse(base)
	if err != nil {
		return loc
	}
	r, err := url.Parse(loc)
	if err != nil {
		return loc
	}
	return b.ResolveReference(r).String()
}

// ── 设备标识生成（对齐上游风控 SDK 形态）─────────────────

const fpCharset = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

// genVerifyFP s_v_web_id：verify_ + 8-4-4-4-12 位随机字母数字。
func genVerifyFP() string {
	part := func(n int) string {
		out := make([]byte, n)
		for i := range out {
			v, _ := rand.Int(rand.Reader, big.NewInt(int64(len(fpCharset))))
			out[i] = fpCharset[v.Int64()]
		}
		return string(out)
	}
	return "verify_" + part(8) + "-" + part(4) + "-" + part(4) + "-" + part(4) + "-" + part(12)
}

// genDeviceID device_id：16 位数字、首位 7。
func genDeviceID() string { return "7" + randomDigits(15) }

// genWebID web_id / tea_uuid：19 位数字、前缀 76。
func genWebID() string { return "76" + randomDigits(17) }

// ── StartLogin / PollLogin ───────────────────────────────

// fetchNewQRCode 拉取（或刷新）豆包登录二维码，写入 sess.token / sess.qrPNG / sess.qrVer。
func (p *Provider) fetchNewQRCode(ctx context.Context, sess *qrSession) error {
	origin := p.origin()
	qrURL := origin + "/passport/web/get_qrcode/?" + passportWebSDKQuery(origin, "")
	status, body, _, err := p.qrGet(ctx, qrURL, sess, true, false)
	if err != nil {
		return fmt.Errorf("获取二维码失败: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("获取二维码失败 HTTP %d: %s", status, truncateRunes(string(body), 160))
	}
	var qrResp struct {
		Data struct {
			ErrorCode int    `json:"error_code"`
			Message   string `json:"message"`
			Desc      string `json:"description"`
			Token     string `json:"token"`
			QRCode    string `json:"qrcode"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &qrResp); err != nil {
		return fmt.Errorf("二维码响应解析失败: %v", err)
	}
	if qrResp.Data.Token == "" || qrResp.Data.ErrorCode != 0 {
		return fmt.Errorf("获取二维码失败: %s", pick(qrResp.Data.Desc, qrResp.Data.Message, "上游未返回 token"))
	}
	png, remote, derr := decodeQRField(qrResp.Data.QRCode)
	if derr != nil {
		return derr
	}
	sess.token = qrResp.Data.Token
	sess.qrPNG, sess.qrRemote = png, remote
	sess.qrVer++
	return nil
}

// StartLogin 发起扫码登录：线上环境优先拉起本机 Chrome/Edge 独立临时窗口（CDP 模式，
// 100% 真实浏览器环境无 2046 拦截，同时实时截取二维码回显到面板并自动回收窗口）；
// 无图形浏览器环境或本地测试桩则回落纯 HTTP Passport 模式。
func (p *Provider) StartLogin(ctx context.Context, callbackBase string) (*model.LoginSession, error) {
	sess := &qrSession{
		id:        newUUID(),
		cookies:   map[string]string{"s_v_web_id": genVerifyFP()},
		state:     qrInit,
		createdAt: time.Now(),
	}

	if p.origin() == dbOrigin {
		if client := findDoubaoClient(); client.BinPath != "" {
			if err := p.startCDPLogin(ctx, client, sess); err == nil {
				p.registerQRSession(sess)
				bs := sess.cdp
				time.AfterFunc(qrSessionMaxTTL+5*time.Second, func() {
					if bs != nil && sess.account == nil {
						bs.close()
					}
				})
				log.Printf("DOUBAO CDP [%s]: 已静默就绪桌面端扫码会话 (kind=%s aid=%s bin=%s qrVer=%d)",
					shortQRID(sess.id), client.Kind, client.ClientAid, client.BinPath, sess.qrVer)
				page := strings.TrimSuffix(callbackBase, "/") + "/doubao/qrlogin?sid=" + url.QueryEscape(sess.id)
				return &model.LoginSession{Provider: p.ID(), ID: sess.id, URL: page}, nil
			} else {
				log.Printf("DOUBAO CDP: 桌面端无头模式启动失败 (%v)，回退 HTTP 模式", err)
			}
		}
	}

	initTicketGuard(sess)

	origin := p.origin()
	// ① 访问 /chat/ 并跟随跳转链（GET / 会 302 到 /chat/ 且首跳无 ttwid）
	u := origin + "/chat/"
	for i := 0; i < 4; i++ {
		st, _, loc, err := p.qrGet(ctx, u, sess, false, false)
		if err != nil {
			if i == 0 {
				return nil, fmt.Errorf("访问豆包首页失败: %w", err)
			}
			break
		}
		if st < 300 || st > 399 || loc == "" {
			break
		}
		u = resolveLocation(u, loc)
	}

	// ② passport_csrf_token（Cookie 优先，缺则请求签发接口）
	csrf := pick(sess.cookies["passport_csrf_token"], sess.cookies["passport_csrf_token_default"])
	if csrf == "" {
		status, body, _, err := p.qrGet(ctx, origin+"/passport/safe/csrf_token/?aid="+dbAid, sess, false, false)
		if err == nil && status == http.StatusOK {
			var data struct {
				Data struct {
					Token string `json:"passport_csrf_token"`
				} `json:"data"`
			}
			if json.Unmarshal(body, &data) == nil {
				csrf = data.Data.Token
			}
		}
		csrf = pick(csrf, sess.cookies["passport_csrf_token"], sess.cookies["passport_csrf_token_default"])
	}
	if csrf == "" {
		return nil, fmt.Errorf("获取 passport_csrf_token 失败（上游风控？稍后重试）")
	}
	sess.csrf = csrf

	// ③ 拉取初始二维码
	if err := p.fetchNewQRCode(ctx, sess); err != nil {
		return nil, err
	}

	p.registerQRSession(sess)
	log.Printf("DOUBAO QR [%s]: 会话已创建 (qrVer=%d)", shortQRID(sess.id), sess.qrVer)
	page := strings.TrimSuffix(callbackBase, "/") + "/doubao/qrlogin?sid=" + url.QueryEscape(sess.id)
	return &model.LoginSession{Provider: p.ID(), ID: sess.id, URL: page}, nil
}

func (p *Provider) registerQRSession(sess *qrSession) {
	p.qrMu.Lock()
	var stale []*cdpBrowserSession
	cutoff := time.Now().Add(-30 * time.Minute)
	for id, old := range p.qrSessions {
		if old.cdp != nil && old.account == nil {
			stale = append(stale, old.cdp)
		}
		if old.createdAt.Before(cutoff) {
			delete(p.qrSessions, id)
		}
	}
	p.qrSessions[sess.id] = sess
	p.qrMu.Unlock()
	for _, b := range stale {
		go b.close()
	}
}

func shortQRID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// decodeQRField 二维码字段三形态：data: URI / http URL / 裸 base64 PNG。
func decodeQRField(field string) ([]byte, string, error) {
	field = strings.TrimSpace(field)
	if field == "" {
		return nil, "", fmt.Errorf("上游未返回二维码")
	}
	if strings.HasPrefix(field, "data:") {
		if i := strings.Index(field, ","); i > 0 {
			field = field[i+1:]
		}
	}
	if strings.HasPrefix(field, "http://") || strings.HasPrefix(field, "https://") {
		return nil, field, nil
	}
	png, err := base64.StdEncoding.DecodeString(field)
	if err != nil {
		return nil, "", fmt.Errorf("二维码 base64 解码失败: %v", err)
	}
	return png, "", nil
}

// PollLogin 驱动扫码状态机（面板与后台守护协程共享会话锁与 1.2s 节流）。
func (p *Provider) PollLogin(ctx context.Context, s *model.LoginSession) (*model.PollResult, error) {
	p.qrMu.Lock()
	sess := p.qrSessions[s.ID]
	p.qrMu.Unlock()
	if sess == nil {
		return &model.PollResult{Status: model.LoginFailed, Message: "登录会话不存在或已过期，请重新发起"}, nil
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.account != nil {
		return &model.PollResult{Status: model.LoginDone, Account: sess.account, QRVersion: sess.qrVer}, nil
	}
	if sess.state == qrExpired {
		return &model.PollResult{Status: model.LoginFailed, Message: "二维码已过期，请重新发起登录", QRVersion: sess.qrVer}, nil
	}
	if sess.state == qrError {
		return &model.PollResult{Status: model.LoginFailed, Message: sess.errMsg, QRVersion: sess.qrVer}, nil
	}
	if time.Since(sess.createdAt) > qrSessionMaxTTL {
		if sess.cdp != nil {
			sess.cdp.close()
		}
		sess.state = qrExpired
		return &model.PollResult{Status: model.LoginFailed, Message: "二维码已过期，请重新发起登录", QRVersion: sess.qrVer}, nil
	}
	if time.Since(sess.lastCheck) < 1200*time.Millisecond {
		return qrPending(sess.state, sess.qrVer), nil
	}
	sess.lastCheck = time.Now()

	if sess.cdp != nil {
		return p.pollCDPLogin(ctx, sess)
	}

	origin := p.origin()
	checkURL := origin + "/passport/web/check_qrconnect/?" + passportWebSDKQuery(origin, sess.token)
	status, body, _, err := p.qrGet(ctx, checkURL, sess, true, true)
	if err != nil {
		return &model.PollResult{Status: model.LoginPending, Message: "检查登录状态失败，重试中", QRVersion: sess.qrVer}, nil
	}
	if status != http.StatusOK {
		return &model.PollResult{Status: model.LoginPending,
			Message: fmt.Sprintf("检查登录状态 HTTP %d，重试中", status), QRVersion: sess.qrVer}, nil
	}
	var check struct {
		Message string `json:"message"`
		Data    struct {
			Status      string `json:"status"`
			RedirectURL string `json:"redirect_url"`
			Description string `json:"description"`
			Message     string `json:"message"`
			ErrorCode   int    `json:"error_code"`
			Token       string `json:"token"`
			QRCode      string `json:"qrcode"`
			ScreenName  string `json:"screen_name"`
			UserIDStr   string `json:"user_id_str"`
			UserData    struct {
				ScreenName string `json:"screen_name"`
				UserIDStr  string `json:"user_id_str"`
			} `json:"user_data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &check); err != nil {
		return &model.PollResult{Status: model.LoginPending, Message: "状态响应解析失败，重试中", QRVersion: sess.qrVer}, nil
	}

	// 关键修复：当 check_qrconnect 返回非 0 error_code（如 2046 二次安全验证、1105 参数/CSRF 校验失败等）时，
	// 上游 data.status 为空串 ""；绝不能把空 status 误判成 "new" 导致前端一直卡在「请使用豆包 App 扫码」！
	if check.Data.Status == "" && (check.Data.ErrorCode != 0 || strings.EqualFold(check.Message, "error")) {
		desc := pick(check.Data.Description, check.Data.Message, "未知鉴权异常")
		log.Printf("DOUBAO QR [%s]: 上游返回错误 code=%d desc=%q", shortQRID(sess.id), check.Data.ErrorCode, desc)
		msg := fmt.Sprintf("豆包扫码校验失败(%d): %s", check.Data.ErrorCode, desc)
		if check.Data.ErrorCode == 2046 {
			msg = "豆包上游风控限制了非浏览器直连扫码(2046)；请点下方按钮打开 www.doubao.com 网页端，右键任意请求「复制为 cURL / PowerShell」粘贴到下方一键导入"
		}
		sess.state, sess.errMsg = qrError, msg
		return &model.PollResult{Status: model.LoginFailed, Message: msg, QRVersion: sess.qrVer}, nil
	}

	switch check.Data.Status {
	case "confirmed":
		log.Printf("DOUBAO QR [%s]: 手机已确认，正在交换会话 Cookie…", shortQRID(sess.id))
		uidHint := pick(check.Data.UserIDStr, check.Data.UserData.UserIDStr)
		nickHint := pick(check.Data.ScreenName, check.Data.UserData.ScreenName)
		a, aerr := p.qrFinish(ctx, sess, check.Data.RedirectURL, uidHint, nickHint)
		if aerr != nil {
			log.Printf("DOUBAO QR [%s]: 登录收尾失败: %v", shortQRID(sess.id), aerr)
			sess.state, sess.errMsg = qrError, aerr.Error()
			return &model.PollResult{Status: model.LoginFailed, Message: aerr.Error(), QRVersion: sess.qrVer}, nil
		}
		sess.state = qrConfirmed
		sess.account = a
		log.Printf("DOUBAO QR [%s]: 登录成功 uid=%s nick=%s", shortQRID(sess.id), a.UID, a.Nickname)
		return &model.PollResult{Status: model.LoginDone, Account: a, QRVersion: sess.qrVer}, nil

	case "scanned":
		if !sess.everScanned {
			log.Printf("DOUBAO QR [%s]: 已扫码，等待手机端点击确认", shortQRID(sess.id))
		}
		sess.everScanned = true
		sess.state = qrScanned
		return &model.PollResult{Status: model.LoginPending, Message: "已扫码，请在手机上点击确认登录", QRVersion: sess.qrVer}, nil

	case "refused", "cancel", "cancelled":
		msg := "已在手机端取消授权，请重新发起扫码"
		sess.state, sess.errMsg = qrError, msg
		return &model.PollResult{Status: model.LoginFailed, Message: msg, QRVersion: sess.qrVer}, nil

	case "expired":
		// 豆包单张二维码上游 TTL 仅约 65s；在用户尚未扫过码且未超续期上限时，自动无缝换新码（对齐客户端 rid=97）
		if !sess.everScanned && sess.refreshCount < qrMaxAutoRefreshes && time.Since(sess.createdAt) < qrSessionMaxTTL-20*time.Second {
			sess.refreshCount++
			refreshed := false
			if check.Data.Token != "" && check.Data.QRCode != "" {
				if png, remote, derr := decodeQRField(check.Data.QRCode); derr == nil {
					sess.token = check.Data.Token
					sess.qrPNG, sess.qrRemote = png, remote
					sess.qrVer++
					refreshed = true
				}
			}
			if !refreshed {
				if rerr := p.fetchNewQRCode(ctx, sess); rerr == nil {
					refreshed = true
				}
			}
			if refreshed {
				sess.state = qrInit
				log.Printf("DOUBAO QR [%s]: 二维码 65s 到期，已自动无缝刷新 (qrVer=%d)", shortQRID(sess.id), sess.qrVer)
				return &model.PollResult{
					Status:    model.LoginPending,
					Message:   "二维码已自动刷新，请使用豆包 App 扫码（对话 → ＋ → 扫一扫）",
					QRVersion: sess.qrVer,
				}, nil
			}
		}
		sess.state = qrExpired
		return &model.PollResult{Status: model.LoginFailed, Message: "二维码已过期，请重新发起登录", QRVersion: sess.qrVer}, nil

	case "new", "":
		sess.state = qrInit
		return &model.PollResult{
			Status:    model.LoginPending,
			Message:   "请使用豆包 App 扫码（对话 → ＋ → 扫一扫）",
			QRVersion: sess.qrVer,
		}, nil

	default:
		return &model.PollResult{Status: model.LoginPending, Message: "状态: " + check.Data.Status, QRVersion: sess.qrVer}, nil
	}
}

// qrPending 按状态生成 pending 结果。
func qrPending(state string, qrVer int) *model.PollResult {
	if state == qrScanned {
		return &model.PollResult{Status: model.LoginPending, Message: "已扫码，请在手机上点击确认登录", QRVersion: qrVer}
	}
	return &model.PollResult{Status: model.LoginPending, Message: "请使用豆包 App 扫码（对话 → ＋ → 扫一扫）", QRVersion: qrVer}
}

// qrFinish 确认后收尾：吸收 check_qrconnect 直出的 Set-Cookie + 跟随 redirect_url 重定向链 → 校验登录态。
func (p *Provider) qrFinish(ctx context.Context, sess *qrSession, redirectURL, uidHint, nickHint string) (*model.Account, error) {
	if redirectURL != "" {
		u := redirectURL
		for i := 0; i < 12; i++ {
			status, _, loc, err := p.qrGet(ctx, u, sess, false, false)
			if err != nil || status < 300 || status > 399 || loc == "" {
				break
			}
			u = resolveLocation(u, loc)
		}
	}
	if sess.cookies["sessionid"] == "" && sess.cookies["sessionid_ss"] == "" && sess.cookies["sid_guard"] == "" && sess.cookies["sid_tt"] == "" {
		var names []string
		for k := range sess.cookies {
			names = append(names, k)
		}
		return nil, fmt.Errorf("登录链路未返回 sessionid（已获 Cookie 项: %s）", truncateRunes(strings.Join(names, ","), 160))
	}
	if sess.cookies["sessionid"] == "" && sess.cookies["sessionid_ss"] != "" {
		sess.cookies["sessionid"] = sess.cookies["sessionid_ss"]
	}
	if sess.cookies["s_v_web_id"] == "" {
		sess.cookies["s_v_web_id"] = genVerifyFP()
	}
	a := &model.Account{
		Provider:  p.ID(),
		Source:    "web",
		Nickname:  strings.TrimSpace(nickHint),
		WebCookie: serializeCookies(sess.cookies),
	}
	if strings.TrimSpace(uidHint) != "" && uidHint != "0" {
		a.UID = "doubao-" + strings.TrimSpace(uidHint)
	}
	ids := deviceIDs{DeviceID: genDeviceID(), WebID: genWebID()}
	if raw, err := json.Marshal(ids); err == nil {
		a.DoubaoSeed = string(raw)
	}
	vctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := p.validate(vctx, a); err != nil {
		return nil, err
	}
	if a.UID == "" {
		if uidCookie := pick(sess.cookies["uid_tt"], sess.cookies["uid_tt_ss"]); uidCookie != "" {
			a.UID = "doubao-" + hashCookie(uidCookie)
		} else {
			a.UID = "doubao-" + hashCookie(a.WebCookie)
		}
	}
	return a, nil
}

// hashCookie Cookie 串短哈希（UID 兜底）。
func hashCookie(cookie string) string {
	sum := sha256.Sum256([]byte("doubao:" + pick(cookieValue(cookie, "sessionid"), cookie)))
	return fmt.Sprintf("%x", sum[:4])
}

// ── 面板扫码页访问接口 ───────────────────────────────────

var placeholder1x1PNG, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=")

// QRLoginImage 会话二维码（PNG 字节或远程 URL），供面板扫码页/弹窗展示。
func (p *Provider) QRLoginImage(sid string) ([]byte, string, bool) {
	p.qrMu.Lock()
	sess := p.qrSessions[sid]
	p.qrMu.Unlock()
	if sess == nil {
		return nil, "", false
	}
	sess.mu.Lock()
	png, remote, hasCDP := sess.qrPNG, sess.qrRemote, sess.cdp != nil
	sess.mu.Unlock()
	if len(png) == 0 && remote == "" {
		if hasCDP {
			// 浏览器页面仍在首屏渲染二维码时先返回透明占位 PNG，防止 <img> 触发 onerror 销毁节点
			return placeholder1x1PNG, "", true
		}
		return nil, "", false
	}
	return png, remote, true
}

// QRLoginStatus 会话当前状态、错误信息与二维码代数（只读，不打上游）。
func (p *Provider) QRLoginStatus(sid string) (string, string) {
	state, msg, _ := p.QRLoginStatusVersion(sid)
	return state, msg
}

// QRLoginStatusVersion 会话当前状态、错误信息与二维码代数（只读，不打上游）。
func (p *Provider) QRLoginStatusVersion(sid string) (string, string, int) {
	p.qrMu.Lock()
	sess := p.qrSessions[sid]
	p.qrMu.Unlock()
	if sess == nil {
		return "unknown", "会话不存在或已过期", 0
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.account != nil {
		return qrConfirmed, "", sess.qrVer
	}
	return sess.state, sess.errMsg, sess.qrVer
}
