// cdp_checkin.go 豆包 / 豆包工作桌面端静默全自动签到引擎：
//
// 当纯 HTTP 签到请求触发客户端安全票据校验（710010702）时，自动在后台静默拉起本机豆包桌面内核
// （--no-startup-window + 屏外隐藏，零桌面弹窗，复用 data/doubao_profiles/<uid> 独立隔离目录），
// 挂载原生 bdticket.dll、LARK_SUITE_DPOP 与客户端内建 rT.tp (a_bogus) 服务及多视图按钮点击完成领取，
// 核验流水到账后立即回收后台进程并刷新持久化 Cookie。
package doubao

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"chinacpa/internal/model"
)

const domClickCheckinJS = `(function(){
  try {
    var btns = Array.from(document.querySelectorAll('button, [role="button"]'));
    for (var i = 0; i < btns.length; i++) {
      var t = (btns[i].innerText || btns[i].textContent || '').trim();
      if (t === '立即签到' || t === '签到领额度' || t === '立即领取') {
        var r = btns[i].getBoundingClientRect();
        if (r && r.width > 0 && r.height > 0) {
          btns[i].click();
          return 'clicked_button:' + t;
        }
      }
    }
    var all = Array.from(document.querySelectorAll('div, span, a'));
    for (var j = all.length - 1; j >= 0; j--) {
      var el = all[j];
      if (el.children && el.children.length > 1) continue;
      var tx = (el.innerText || el.textContent || '').trim();
      if (tx === '立即签到' || tx === '签到领额度') {
        var rect = el.getBoundingClientRect();
        if (rect && rect.width > 0 && rect.height > 0) {
          el.click();
          return 'clicked_leaf:' + tx;
        }
      }
    }
    var bodyTxt = (document.body && document.body.innerText) || '';
    if (bodyTxt.indexOf('今日已签') >= 0 || bodyTxt.indexOf('明日再来') >= 0 || bodyTxt.indexOf('今日已领') >= 0) {
      return 'already_signed';
    }
  } catch(e) {}
  return '';
})()`

func evalDOMClickCheckin(ctx context.Context, wsURL string) string {
	cctx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
	defer cancel()
	conn, err := dialCDP(cctx, wsURL)
	if err != nil {
		return ""
	}
	defer conn.close()
	_, _ = conn.call(cctx, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
	raw, err := conn.call(cctx, "Runtime.evaluate", map[string]any{
		"expression":    domClickCheckinJS,
		"returnByValue": true,
	})
	if err != nil {
		return ""
	}
	var out struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return ""
	}
	return strings.TrimSpace(out.Result.Value)
}

// evalDOMClickCheckinAllTargets 遍历客户端所有活跃视图（含 doubao-launcher 侧边栏宿主与 doubao-chat 主视图）查找并点击「立即签到」。
func evalDOMClickCheckinAllTargets(ctx context.Context, port int, primaryWS string) string {
	if primaryWS != "" {
		if act := evalDOMClickCheckin(ctx, primaryWS); act != "" {
			return act
		}
	}
	list, err := listCDPTargets(port)
	if err != nil {
		return ""
	}
	for _, t := range list {
		if t.Type != "page" || t.WebSocketDebuggerURL == "" || t.WebSocketDebuggerURL == primaryWS {
			continue
		}
		if strings.Contains(t.URL, "-background") || strings.Contains(t.URL, "login") || strings.Contains(t.URL, "cross-site-support") {
			continue
		}
		if act := evalDOMClickCheckin(ctx, t.WebSocketDebuggerURL); act != "" {
			return act
		}
	}
	return ""
}

func parseCookieMap(cookieHeader string) map[string]string {
	m := map[string]string{}
	for _, part := range strings.Split(cookieHeader, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 && strings.TrimSpace(kv[0]) != "" && strings.TrimSpace(kv[1]) != "" {
			m[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
		}
	}
	return m
}

func syncAccountCookiesToCDP(ctx context.Context, conn *cdpConn, cookieHeader, targetOrigin string) {
	ckMap := parseCookieMap(cookieHeader)
	if len(ckMap) == 0 {
		return
	}
	u, err := url.Parse(targetOrigin)
	domain := ".doubao.com"
	secure := true
	if err == nil && u.Hostname() != "" && !strings.HasSuffix(u.Hostname(), "doubao.com") {
		domain = u.Hostname()
		secure = u.Scheme == "https"
	}
	var list []map[string]any
	for k, v := range ckMap {
		item := map[string]any{
			"name":   k,
			"value":  v,
			"path":   "/",
			"secure": secure,
		}
		if domain == ".doubao.com" {
			item["domain"] = domain
		} else {
			item["url"] = targetOrigin
		}
		list = append(list, item)
	}
	_, _ = conn.call(ctx, "Network.setCookies", map[string]any{"cookies": list})
}

func triggerInPageCheckinFetch(ctx context.Context, wsURL, checkinURL, scene string) (checkedIn bool, credits int64, errCode string) {
	fctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	conn, err := dialCDP(fctx, wsURL)
	if err != nil {
		return false, 0, ""
	}
	defer conn.close()
	bodyObj := map[string]string{}
	if scene != "" {
		bodyObj["scene"] = scene
	}
	bodyBytes, _ := json.Marshal(bodyObj)
	expr := fmt.Sprintf(`(async function(){
		try {
			var wpReq = null;
			var chunkArr = self["chunk_@flow-web/desktop"];
			if (Array.isArray(chunkArr)) {
				try { chunkArr.push([[99991], {}, function(r){ wpReq = r; }]); } catch(e){}
			}
			if (wpReq) {
				try {
					var rT = wpReq('rT');
					if (rT && typeof rT.tp === 'function') {
						var resp = await rT.tp({
							url: '/alice/ug/campaign/landing/checkin',
							method: 'POST',
							params: {region: 'CN', sys_region: 'CN'},
							data: %s
						});
						return JSON.stringify(resp);
					}
				} catch (tpErr) {
					var msg = String(tpErr || '');
					var m = msg.match(/code=(\d+)/);
					if (m) {
						return JSON.stringify({code: Number(m[1]), msg: msg});
					}
				}
			}
			var r = await fetch(%q, {
				method: 'POST',
				credentials: 'include',
				headers: {'content-type': 'application/json', 'agw-js-conv': 'str'},
				body: %q
			});
			return await r.text();
		} catch (e) {
			return JSON.stringify({error: String(e)});
		}
	})()`, string(bodyBytes), checkinURL, string(bodyBytes))
	raw, err := conn.call(fctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"awaitPromise":  true,
		"returnByValue": true,
	})
	if err != nil {
		return false, 0, ""
	}
	var out struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &out) != nil || strings.TrimSpace(out.Result.Value) == "" {
		return false, 0, ""
	}
	res, _, perr := parseCampaignResult([]byte(out.Result.Value))
	if perr != nil {
		var probe struct {
			Code json.Number `json:"code"`
		}
		if json.Unmarshal([]byte(out.Result.Value), &probe) == nil {
			errCode = probe.Code.String()
		}
		return false, 0, errCode
	}
	return res.checkedIn, res.credits, ""
}

// claimCheckinViaCDP 通过静默无头桌面客户端完成每日自动签到，并同步刷新持久化 Cookie 与设备标识。
func (p *Provider) claimCheckinViaCDP(ctx context.Context, a *model.Account, usedQ url.Values, scene string, defaultCredits int64) (bool, int64, error) {
	mu := p.lockCDP(pick(a.UID, "default"))
	mu.Lock()
	defer mu.Unlock()

	ids := p.seedOf(a)
	var (
		bs        *cdpBrowserSession
		port      int
		targetURL string
	)

	if p.cdpTestPort > 0 {
		port = p.cdpTestPort
		targetURL = p.origin() + "/pc/agent-explore"
	} else {
		client := findDoubaoClient()
		if client.BinPath == "" {
			return false, 0, fmt.Errorf("未找到可用的豆包桌面客户端或 Chromium 内核")
		}
		profileDir := strings.TrimSpace(ids.ProfileDir)
		if profileDir == "" {
			profileDir = filepath.Join(p.profilesRoot(), sanitizeProfileName(pick(a.UID, "default")))
		}
		if absDir, aerr := filepath.Abs(profileDir); aerr == nil {
			profileDir = absDir
		}
		if err := os.MkdirAll(profileDir, 0o755); err != nil {
			return false, 0, fmt.Errorf("准备桌面配置目录失败: %w", err)
		}
		var err error
		port, err = allocLocalPort()
		if err != nil {
			return false, 0, fmt.Errorf("分配无头签到端口失败: %w", err)
		}
		bs, err = launchHeadlessClient(client, profileDir, port)
		if err != nil {
			return false, 0, fmt.Errorf("启动无头签到客户端失败: %w", err)
		}
		defer bs.closeKeepProfile()
		ids.ProfileDir = profileDir
		if ids.ClientAid == "" {
			ids.ClientAid = client.ClientAid
		}
		if ids.ClientVer == "" {
			ids.ClientVer = client.ClientVer
		}
		targetURL = client.ChatURL
		if client.Kind == "doubao" {
			// 等待 Doubao.exe 完成 bdticket.dll 加载与 network_settings enabled=1 就绪（实测约 4.0s）
			select {
			case <-ctx.Done():
				return false, 0, ctx.Err()
			case <-time.After(4300 * time.Millisecond):
			}
		}
	}

	cctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()

	// 1) 等待调试目标就绪并注入最新账号 Cookie，导航至桌面工作台视图
	var wsURL string
	waitDeadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(waitDeadline) && cctx.Err() == nil {
		if bs != nil && bs.exited() {
			return false, 0, fmt.Errorf("无头签到进程提前退出")
		}
		if w, err := findDoubaoPageWS(port); err == nil && w != "" {
			wsURL = w
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if wsURL == "" {
		return false, 0, fmt.Errorf("无头签到页面未就绪")
	}

	if conn, err := dialCDP(cctx, wsURL); err == nil {
		_, _ = conn.call(cctx, "Network.enable", nil)
		existing := map[string]string{}
		readCookiesIntoMap(cctx, conn, existing)
		if existing["sessionid"] == "" && existing["sessionid_ss"] == "" {
			syncAccountCookiesToCDP(cctx, conn, a.WebCookie, p.origin())
			_, _ = conn.call(cctx, "Page.enable", nil)
			_, _ = conn.call(cctx, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
			_, _ = conn.call(cctx, "Page.navigate", map[string]any{"url": targetURL})
		} else {
			_, _ = conn.call(cctx, "Page.enable", nil)
			_, _ = conn.call(cctx, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
			if p.cdpTestPort > 0 {
				_, _ = conn.call(cctx, "Page.navigate", map[string]any{"url": targetURL})
			}
		}
		conn.close()
	}

	// 2) 轮询点击「立即签到」按钮；若侧边栏卡片被折叠未弹出，则自动在客户端同源页面内发起 fetch 领取
	var (
		claimed       bool
		earnedCredits int64
		triedFetch    bool
		lastCode      string
	)
	startAt := time.Now()
	pollInterval := 400 * time.Millisecond
	fetchDelay := 5500 * time.Millisecond
	maxLoop := 11 * time.Second
	if p.cdpTestPort > 0 {
		pollInterval = 40 * time.Millisecond
		fetchDelay = 100 * time.Millisecond
		maxLoop = 1500 * time.Millisecond
	}

	for time.Since(startAt) < maxLoop && cctx.Err() == nil {
		time.Sleep(pollInterval)
		curWS, err := findDoubaoPageWS(port)
		if err != nil || curWS == "" {
			continue
		}
		if p.cdpTestPort == 0 && (ids.DeviceID == "" || !ids.RegisteredV2) {
			did, iid, aid, ver := extractNeotixMeta(cctx, curWS)
			if did != "" {
				ids.DeviceID = did
				ids.Registered = true
				ids.RegisteredV2 = true
			}
			if iid != "" {
				ids.InstallID = iid
			}
			if aid != "" {
				ids.ClientAid = aid
			}
			if ver != "" {
				ids.ClientVer = ver
			}
		}

		act := evalDOMClickCheckinAllTargets(cctx, port, curWS)
		if strings.HasPrefix(act, "clicked_") {
			if p.cdpTestPort == 0 {
				time.Sleep(1300 * time.Millisecond)
			}
			if amt, ok := p.checkTodayQuotaRecord(cctx, a, usedQ); ok {
				claimed, earnedCredits = true, amt
				break
			}
			if verify, verr := p.fetchCheckinLandingWithQuery(cctx, a, usedQ); verr == nil && verify.checkedIn {
				claimed, earnedCredits = true, verify.credits
				break
			}
		} else if act == "already_signed" {
			claimed = true
			break
		}

		if !triedFetch && time.Since(startAt) >= fetchDelay {
			triedFetch = true
			qCopy := url.Values{}
			for k, vals := range usedQ {
				for _, v := range vals {
					qCopy.Add(k, v)
				}
			}
			if ids.DeviceID != "" {
				qCopy.Set("device_id", ids.DeviceID)
				qCopy.Set("tea_uuid", ids.DeviceID)
			}
			if ids.InstallID != "" {
				qCopy.Set("iid", ids.InstallID)
			}
			if ids.ClientAid != "" {
				qCopy.Set("aid", ids.ClientAid)
				qCopy.Set("real_aid", ids.ClientAid)
			}
			checkinURL := p.origin() + doubaoCheckinPath + "?" + qCopy.Encode()
			okClaim, cr, ecode := triggerInPageCheckinFetch(cctx, curWS, checkinURL, pick(scene, doubaoDefaultCheckinScene))
			if ecode != "" {
				lastCode = ecode
			}
			if okClaim {
				claimed, earnedCredits = true, cr
				break
			}
		}
	}

	// 3) 回收前同步回写最新 Cookie 与设备元数据
	if anyWS, ferr := findAnyCDPTargetWS(port); ferr == nil && anyWS != "" {
		if c2, cerr := dialCDP(cctx, anyWS); cerr == nil {
			merged := parseCookieMap(a.WebCookie)
			readCookiesIntoMap(cctx, c2, merged)
			if len(merged) > 0 {
				a.WebCookie = serializeCookies(merged)
			}
			c2.close()
		}
	}
	if raw, merr := json.Marshal(ids); merr == nil {
		a.DoubaoSeed = string(raw)
	}

	if !claimed {
		if amt, ok := p.checkTodayQuotaRecord(cctx, a, usedQ); ok {
			claimed, earnedCredits = true, amt
		} else if verify, verr := p.fetchCheckinLandingWithQuery(cctx, a, usedQ); verr == nil && verify.checkedIn {
			claimed, earnedCredits = true, verify.credits
		}
	}
	if claimed {
		if earnedCredits <= 0 {
			earnedCredits = defaultCredits
		}
		if earnedCredits <= 0 {
			earnedCredits = 200
		}
		log.Printf("DOUBAO CDP CHECKIN [%s]: 自动签到成功 +%d 额度", a.UID, earnedCredits)
		return true, earnedCredits, nil
	}
	if lastCode != "" {
		return false, 0, fmt.Errorf("客户端内层签到返回错误码 %s", lastCode)
	}
	return false, 0, fmt.Errorf("未检测到签到确认记录")
}
