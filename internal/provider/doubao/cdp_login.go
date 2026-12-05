// cdp_login.go 豆包 / 豆包工作静默桌面扫码引擎（--no-startup-window + HideWindow + CDP 协议）：
//
// 架构要点：
//  1. 豆包与豆包工作共用 Passport 账号与额度池，但纯网页 /chat/ 会话缺少客户端 C++ BDTicket
//     安全票据与 LARK_SUITE_DPOP 令牌，直接请求每日签到接口会返回错误码 710010702。
//  2. 本模块优先发现本机安装的豆包桌面内核（Doubao.exe aid=582478 / DoubaoWork.exe aid=1044603，
//     未安装时自动回落 Chrome / Edge），以 --no-startup-window + 屏外隐藏方式静默拉起（零弹窗、零任务栏闪烁），
//     使用独立隔离目录 data/doubao_profiles/<uid>，与用户前台正在运行的客户端完全互不干扰。
//  3. 等待 bdticket.dll 初始化就绪后唤起原生登录视图并截取高清二维码内嵌回显至 ChinaCPA 面板；
//     手机确认后自动在同会话内触发签到、同步全站 Cookie 与硬件设备号，并持久化配置目录供后续每日定时巡检复用。
package doubao

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"chinacpa/internal/model"
)

type doubaoClientSpec struct {
	BinPath   string
	Kind      string // "doubaowork" / "doubao" / "browser"
	ClientAid string // "1044603" 或 "582478"
	ClientVer string // 如 "2.39.21" 或 "2.37.18"
	UserAgent string
	ChatURL   string // "doubaowork://doubaowork-chat/chat" / "doubao://doubao-chat/chat" / "https://www.doubao.com/pc/agent-explore"
}

type cdpBrowserSession struct {
	binPath   string
	client    doubaoClientSpec
	tmpDir    string
	port      int
	cmd       *exec.Cmd
	doneCh    chan struct{}
	lastQRID  string
	devID     string
	iid       string
	clientAid string
	clientVer string

	closeOnce sync.Once
}

func (b *cdpBrowserSession) exited() bool {
	if b == nil || b.doneCh == nil {
		return true
	}
	select {
	case <-b.doneCh:
		return true
	default:
		return false
	}
}

func (b *cdpBrowserSession) close() {
	b.closeWithMode(false)
}

func (b *cdpBrowserSession) closeKeepProfile() {
	b.closeWithMode(true)
}

func (b *cdpBrowserSession) closeWithMode(keepProfile bool) {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		if wsURL, err := findAnyCDPTargetWS(b.port); err == nil && wsURL != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
			if conn, cerr := dialCDP(ctx, wsURL); cerr == nil {
				_, _ = conn.call(ctx, "Browser.close", nil)
				conn.close()
			}
			cancel()
		}
		if b.doneCh != nil && !b.exited() {
			select {
			case <-b.doneCh:
			case <-time.After(2500 * time.Millisecond):
			}
		}
		if b.cmd != nil && b.cmd.Process != nil && !b.exited() {
			if runtime.GOOS == "windows" {
				killCmd := exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(b.cmd.Process.Pid))
				hideBrowserWindow(killCmd)
				_ = killCmd.Run()
			}
			_ = b.cmd.Process.Kill()
			if b.doneCh != nil {
				select {
				case <-b.doneCh:
				case <-time.After(1500 * time.Millisecond):
				}
			}
		}
		if !keepProfile && b.tmpDir != "" {
			go func(dir string, done chan struct{}) {
				if done != nil {
					select {
					case <-done:
					case <-time.After(2 * time.Second):
					}
				}
				for i := 0; i < 5 && dir != ""; i++ {
					if os.RemoveAll(dir) == nil {
						return
					}
					time.Sleep(250 * time.Millisecond)
				}
			}(b.tmpDir, b.doneCh)
		}
	})
}

var (
	clientCacheMu sync.Mutex
	clientCached  doubaoClientSpec
	clientCacheAt time.Time
)

func readClientManifestVersion(binPath, fallback string) string {
	mf := filepath.Join(filepath.Dir(binPath), "manifest.json")
	raw, err := os.ReadFile(mf)
	if err != nil {
		return fallback
	}
	var parsed struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &parsed) == nil && strings.TrimSpace(parsed.Version) != "" {
		return strings.TrimSpace(parsed.Version)
	}
	return fallback
}

func buildClientSpecFromExe(binPath string) doubaoClientSpec {
	lower := strings.ToLower(filepath.Base(binPath))
	switch {
	case strings.Contains(lower, "doubaowork"):
		ver := readClientManifestVersion(binPath, "2.39.21")
		return doubaoClientSpec{
			BinPath:   binPath,
			Kind:      "doubaowork",
			ClientAid: dbWorkAid,
			ClientVer: ver,
			UserAgent: dbUserAgent + " SamanthaDoubaoWork/" + ver,
			ChatURL:   "doubaowork://doubaowork-chat/chat",
		}
	case strings.Contains(lower, "doubao"):
		ver := readClientManifestVersion(binPath, "2.37.18")
		return doubaoClientSpec{
			BinPath:   binPath,
			Kind:      "doubao",
			ClientAid: dbDesktopAid,
			ClientVer: ver,
			UserAgent: dbUserAgent + " SamanthaDoubao/" + ver,
			ChatURL:   "doubao://doubao-chat/chat",
		}
	default:
		return doubaoClientSpec{
			BinPath:   binPath,
			Kind:      "browser",
			ClientAid: dbWorkAid,
			ClientVer: "2.39.21",
			UserAgent: dbWorkUserAgent,
			ChatURL:   dbOrigin + "/pc/agent-explore",
		}
	}
}

// findDoubaoClient 优先发现本机安装的豆包工作（DoubaoWork.exe）或豆包桌面端（Doubao.exe）内核，
// 未安装时自动回落 Chrome / Edge 无头模式（全程支持 --headless=new 静默后台执行，零弹窗）。
func findDoubaoClient() doubaoClientSpec {
	if custom := strings.TrimSpace(os.Getenv("CHINACPA_DOUBAO_CLIENT")); custom != "" {
		if st, err := os.Stat(custom); err == nil && !st.IsDir() {
			return buildClientSpecFromExe(custom)
		}
	}
	clientCacheMu.Lock()
	if clientCached.BinPath != "" && time.Since(clientCacheAt) < 5*time.Minute {
		if st, err := os.Stat(clientCached.BinPath); err == nil && !st.IsDir() {
			res := clientCached
			clientCacheMu.Unlock()
			return res
		}
	}
	clientCacheMu.Unlock()

	var found string
	if runtime.GOOS == "windows" {
		var workCands, dbCands []string
		roots := []string{
			os.Getenv("LOCALAPPDATA"),
			os.Getenv("ProgramFiles"),
			os.Getenv("ProgramFiles(x86)"),
			`C:\Software`, `D:\Software`, `E:\Software`,
			`C:\Program Files`, `D:\Program Files`, `E:\Program Files`,
			`D:\`, `C:\`, `E:\`,
		}
		for _, r := range roots {
			if r == "" {
				continue
			}
			workCands = append(workCands,
				filepath.Join(r, `DoubaoWork\app\DoubaoWork.exe`),
				filepath.Join(r, `DoubaoWork\Application\DoubaoWork.exe`),
			)
			dbCands = append(dbCands,
				filepath.Join(r, `Doubao\app\Doubao.exe`),
				filepath.Join(r, `Doubao\Application\Doubao.exe`),
			)
		}
		// 优先选择豆包桌面端 Doubao.exe（aid=582478，上游云控启用 BDTicket 签名 stage=ready，支持全自动签到），
		// 其次回退豆包工作 DoubaoWork.exe（同账号额度互通）
		for _, c := range dbCands {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				found = c
				break
			}
		}
		if found == "" {
			wExe, dExe := discoverDoubaoFromRegistry()
			if dExe != "" {
				found = dExe
			} else if wExe != "" {
				found = wExe
			}
		}
		if found == "" {
			for _, c := range workCands {
				if st, err := os.Stat(c); err == nil && !st.IsDir() {
					found = c
					break
				}
			}
		}
	}
	if found == "" {
		found = findBrowserBinary()
	}
	if found == "" {
		return doubaoClientSpec{}
	}
	spec := buildClientSpecFromExe(found)
	clientCacheMu.Lock()
	clientCached = spec
	clientCacheAt = time.Now()
	clientCacheMu.Unlock()
	return spec
}

func discoverDoubaoFromRegistry() (workExe, doubaoExe string) {
	if runtime.GOOS != "windows" {
		return "", ""
	}
	rctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	for _, hive := range []string{
		`HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall`,
		`HKLM\Software\Microsoft\Windows\CurrentVersion\Uninstall`,
	} {
		cmd := exec.CommandContext(rctx, "reg", "query", hive, "/s", "/v", "UninstallString")
		hideBrowserWindow(cmd)
		out, err := cmd.Output()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(out), "\n") {
			idx := strings.Index(strings.ToLower(line), "reg_sz")
			if idx < 0 {
				continue
			}
			val := strings.TrimSpace(line[idx+6:])
			val = strings.Trim(val, `"`)
			if i := strings.Index(strings.ToLower(val), ".exe"); i > 0 {
				val = strings.Trim(val[:i+4], `"`)
			}
			dir := filepath.Dir(val)
			if dir == "" || dir == "." {
				continue
			}
			if workExe == "" {
				cand := filepath.Join(dir, "app", "DoubaoWork.exe")
				if st, err := os.Stat(cand); err == nil && !st.IsDir() {
					workExe = cand
				}
			}
			if doubaoExe == "" {
				cand := filepath.Join(dir, "app", "Doubao.exe")
				if st, err := os.Stat(cand); err == nil && !st.IsDir() {
					doubaoExe = cand
				}
			}
			if doubaoExe != "" {
				return workExe, doubaoExe
			}
		}
	}
	return workExe, doubaoExe
}

// findBrowserBinary 查找本机可用的 Chromium 内核浏览器（优先 Chrome，其次 Edge）。
func findBrowserBinary() string {
	if custom := strings.TrimSpace(os.Getenv("CHINACPA_BROWSER")); custom != "" {
		if st, err := os.Stat(custom); err == nil && !st.IsDir() {
			return custom
		}
	}
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		pf := os.Getenv("ProgramFiles")
		pfx86 := os.Getenv("ProgramFiles(x86)")
		local := os.Getenv("LOCALAPPDATA")
		for _, root := range []string{pf, pfx86, local} {
			if root == "" {
				continue
			}
			candidates = append(candidates,
				filepath.Join(root, `Google\Chrome\Application\chrome.exe`),
				filepath.Join(root, `Microsoft\Edge\Application\msedge.exe`),
			)
		}
	case "darwin":
		candidates = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}
	default:
		for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge"} {
			if p, err := exec.LookPath(name); err == nil {
				return p
			}
		}
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

func (p *Provider) profilesRoot() string {
	base := strings.TrimSpace(p.DataDir)
	if base == "" {
		base = "data"
	}
	dir := filepath.Join(base, "doubao_profiles")
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

func sanitizeProfileName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "default"
	}
	return out
}

func allocLocalPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func launchHeadlessClient(client doubaoClientSpec, profileDir string, port int) (*cdpBrowserSession, error) {
	args := []string{
		"--user-data-dir=" + profileDir,
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--remote-debugging-address=127.0.0.1",
		"--remote-allow-origins=*",
		"--no-first-run",
		"--no-default-browser-check",
		"--mute-audio",
		"--disk-cache-size=1048576",
		"--media-cache-size=1048576",
		"--window-size=1280,860",
	}
	if client.Kind == "browser" {
		args = append(args,
			"--headless=new",
			"--disable-gpu",
			"--disable-default-apps",
			"--disable-extensions",
			"--disable-sync",
			"--disable-features=msEdgeFirstRunExperience,msWelcomePage,Translate",
			"--user-agent="+client.UserAgent,
			"about:blank",
		)
	} else {
		// 原生客户端不能加 --headless=new（否则跳过 ChromeBrowserMainParts 导致 bdticket.dll 不加载）；
		// 改用 --no-startup-window + 屏外坐标 + HideWindow(SW_HIDE)，并加 --no-proxy-server 绕过本机海外系统代理阻塞。
		args = append(args,
			"--no-proxy-server",
			"--no-startup-window",
			"--window-position=-32000,-32000",
		)
	}
	cmd := exec.Command(client.BinPath, args...)
	hideBrowserWindow(cmd)
	doneCh := make(chan struct{})
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		_ = cmd.Wait()
		close(doneCh)
	}()
	return &cdpBrowserSession{
		binPath:   client.BinPath,
		client:    client,
		tmpDir:    profileDir,
		port:      port,
		cmd:       cmd,
		doneCh:    doneCh,
		clientAid: client.ClientAid,
		clientVer: client.ClientVer,
	}, nil
}

const neotixMetaJS = `(async function(){
  try {
    var out = {};
    if (window.neotix && window.neotix.tea && window.neotix.tea.getGlobalParams) {
      var g = await window.neotix.tea.getGlobalParams();
      if (g) out.tea = g;
    }
    if (window.neotix && window.neotix.device && window.neotix.device.getDeviceInfo) {
      var d = await window.neotix.device.getDeviceInfo();
      if (d) out.dev = d;
    }
    return JSON.stringify(out);
  } catch(e) {
    return '{}';
  }
})()`

func extractNeotixMeta(ctx context.Context, wsURL string) (devID, iid, appID, clientVer string) {
	cctx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
	defer cancel()
	conn, err := dialCDP(cctx, wsURL)
	if err != nil {
		return "", "", "", ""
	}
	defer conn.close()
	raw, err := conn.call(cctx, "Runtime.evaluate", map[string]any{
		"expression":    neotixMetaJS,
		"awaitPromise":  true,
		"returnByValue": true,
	})
	if err != nil {
		return "", "", "", ""
	}
	var out struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &out) != nil || out.Result.Value == "" {
		return "", "", "", ""
	}
	var root map[string]any
	if json.Unmarshal([]byte(out.Result.Value), &root) != nil {
		return "", "", "", ""
	}
	strOrNum := func(v any) string {
		switch t := v.(type) {
		case string:
			return strings.TrimSpace(t)
		case float64:
			if t > 0 {
				return strconv.FormatInt(int64(t), 10)
			}
		}
		return ""
	}
	if tea, ok := root["tea"].(map[string]any); ok {
		devID = firstNonEmptyStr(strOrNum(tea["deviceId"]), strOrNum(tea["device_id"]))
		iid = firstNonEmptyStr(strOrNum(tea["iid"]), strOrNum(tea["installId"]), strOrNum(tea["install_id"]))
		appID = firstNonEmptyStr(strOrNum(tea["appId"]), strOrNum(tea["aid"]))
		clientVer = firstNonEmptyStr(strOrNum(tea["clientVersion"]), strOrNum(tea["pc_version"]))
	}
	if dev, ok := root["dev"].(map[string]any); ok {
		if devID == "" {
			devID = firstNonEmptyStr(strOrNum(dev["deviceId"]), strOrNum(dev["device_id"]))
		}
		if iid == "" {
			iid = firstNonEmptyStr(strOrNum(dev["iid"]), strOrNum(dev["installId"]), strOrNum(dev["install_id"]))
		}
		if appID == "" {
			appID = firstNonEmptyStr(strOrNum(dev["appId"]), strOrNum(dev["aid"]))
		}
		if clientVer == "" {
			clientVer = firstNonEmptyStr(strOrNum(dev["versionCode"]), strOrNum(dev["clientVersion"]))
		}
	}
	if devID == "0" {
		devID = ""
	}
	if iid == "0" {
		iid = ""
	}
	return devID, iid, appID, clientVer
}

// startCDPLogin 在后台静默启动独立桌面无头会话，打开 /client-login-modal 并抓取首帧高清二维码供面板直接展示。
func (p *Provider) startCDPLogin(ctx context.Context, client doubaoClientSpec, sess *qrSession) error {
	port, err := allocLocalPort()
	if err != nil {
		return fmt.Errorf("分配本地调试端口失败: %w", err)
	}
	var profileDir string
	if p.origin() == dbOrigin {
		profileDir = filepath.Join(p.profilesRoot(), "_login_"+sanitizeProfileName(shortQRID(sess.id)+"-"+hexToken(3)))
		if merr := os.MkdirAll(profileDir, 0o755); merr != nil {
			return fmt.Errorf("创建桌面登录目录失败: %w", merr)
		}
	} else {
		profileDir, err = os.MkdirTemp("", "chinacpa-doubao-qr-*")
		if err != nil {
			return fmt.Errorf("创建临时登录目录失败: %w", err)
		}
	}

	bs, err := launchHeadlessClient(client, profileDir, port)
	if err != nil {
		_ = os.RemoveAll(profileDir)
		return fmt.Errorf("启动后台无头客户端失败: %w", err)
	}
	sess.cdp = bs

	loginURL := p.origin() + "/client-login-modal"
	if p.origin() != dbOrigin {
		loginURL = p.origin() + "/chat/"
	}

	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	// 1) 原生客户端（Doubao / DoubaoWork）：先等待 bdticket\BDTicketData 初始化就绪（约 4s），
	//    再在主聊天页点击「登录」唤起原生 doubao-login 窗口，确保 get_qrcode 与 check_qrconnect
	//    全程挂载 C++ bdticket.dll 签名并在确认后落盘 tssign 票据。
	navigated := false
	devWaitDeadline := time.Now().Add(2500 * time.Millisecond)
	bdtWaitDeadline := time.Now().Add(6500 * time.Millisecond)
	for waitCtx.Err() == nil {
		if bs.exited() {
			bs.close()
			return fmt.Errorf("后台无头扫码会话启动后立即退出")
		}
		if client.Kind == "doubaowork" || client.Kind == "doubao" {
			if client.Kind == "doubao" && time.Now().Before(bdtWaitDeadline) {
				if _, stErr := os.Stat(filepath.Join(profileDir, "bdticket", "BDTicketData")); stErr != nil {
					time.Sleep(350 * time.Millisecond)
					continue
				}
			}
			if bs.devID == "" {
				if chatWS, cerr := findDoubaoPageWS(port); cerr == nil && chatWS != "" {
					did, iid, aid, ver := extractNeotixMeta(waitCtx, chatWS)
					if did != "" {
						bs.devID = did
					}
					if iid != "" {
						bs.iid = iid
					}
					if aid != "" {
						bs.clientAid = aid
					}
					if ver != "" {
						bs.clientVer = ver
					}
				}
			}
			loginWS, _ := findDoubaoLoginWS(port)
			if loginWS == "" {
				if chatWS, cerr := findDoubaoPageWS(port); cerr == nil && chatWS != "" {
					clickNativeLoginButton(waitCtx, chatWS)
				}
				time.Sleep(350 * time.Millisecond)
				continue
			}
			if png, qid, _ := capturePageQRCode(waitCtx, loginWS, ""); len(png) > 0 {
				sess.qrPNG = png
				sess.qrVer = 1
				bs.lastQRID = qid
				return nil
			}
			time.Sleep(350 * time.Millisecond)
			continue
		}

		wsURL, ferr := findDoubaoPageWS(port)
		if ferr != nil || wsURL == "" {
			time.Sleep(250 * time.Millisecond)
			continue
		}
		if !navigated {
			if p.origin() == dbOrigin && bs.devID == "" && time.Now().Before(devWaitDeadline) {
				if did, iid, rerr := registerDesktopDevice(waitCtx, p.http); rerr == nil && did != "" {
					bs.devID, bs.iid = did, iid
				}
			}
			nctx, ncancel := context.WithTimeout(waitCtx, 3*time.Second)
			if conn, cerr := dialCDP(nctx, wsURL); cerr == nil {
				_, _ = conn.call(nctx, "Page.enable", nil)
				_, _ = conn.call(nctx, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
				initJS := `try { window.close = function(){}; } catch(e){}`
				if bs.devID != "" {
					devJSON, _ := json.Marshal(map[string]string{
						"device_id":       bs.devID,
						"install_id":      bs.iid,
						"aid":             bs.clientAid,
						"app_name":        "DoubaoWork",
						"version_code":    bs.clientVer,
						"channel":         "win",
						"device_platform": "desktop",
						"os_type":         "1",
						"terminal_type":   "1",
					})
					initJS += fmt.Sprintf(`;try{localStorage.setItem('client_device_info', %q);}catch(e){}`, string(devJSON))
				}
				_, _ = conn.call(nctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": initJS})
				_, _ = conn.call(nctx, "Page.navigate", map[string]any{"url": loginURL})
				conn.close()
				navigated = true
			}
			ncancel()
			time.Sleep(350 * time.Millisecond)
			continue
		}

		if png, qid, _ := capturePageQRCode(waitCtx, wsURL, ""); len(png) > 0 {
			sess.qrPNG = png
			sess.qrVer = 1
			bs.lastQRID = qid
			return nil
		}
		time.Sleep(350 * time.Millisecond)
	}
	return nil
}

type cdpTargetInfo struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func listCDPTargets(port int) ([]cdpTargetInfo, error) {
	if port <= 0 {
		return nil, fmt.Errorf("invalid port")
	}
	cli := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := cli.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", port))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return nil, err
	}
	var list []cdpTargetInfo
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	return list, nil
}

func clickNativeLoginButton(ctx context.Context, wsURL string) {
	cctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	conn, err := dialCDP(cctx, wsURL)
	if err != nil {
		return
	}
	defer conn.close()
	_, _ = conn.call(cctx, "Runtime.evaluate", map[string]any{
		"expression": `(function(){
			var btns = Array.from(document.querySelectorAll('button, [role="button"], div, span'));
			for (var i = btns.length - 1; i >= 0; i--) {
				var t = (btns[i].innerText || btns[i].textContent || '').trim();
				if (t === '登录' || t === '立即登录') {
					var r = btns[i].getBoundingClientRect();
					if (r && r.width > 0 && r.height > 0) {
						btns[i].click();
						return 'clicked';
					}
				}
			}
			return '';
		})()`,
		"returnByValue": true,
	})
}

func findDoubaoLoginWS(port int) (string, error) {
	list, err := listCDPTargets(port)
	if err != nil {
		return "", err
	}
	for _, t := range list {
		if t.Type != "page" || t.WebSocketDebuggerURL == "" {
			continue
		}
		if strings.Contains(t.URL, "doubaowork-login") || strings.Contains(t.URL, "doubao-login") {
			return t.WebSocketDebuggerURL, nil
		}
	}
	return "", fmt.Errorf("no native login target")
}

func findDoubaoPageWS(port int) (string, error) {
	list, err := listCDPTargets(port)
	if err != nil {
		return "", err
	}
	var chatWS, fallback string
	for _, t := range list {
		if t.Type != "page" || t.WebSocketDebuggerURL == "" {
			continue
		}
		if strings.Contains(t.URL, "-background") || strings.Contains(t.URL, "doubaowork-login") || strings.Contains(t.URL, "doubao-login") || strings.Contains(t.URL, "cross-site-support") || strings.Contains(t.URL, "new-tab-page") {
			continue
		}
		if strings.Contains(t.URL, "doubao.com") && !strings.Contains(t.URL, "drive-iframe") {
			return t.WebSocketDebuggerURL, nil
		}
		if chatWS == "" && (strings.Contains(t.URL, "doubaowork-chat") || strings.Contains(t.URL, "doubao-chat")) {
			chatWS = t.WebSocketDebuggerURL
		}
		if fallback == "" {
			fallback = t.WebSocketDebuggerURL
		}
	}
	if chatWS != "" {
		return chatWS, nil
	}
	return fallback, nil
}

func findAnyCDPTargetWS(port int) (string, error) {
	if ws, err := findDoubaoPageWS(port); err == nil && ws != "" {
		return ws, nil
	}
	list, err := listCDPTargets(port)
	if err == nil {
		for _, t := range list {
			if t.WebSocketDebuggerURL != "" {
				return t.WebSocketDebuggerURL, nil
			}
		}
	}
	cli := &http.Client{Timeout: 1200 * time.Millisecond}
	resp, err := cli.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var v struct {
		WS string `json:"webSocketDebuggerUrl"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(raw, &v) == nil && v.WS != "" {
		return v.WS, nil
	}
	return "", fmt.Errorf("no CDP target available")
}

type domQRProbe struct {
	Found   bool    `json:"found"`
	Scanned bool    `json:"scanned"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Width   float64 `json:"width"`
	Height  float64 `json:"height"`
	Sig     string  `json:"sig"`
}

const domQRProbeJS = `(function(){
  function hashStr(s) {
    var h = 5381;
    for (var i = 0; i < s.length; i++) {
      h = ((h << 5) + h + s.charCodeAt(i)) >>> 0;
    }
    return h.toString(16) + ':' + s.length;
  }
  if (location.pathname.indexOf('client-login-modal') >= 0) {
    try {
      document.documentElement.style.background = '#ffffff';
      if (document.body) document.body.style.background = '#ffffff';
    } catch(e){}
  }
  var q = document.querySelector('[data-testid="qrcode_image"]');
  if (q && q.querySelector('canvas, svg, img')) {
    var r = q.getBoundingClientRect();
    if (r && r.width >= 80 && r.height >= 80) {
      var wrap = q.parentElement || q;
      var txt = (wrap.innerText || '');
      var scanned = !!(wrap.querySelector('[class*="scaned"]') || txt.indexOf('已扫码') >= 0 || txt.indexOf('手机上确认') >= 0 || txt.indexOf('确认登录') >= 0);
      if (!scanned) {
        var expired = txt.indexOf('失效') >= 0 || txt.indexOf('过期') >= 0 || txt.indexOf('刷新') >= 0;
        var expiredCover = wrap.querySelector('[class*="cover"]:not([class*="scaned"])');
        if (expiredCover) { try { expiredCover.click(); } catch(e){} }
        else if (expired) {
          var rf = wrap.querySelector('button, [role="button"], [class*="refresh"]') || q;
          try { rf.click(); } catch(e){}
        }
      }
      var sig = '';
      var cv = q.querySelector('canvas');
      if (cv) {
        try { var d = cv.toDataURL(); sig = 'cv:' + hashStr(d); } catch(e){}
      }
      if (!sig) {
        var svg = q.querySelector('svg');
        if (svg) sig = 'svg:' + hashStr(svg.innerHTML);
        else sig = 'dom:' + hashStr(q.innerHTML);
      }
      return JSON.stringify({found:true, scanned:scanned, x:r.x, y:r.y, width:r.width, height:r.height, sig:sig});
    }
  }
  var sw = document.querySelector('[data-testid="qrcode_switcher"]') || document.querySelector('[class*="qrSwitch"]');
  if (sw) {
    try { sw.click(); } catch(e){}
    return JSON.stringify({found:false});
  }
  var lb = document.querySelector('[data-testid="to_login_button"]');
  if (lb && !document.querySelector('[data-testid="login_content"]')) {
    try { lb.click(); } catch(e){}
  }
  return JSON.stringify({found:false});
})()`

func capturePageQRCode(ctx context.Context, wsURL, prevSig string) ([]byte, string, bool) {
	cctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	conn, err := dialCDP(cctx, wsURL)
	if err != nil {
		return nil, prevSig, false
	}
	defer conn.close()

	evalRes, err := conn.call(cctx, "Runtime.evaluate", map[string]any{
		"expression":    domQRProbeJS,
		"returnByValue": true,
	})
	if err != nil {
		return nil, prevSig, false
	}
	var evalOut struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(evalRes, &evalOut) != nil || evalOut.Result.Value == "" {
		return nil, prevSig, false
	}
	var probe domQRProbe
	if json.Unmarshal([]byte(evalOut.Result.Value), &probe) != nil || !probe.Found {
		return nil, prevSig, false
	}
	if probe.Sig != "" && probe.Sig == prevSig {
		return nil, probe.Sig, probe.Scanned
	}
	pad := 8.0
	clipX := math.Max(0, probe.X-pad)
	clipY := math.Max(0, probe.Y-pad)
	shotRes, err := conn.call(cctx, "Page.captureScreenshot", map[string]any{
		"format":                "png",
		"captureBeyondViewport": true,
		"clip": map[string]any{
			"x":      clipX,
			"y":      clipY,
			"width":  probe.Width + pad*2,
			"height": probe.Height + pad*2,
			"scale":  2,
		},
	})
	if err != nil {
		return nil, prevSig, probe.Scanned
	}
	var shotOut struct {
		Data string `json:"data"`
	}
	if json.Unmarshal(shotRes, &shotOut) != nil || shotOut.Data == "" {
		return nil, prevSig, probe.Scanned
	}
	png, err := base64.StdEncoding.DecodeString(shotOut.Data)
	if err != nil {
		return nil, prevSig, probe.Scanned
	}
	return png, probe.Sig, probe.Scanned
}

func readCookiesIntoMap(ctx context.Context, conn *cdpConn, dst map[string]string) {
	ckRaw, cerr := conn.call(ctx, "Network.getCookies", map[string]any{
		"urls": []string{"https://www.doubao.com", "https://doubao.com", "https://accounts.doubao.com"},
	})
	if cerr != nil {
		return
	}
	var ckOut struct {
		Cookies []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"cookies"`
	}
	if json.Unmarshal(ckRaw, &ckOut) == nil {
		for _, c := range ckOut.Cookies {
			if c.Name != "" && c.Value != "" {
				dst[c.Name] = c.Value
			}
		}
	}
}

// completeDesktopPostLogin 在用户完成扫码确认后：
//  1. 若为原生客户端（DoubaoWork / Doubao），先等待原生登录页自动执行完 neotix.account.finishLogin 关闭登录窗；
//  2. 在已登录的主聊天窗口开启焦点模拟（Emulation.setFocusEmulationEnabled），就地点击「立即签到」领取 +200 额度；
//  3. 同步提取完整设备号与最新全站 Cookie。
func (p *Provider) completeDesktopPostLogin(ctx context.Context, bs *cdpBrowserSession, sess *qrSession) {
	if bs == nil || bs.client.ChatURL == "" {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	if bs.client.Kind == "doubaowork" || bs.client.Kind == "doubao" {
		// 等待原生登录页完成 onAfterLoginSuccess -> neotix.account.finishLogin（约 0.6~2.5s 自动关闭登录页）
		finishDeadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(finishDeadline) && pctx.Err() == nil {
			if lws, _ := findDoubaoLoginWS(bs.port); lws == "" {
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
	}

	wsURL, _ := findDoubaoPageWS(bs.port)
	if wsURL != "" {
		if conn, cerr := dialCDP(pctx, wsURL); cerr == nil {
			_, _ = conn.call(pctx, "Page.enable", nil)
			_, _ = conn.call(pctx, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
			if bs.client.Kind == "browser" {
				_, _ = conn.call(pctx, "Page.navigate", map[string]any{"url": bs.client.ChatURL})
			}
			conn.close()
		}
	}

	deadline := time.Now().Add(8500 * time.Millisecond)
	for time.Now().Before(deadline) && pctx.Err() == nil {
		time.Sleep(450 * time.Millisecond)
		curWS, ferr := findDoubaoPageWS(bs.port)
		if ferr != nil || curWS == "" {
			continue
		}
		if cFocus, cerr := dialCDP(pctx, curWS); cerr == nil {
			_, _ = cFocus.call(pctx, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
			cFocus.close()
		}
		if bs.devID == "" || bs.iid == "" {
			did, iid, aid, ver := extractNeotixMeta(pctx, curWS)
			if did != "" {
				bs.devID = did
			}
			if iid != "" {
				bs.iid = iid
			}
			if aid != "" {
				bs.clientAid = aid
			}
			if ver != "" {
				bs.clientVer = ver
			}
		}
		act := evalDOMClickCheckinAllTargets(pctx, bs.port, curWS)
		if strings.HasPrefix(act, "clicked_") {
			time.Sleep(1800 * time.Millisecond)
			break
		}
		if act == "already_signed" {
			break
		}
	}

	if finalWS, ferr := findAnyCDPTargetWS(bs.port); ferr == nil && finalWS != "" {
		if c2, cerr := dialCDP(pctx, finalWS); cerr == nil {
			readCookiesIntoMap(pctx, c2, sess.cookies)
			c2.close()
		}
	}
}

// pollCDPLogin 轮询桌面登录弹窗的 Cookie 与扫码状态。
func (p *Provider) pollCDPLogin(ctx context.Context, sess *qrSession) (*model.PollResult, error) {
	bs := sess.cdp
	if bs == nil {
		return &model.PollResult{Status: model.LoginFailed, Message: "浏览器登录会话未初始化"}, nil
	}
	wsURL, err := findDoubaoPageWS(bs.port)
	if err != nil || wsURL == "" {
		wsURL, err = findAnyCDPTargetWS(bs.port)
	}
	if err != nil || wsURL == "" {
		if bs.exited() {
			bs.close()
			msg := "后台扫码会话已结束；如需重试请重新点击「豆包 Doubao」"
			sess.state, sess.errMsg = qrError, msg
			return &model.PollResult{Status: model.LoginFailed, Message: msg, QRVersion: sess.qrVer}, nil
		}
		return &model.PollResult{
			Status:    model.LoginPending,
			Message:   "正在生成豆包扫码二维码，请稍候…",
			QRVersion: sess.qrVer,
		}, nil
	}

	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	conn, err := dialCDP(cctx, wsURL)
	if err != nil {
		cancel()
		if bs.exited() {
			bs.close()
			msg := "后台扫码会话已结束；如需重试请重新点击「豆包 Doubao」"
			sess.state, sess.errMsg = qrError, msg
			return &model.PollResult{Status: model.LoginFailed, Message: msg, QRVersion: sess.qrVer}, nil
		}
		return qrPending(sess.state, sess.qrVer), nil
	}

	readCookiesIntoMap(cctx, conn, sess.cookies)

	hasSession := sess.cookies["sessionid"] != "" || sess.cookies["sessionid_ss"] != "" || sess.cookies["sid_guard"] != ""
	if hasSession {
		// 顺带提取真实环境生成的 s_v_web_id 与 web_id/device_id（若有）
		var devID, webID string
		if lsRaw, lerr := conn.call(cctx, "Runtime.evaluate", map[string]any{
			"expression": `(function(){try{
				var fp = localStorage.getItem('s_v_web_id') || '';
				var tea = '';
				for (var i=0;i<localStorage.length;i++){
					var k = localStorage.key(i);
					if (k && k.indexOf('__tea_cache_tokens_') === 0) { tea = localStorage.getItem(k); break; }
				}
				return JSON.stringify({fp:fp, tea:tea});
			}catch(e){return '{}';}})()`,
			"returnByValue": true,
		}); lerr == nil {
			var lsOut struct {
				Result struct {
					Value string `json:"value"`
				} `json:"result"`
			}
			if json.Unmarshal(lsRaw, &lsOut) == nil && lsOut.Result.Value != "" {
				var meta struct {
					FP  string `json:"fp"`
					Tea string `json:"tea"`
				}
				if json.Unmarshal([]byte(lsOut.Result.Value), &meta) == nil {
					if meta.FP != "" && sess.cookies["s_v_web_id"] == "" {
						sess.cookies["s_v_web_id"] = meta.FP
					}
					if meta.Tea != "" {
						var teaObj map[string]any
						if json.Unmarshal([]byte(meta.Tea), &teaObj) == nil {
							webID = deepFindString(teaObj, "web_id", 3)
							devID = deepFindString(teaObj, "user_unique_id", 3)
						}
					}
				}
			}
		}
		conn.close()
		cancel()

		keepProfile := p.origin() == dbOrigin && bs.tmpDir != ""
		if keepProfile {
			postCtx, postCancel := context.WithTimeout(context.Background(), 20*time.Second)
			p.completeDesktopPostLogin(postCtx, bs, sess)
			postCancel()
			bs.closeKeepProfile()
		} else {
			bs.close()
		}

		if sess.cookies["sessionid"] == "" && sess.cookies["sessionid_ss"] != "" {
			sess.cookies["sessionid"] = sess.cookies["sessionid_ss"]
		}
		if sess.cookies["s_v_web_id"] == "" {
			if bs.devID != "" {
				sess.cookies["s_v_web_id"] = "verify_" + bs.devID
			} else {
				sess.cookies["s_v_web_id"] = genVerifyFP()
			}
		}
		a := &model.Account{
			Provider:  p.ID(),
			Source:    "desktop",
			WebCookie: serializeCookies(sess.cookies),
		}
		finalDevID := firstNonEmptyStr(bs.devID, devID)
		if len(finalDevID) < 10 {
			finalDevID = genDeviceID()
		}
		finalWebID := webID
		if len(finalWebID) < 10 {
			finalWebID = genWebID()
		}
		ids := deviceIDs{
			DeviceID:     finalDevID,
			WebID:        finalWebID,
			InstallID:    bs.iid,
			ClientAid:    bs.clientAid,
			ClientVer:    bs.clientVer,
			Registered:   bs.devID != "",
			RegisteredV2: bs.devID != "",
		}
		if raw, merr := json.Marshal(ids); merr == nil {
			a.DoubaoSeed = string(raw)
		}
		vctx, vcancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer vcancel()
		if verr := p.validate(vctx, a); verr != nil {
			if keepProfile && bs.tmpDir != "" {
				_ = os.RemoveAll(bs.tmpDir)
			}
			sess.state, sess.errMsg = qrError, verr.Error()
			return &model.PollResult{Status: model.LoginFailed, Message: verr.Error(), QRVersion: sess.qrVer}, nil
		}
		if a.UID == "" {
			a.UID = "doubao-" + hashCookie(a.WebCookie)
		}
		if keepProfile && bs.tmpDir != "" {
			finalDir := filepath.Join(p.profilesRoot(), sanitizeProfileName(a.UID))
			if finalDir != bs.tmpDir {
				_ = os.RemoveAll(finalDir)
				renamed := false
				for attempt := 0; attempt < 6; attempt++ {
					if os.Rename(bs.tmpDir, finalDir) == nil {
						renamed = true
						break
					}
					time.Sleep(300 * time.Millisecond)
				}
				if renamed {
					ids.ProfileDir = finalDir
				} else {
					ids.ProfileDir = bs.tmpDir
				}
			} else {
				ids.ProfileDir = finalDir
			}
			if raw, merr := json.Marshal(ids); merr == nil {
				a.DoubaoSeed = string(raw)
			}
		}
		sess.state = qrConfirmed
		sess.account = a
		log.Printf("DOUBAO CDP [%s]: 桌面扫码登录成功 uid=%s nick=%s aid=%s did=%s（已回收无头进程并保留桌面环境）",
			shortQRID(sess.id), a.UID, a.Nickname, ids.ClientAid, ids.DeviceID)
		return &model.PollResult{Status: model.LoginDone, Account: a, QRVersion: sess.qrVer}, nil
	}
	conn.close()
	cancel()

	// 尚未完成登录：优先监测原生登录窗（doubaowork-login / doubao-login），回退主页面
	if loginWS, lerr := findDoubaoLoginWS(bs.port); lerr == nil && loginWS != "" {
		wsURL = loginWS
	} else if pageWS, perr := findDoubaoPageWS(bs.port); perr == nil && pageWS != "" {
		wsURL = pageWS
	}
	if png, sig, scanned := capturePageQRCode(ctx, wsURL, bs.lastQRID); sig != "" {
		bs.lastQRID = sig
		if len(png) > 0 {
			sess.qrPNG = png
			sess.qrVer++
		}
		if scanned {
			if !sess.everScanned {
				log.Printf("DOUBAO CDP [%s]: 已扫码，等待手机端确认", shortQRID(sess.id))
			}
			sess.everScanned = true
			sess.state = qrScanned
			return &model.PollResult{
				Status:    model.LoginPending,
				Message:   "已扫码，请在手机豆包 App 点击确认登录（确认后自动接入并领 200 额度）",
				QRVersion: sess.qrVer,
			}, nil
		}
	}

	if sess.state == qrScanned {
		return &model.PollResult{
			Status:    model.LoginPending,
			Message:   "已扫码，请在手机豆包 App 点击确认登录（确认后自动接入并领 200 额度）",
			QRVersion: sess.qrVer,
		}, nil
	}
	return &model.PollResult{
		Status:    model.LoginPending,
		Message:   "请使用豆包 App 扫描上方二维码（对话 → ＋ → 扫一扫），手机确认后自动接入并领 200 额度",
		QRVersion: sess.qrVer,
	}, nil
}

// ── 零外部依赖轻量 RFC 6455 WebSocket 客户端（仅连本机 127.0.0.1 CDP 端口） ──

type cdpConn struct {
	conn   net.Conn
	br     *bufio.Reader
	nextID int64
}

func dialCDP(ctx context.Context, wsURL string) (*cdpConn, error) {
	u, err := url.Parse(wsURL)
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	nc, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(dl)
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	secKey := base64.StdEncoding.EncodeToString(keyBytes[:])
	reqPath := u.RequestURI()
	if reqPath == "" {
		reqPath = "/"
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		reqPath, u.Host, secKey)
	if _, err := nc.Write(buf.Bytes()); err != nil {
		nc.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(nc, 64*1024)
	req, _ := http.NewRequest(http.MethodGet, "http://"+u.Host+reqPath, nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		nc.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		nc.Close()
		return nil, fmt.Errorf("CDP websocket upgrade HTTP %d", resp.StatusCode)
	}
	sum := sha1.Sum([]byte(secKey + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	_ = sum
	return &cdpConn{conn: nc, br: br}, nil
}

func (c *cdpConn) close() {
	if c != nil && c.conn != nil {
		_ = c.conn.Close()
	}
}

func (c *cdpConn) writeText(payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x81) // FIN=1, opcode=1 (text)
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, byte(0x80|n))
	case n <= 65535:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		var b8 [8]byte
		binary.BigEndian.PutUint64(b8[:], uint64(n))
		hdr = append(hdr, b8[:]...)
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := 0; i < n; i++ {
		masked[i] = payload[i] ^ mask[i&3]
	}
	if _, err := c.conn.Write(hdr); err != nil {
		return err
	}
	_, err := c.conn.Write(masked)
	return err
}

func (c *cdpConn) readMessage() ([]byte, error) {
	var msg []byte
	for {
		var h2 [2]byte
		if _, err := io.ReadFull(c.br, h2[:]); err != nil {
			return nil, err
		}
		fin := (h2[0] & 0x80) != 0
		opcode := h2[0] & 0x0f
		masked := (h2[1] & 0x80) != 0
		plen := uint64(h2[1] & 0x7f)
		switch plen {
		case 126:
			var b2 [2]byte
			if _, err := io.ReadFull(c.br, b2[:]); err != nil {
				return nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(b2[:]))
		case 127:
			var b8 [8]byte
			if _, err := io.ReadFull(c.br, b8[:]); err != nil {
				return nil, err
			}
			plen = binary.BigEndian.Uint64(b8[:])
		}
		if plen > 16<<20 {
			return nil, fmt.Errorf("CDP frame too large: %d", plen)
		}
		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
				return nil, err
			}
		}
		chunk := make([]byte, plen)
		if _, err := io.ReadFull(c.br, chunk); err != nil {
			return nil, err
		}
		if masked {
			for i := range chunk {
				chunk[i] ^= maskKey[i&3]
			}
		}
		switch opcode {
		case 0x8: // close
			return nil, io.EOF
		case 0x9: // ping -> pong
			_ = c.writeControl(0xA, chunk)
			continue
		case 0xA: // pong
			continue
		default:
			msg = append(msg, chunk...)
			if fin {
				return msg, nil
			}
		}
	}
}

func (c *cdpConn) writeControl(opcode byte, payload []byte) error {
	if len(payload) > 125 {
		payload = payload[:125]
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	frame := []byte{0x80 | opcode, byte(0x80 | len(payload)), mask[0], mask[1], mask[2], mask[3]}
	for i, b := range payload {
		frame = append(frame, b^mask[i&3])
	}
	_, err := c.conn.Write(frame)
	return err
}

func (c *cdpConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetDeadline(dl)
	}
	c.nextID++
	reqID := c.nextID
	reqObj := map[string]any{
		"id":     reqID,
		"method": method,
	}
	if params != nil {
		reqObj["params"] = params
	}
	rawReq, err := json.Marshal(reqObj)
	if err != nil {
		return nil, err
	}
	if err := c.writeText(rawReq); err != nil {
		return nil, err
	}
	for {
		rawResp, err := c.readMessage()
		if err != nil {
			return nil, err
		}
		var env struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(rawResp, &env) != nil || env.ID != reqID {
			continue
		}
		if env.Error != nil {
			return nil, fmt.Errorf("CDP %s error(%d): %s", method, env.Error.Code, env.Error.Message)
		}
		return env.Result, nil
	}
}
