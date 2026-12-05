// device.go 豆包桌面端真实设备号（did / iid）注册与激活：
//
// 根因背景（逆向自 DoubaoWork.dll aha/components/device_service/device_service.cc）：
// 豆包桌面端每日签到写接口（POST /alice/ug/campaign/landing/checkin）在服务端校验 query 中的
// device_id 必须由豆包专用设备服务 https://api-normal.doubao.com/service/2/desktop/device_register/
// 签发（37xxxxxxxxxxxxxx 号段）；若传入随机数字或通用头条域 log.snssdk.com 签发的 did，
// 均会触发服务端设备查询失败并返回 710010702「系统错误」。
// 本模块按客户端原生协议在首次签到/查额度时向 api-normal.doubao.com 注册并激活桌面 did/iid，
// 随后持久化到 Account.DoubaoSeed（全程纯 Go HTTP，零弹窗、零浏览器依赖）。
package doubao

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"chinacpa/internal/model"
)

const (
	doubaoDeviceRegisterURL = "https://api-normal.doubao.com/service/2/desktop/device_register/"
	doubaoDeviceActiveURL   = "https://api-normal.doubao.com/service/2/app_alert_check/"
)

// ensureRegisteredDevice 确保账号在线上环境拥有 api-normal.doubao.com 真实注册过的豆包桌面端 device_id。
func (p *Provider) ensureRegisteredDevice(ctx context.Context, a *model.Account) deviceIDs {
	ids := p.seedOf(a)
	if p.origin() != dbOrigin || ids.RegisteredV2 {
		return ids
	}
	did, iid, err := registerDesktopDevice(ctx, p.http)
	if err != nil || did == "" {
		return ids
	}
	ids.DeviceID = did
	ids.InstallID = iid
	ids.Registered = true
	ids.RegisteredV2 = true
	if raw, merr := json.Marshal(ids); merr == nil {
		a.DoubaoSeed = string(raw)
	}
	return ids
}

func randomMAC() string {
	h := strings.ToUpper(hexToken(5))
	if len(h) < 10 {
		return "02:1A:2B:3C:4D:5E"
	}
	return fmt.Sprintf("02:%s:%s:%s:%s:%s", h[0:2], h[2:4], h[4:6], h[6:8], h[8:10])
}

func registerDesktopDevice(ctx context.Context, client *http.Client) (did, iid string, err error) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	pcUUID := strings.ToUpper(newUUID())
	pcSerial := strings.ToUpper(hexToken(8))
	macAddr := randomMAC()
	aidInt, _ := strconv.Atoi(dbDesktopAid)
	verInt, _ := strconv.Atoi(dbVersionCode)

	q := url.Values{
		"aid":             {dbDesktopAid},
		"channel":         {"1001"},
		"os":              {"Windows"},
		"os_version":      {"10.0.22631"},
		"device_platform": {"windows"},
		"version_code":    {dbVersionCode},
		"pc_uuid":         {pcUUID},
		"pc_serial":       {pcSerial},
	}
	payload, _ := json.Marshal(map[string]any{
		"magic_tag": "ss_app_log",
		"header": map[string]any{
			"aid":             aidInt,
			"app_name":        "Doubao",
			"app_package":     "com.bot.pc.doubao",
			"package":         "com.bot.pc.doubao",
			"version_code":    verInt,
			"app_version":     dbWorkPcVersion,
			"channel":         "1001",
			"os":              "Windows",
			"os_version":      "10.0.22631",
			"device_platform": "windows",
			"device_model":    "PC",
			"time_zone":       8,
			"tz_name":         "Asia/Shanghai",
			"tz_offset":       28800,
			"app_language":    "zh-CN",
			"region":          "CN",
			"pc_uuid":         pcUUID,
			"pc_serial":       pcSerial,
			"mac_address":     macAddr,
		},
		"_gen_time": time.Now().UnixMilli(),
	})

	req, err := http.NewRequestWithContext(rctx, http.MethodPost, doubaoDeviceRegisterURL+"?"+q.Encode(), bytes.NewReader(payload))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", dbDesktopUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode >= 400 {
		return "", "", fmt.Errorf("doubao api-normal device_register http %d", resp.StatusCode)
	}

	var regResp struct {
		DeviceIDStr  string `json:"device_id_str"`
		InstallIDStr string `json:"install_id_str"`
		DeviceID     int64  `json:"device_id"`
		InstallID    int64  `json:"install_id"`
	}
	if err := json.Unmarshal(raw, &regResp); err != nil {
		return "", "", err
	}
	did = strings.TrimSpace(regResp.DeviceIDStr)
	if did == "" && regResp.DeviceID > 0 {
		did = strconv.FormatInt(regResp.DeviceID, 10)
	}
	if len(did) < 10 {
		return "", "", fmt.Errorf("invalid registered did: %q", did)
	}
	iid = strings.TrimSpace(regResp.InstallIDStr)
	if iid == "" && regResp.InstallID > 0 {
		iid = strconv.FormatInt(regResp.InstallID, 10)
	}

	// 对齐 DeviceService active service with https://api-normal.doubao.com/service/2/app_alert_check/
	if iid != "" {
		aq := url.Values{
			"aid":             {dbDesktopAid},
			"app_name":        {"Doubao"},
			"app_package":     {"com.bot.pc.doubao"},
			"version_code":    {dbVersionCode},
			"channel":         {"1001"},
			"os":              {"Windows"},
			"device_platform": {"windows"},
			"device_id":       {did},
			"iid":             {iid},
		}
		if areq, aerr := http.NewRequestWithContext(rctx, http.MethodGet, doubaoDeviceActiveURL+"?"+aq.Encode(), nil); aerr == nil {
			areq.Header.Set("User-Agent", dbDesktopUserAgent)
			if aresp, aerr := client.Do(areq); aerr == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(aresp.Body, 16<<10))
				aresp.Body.Close()
			}
		}
	}
	return did, iid, nil
}
