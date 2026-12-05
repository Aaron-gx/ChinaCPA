package trae

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	desktopAppID      = 787976
	desktopVerCode    = 3428
	deviceRegisterURL = "https://log.snssdk.com/service/2/desktop/device_register/"
	deviceActiveURL   = "https://log.snssdk.com/service/2/app_alert_check/"
)

// deviceProof v3 ExchangeToken（refresh_token 刷新）要求的设备私钥签名证明，
// 对齐 Trae CN 3.4.28 main.js EHe() 实现。
type deviceProof struct {
	Signature string `json:"Signature"`
	Timestamp int64  `json:"Timestamp"`
	Nonce     string `json:"Nonce"`
}

// generateDeviceKey creates an EC P-256 keypair for the "device proof" the v3
// code exchange requires. The public key is sent as a PEM SubjectPublicKeyInfo
// block (the shape the client sends as DeviceInfo.DevicePublicKey); the private
// key is stored in the credential so the public key can be re-derived later.
func generateDeviceKey() (privPEM, pubPEM string, err error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return "", "", err
	}
	privPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return "", "", err
	}
	pubPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	return privPEM, pubPEM, nil
}

func parseDeviceKey(privPEM string) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(privPEM))
	if block == nil {
		return nil, fmt.Errorf("device key: not PEM")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if ec, ok := key.(*ecdsa.PrivateKey); ok {
			return ec, nil
		}
	}
	if ec, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return ec, nil
	}
	return nil, fmt.Errorf("device key: not an EC private key")
}

// devicePublicKeyPEM returns the PEM public key for a stored private key.
func devicePublicKeyPEM(privPEM string) string {
	priv, err := parseDeviceKey(privPEM)
	if err != nil {
		return ""
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return ""
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// signDeviceProof 使用设备 EC P-256 私钥对 v3 刷新请求签名：
// payload = strings.Join([method, path, clientID, refreshToken, timestamp, nonce], "\n")
func signDeviceProof(method, path, clientID, refreshToken, privPEM string) (*deviceProof, error) {
	return signDeviceProofAt(method, path, clientID, refreshToken, privPEM, time.Now().Unix(), hex32())
}

func signDeviceProofAt(method, path, clientID, refreshToken, privPEM string, ts int64, nonce string) (*deviceProof, error) {
	priv, err := parseDeviceKey(privPEM)
	if err != nil {
		return nil, err
	}
	payload := strings.Join([]string{
		method,
		path,
		clientID,
		refreshToken,
		strconv.FormatInt(ts, 10),
		nonce,
	}, "\n")
	sum := sha256.Sum256([]byte(payload))
	sig, err := ecdsa.SignASN1(rand.Reader, priv, sum[:])
	if err != nil {
		return nil, err
	}
	return &deviceProof{
		Signature: base64.StdEncoding.EncodeToString(sig),
		Timestamp: ts,
		Nonce:     nonce,
	}, nil
}

// isValidRegisteredDeviceID 判断是否为字节设备中心下发的合法数值型 did。
func isValidRegisteredDeviceID(id string) bool {
	if len(id) < 10 || id == "0" {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	return true
}

// isLegacyHex32 判断是否为旧版随机生成的 32 位十六进制伪 device_id（签到会被 UG 风控静默丢弃）。
func isLegacyHex32(id string) bool {
	if len(id) != 32 {
		return false
	}
	hasAlpha := false
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
			hasAlpha = true
		default:
			return false
		}
	}
	// 32 位十进制纯数字概率极低但仍区分：设备中心 did 为 15~19 位
	_ = hasAlpha
	return true
}

func randomUUIDUpper() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return strings.ToUpper(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]))
}

// registerDesktopDevice 调用字节桌面端 ahaDeviceService 同源接口注册并激活真实 device_id（did）。
// 每个纳管账号独立注册一个真实 did，避免多账号共用同一 did 触发签到 did_checked_in 互斥。
func registerDesktopDevice(ctx context.Context, client *http.Client) (string, error) {
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	pcUUID := randomUUIDUpper()
	pcSerial := strings.ToUpper(hex16())
	aidStr := strconv.Itoa(desktopAppID)
	verCodeStr := strconv.Itoa(desktopVerCode)

	q := url.Values{
		"aid":             {aidStr},
		"channel":         {"stable"},
		"os":              {"Windows"},
		"os_version":      {"10.0.22631"},
		"device_platform": {"windows"},
		"version_code":    {verCodeStr},
		"pc_uuid":         {pcUUID},
		"pc_serial":       {pcSerial},
	}
	payload, _ := json.Marshal(map[string]any{
		"magic_tag": "ss_app_log",
		"header": map[string]any{
			"aid":             desktopAppID,
			"app_name":        "Trae CN",
			"version_code":    desktopVerCode,
			"app_version":     ideVersion,
			"channel":         "stable",
			"package":         "com.trae.app",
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
		},
		"_gen_time": time.Now().UnixMilli(),
	})

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, deviceRegisterURL+"?"+q.Encode(), bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("device_register http %d", resp.StatusCode)
	}

	var regResp struct {
		DeviceIDStr  string `json:"device_id_str"`
		InstallIDStr string `json:"install_id_str"`
		DeviceID     int64  `json:"device_id"`
		InstallID    int64  `json:"install_id"`
	}
	if err := json.Unmarshal(raw, &regResp); err != nil {
		return "", err
	}
	did := strings.TrimSpace(regResp.DeviceIDStr)
	if did == "" && regResp.DeviceID > 0 {
		did = strconv.FormatInt(regResp.DeviceID, 10)
	}
	if !isValidRegisteredDeviceID(did) {
		return "", fmt.Errorf("device_register invalid did: %q", did)
	}
	iid := strings.TrimSpace(regResp.InstallIDStr)
	if iid == "" && regResp.InstallID > 0 {
		iid = strconv.FormatInt(regResp.InstallID, 10)
	}

	// 激活设备（尽力而为，不阻塞主流程）
	if iid != "" {
		aq := url.Values{
			"aid":             {aidStr},
			"app_name":        {"trae"},
			"version_code":    {verCodeStr},
			"channel":         {"stable"},
			"os":              {"Windows"},
			"device_platform": {"windows"},
			"device_id":       {did},
			"iid":             {iid},
		}
		if areq, aerr := http.NewRequestWithContext(reqCtx, http.MethodGet, deviceActiveURL+"?"+aq.Encode(), nil); aerr == nil {
			if aresp, aerr := client.Do(areq); aerr == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(aresp.Body, 16<<10))
				aresp.Body.Close()
			}
		}
	}
	return did, nil
}
