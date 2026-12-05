package trae

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"chinacpa/internal/model"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestSoloToOpenAIStream 验证 SOLO SSE → OpenAI SSE 转换：
// output 增量 → chat.completion.chunk；token_usage → 带 usage 的块；done → finish + [DONE]。
func TestSoloToOpenAIStream(t *testing.T) {
	src := strings.Join([]string{
		"id:1",
		"event:metadata",
		`data:{"session_id":"s1"}`,
		"",
		"event:output",
		`data:{"response":"你好","reasoning_content":"思考"}`,
		"",
		"event:output",
		`data:{"response":"，世界"}`,
		"",
		"event:token_usage",
		`data:{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}`,
		"",
		"event:done",
		`data:{"finish_reason":"stop"}`,
		"",
	}, "\n")

	p := New()
	s := newSoloToOpenAIStream(io.NopCloser(strings.NewReader(src)), "u1", p, "glm-5.2")
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(s)
	out := buf.String()

	if !strings.Contains(out, `"content":"你好"`) {
		t.Errorf("缺少内容增量: %s", out)
	}
	if !strings.Contains(out, `"reasoning_content":"思考"`) {
		t.Errorf("缺少思考链增量: %s", out)
	}
	if !strings.Contains(out, `"prompt_tokens":10`) {
		t.Errorf("缺少 usage 块: %s", out)
	}
	if !strings.Contains(out, `"finish_reason":"stop"`) {
		t.Errorf("缺少 finish_reason: %s", out)
	}
	if !strings.Contains(out, "data: [DONE]") {
		t.Errorf("缺少 [DONE]: %s", out)
	}
	// 每个事件块都必须是合法 OpenAI chunk
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") || line == "data: [DONE]" {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data:")), &chunk); err != nil {
			t.Fatalf("非法 chunk JSON %q: %v", line, err)
		}
		if chunk["object"] != "chat.completion.chunk" {
			t.Fatalf("object 字段错误: %v", chunk["object"])
		}
	}
}

// TestAggregateSolo 非流式聚合：内容拼接 + usage。
func TestAggregateSolo(t *testing.T) {
	src := strings.Join([]string{
		"event:output",
		`data:{"response":"A"}`,
		"event:output",
		`data:{"response":"B"}`,
		"event:token_usage",
		`data:{"prompt_tokens":7,"completion_tokens":3}`,
		"event:done",
		`data:{"finish_reason":"stop"}`,
	}, "\n")
	p := New()
	raw, err := aggregateSolo(strings.NewReader(src), "u1", p, "glm-5.2")
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(resp.Choices) != 1 || resp.Choices[0].Message.Content != "AB" {
		t.Fatalf("内容聚合错误: %s", raw)
	}
	if resp.Usage.PromptTokens != 7 || resp.Usage.TotalTokens != 10 {
		t.Fatalf("usage 聚合错误: %+v", resp.Usage)
	}
}

// TestPrepareBody OpenAI → SOLO 请求体转换。
func TestPrepareBody(t *testing.T) {
	in := `{"model":"glm-5.2","stream":false,"messages":[{"role":"system","content":"stable"},{"role":"user","content":"hi"}]}`
	out := prepareBody([]byte(in), "glm-5.2", fallbackScene)
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if obj["function"] != fallbackScene {
		t.Errorf("function 字段错误: %v", obj["function"])
	}
	if obj["stream"] != true {
		t.Errorf("stream 必须强制 true: %v", obj["stream"])
	}
	if obj["config_name"] != "glm-5.2" {
		t.Errorf("config_name 错误: %v", obj["config_name"])
	}
	msgs := obj["messages"].([]any)
	system := msgs[0].(map[string]any)
	systemContent := system["content"].([]any)[0].(map[string]any)
	cacheControl := systemContent["cache_control"].(map[string]any)
	if cacheControl["type"] != "ephemeral" {
		t.Errorf("应为稳定系统提示添加 ephemeral 缓存断点: %v", systemContent["cache_control"])
	}
	m := msgs[1].(map[string]any)
	content, ok := m["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("content 应转为数组: %v", m["content"])
	}
	if content[0].(map[string]any)["text"] != "hi" {
		t.Fatalf("content 文本错误: %v", content)
	}
}

func TestPrepareBodyPreservesExplicitCacheControl(t *testing.T) {
	in := `{"messages":[{"role":"system","content":[{"type":"text","text":"prompt","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`
	var body map[string]any
	if err := json.Unmarshal(prepareBody([]byte(in), "glm-5.2", primaryScene), &body); err != nil {
		t.Fatal(err)
	}
	part := body["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	cache := part["cache_control"].(map[string]any)
	if cache["ttl"] != "1h" {
		t.Fatalf("explicit cache control 被覆盖: %v", cache)
	}
}

func TestCheckinUsesTraeIDERequestAndVerifiesClaim(t *testing.T) {
	var paths []string
	provider := New()
	provider.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		if req.Header.Get("Authorization") != "Cloud-IDE-JWT access" ||
			req.Header.Get("X-Device-Id") != "device" ||
			req.Header.Get("X-Device-Type") != "windows" {
			t.Errorf("签到请求缺少 Trae IDE 头: %v", req.Header)
		}
		raw, _ := io.ReadAll(req.Body)
		if string(raw) != `{"req_source":1}` {
			t.Errorf("签到请求没有包含 Windows Trae 的 req_source: %s", raw)
		}
		responseBody := `{"code":0,"enable":true,"checked_in":false,"credits":100,"extra_credits":100}`
		if strings.HasSuffix(req.URL.Path, "/claim") {
			responseBody = `{"code":0}`
		} else if len(paths) > 1 {
			responseBody = `{"code":0,"enable":true,"checked_in":true,"credits":100,"extra_credits":100}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(responseBody)), Header: make(http.Header), Request: req}, nil
	})

	result, err := provider.Checkin(context.Background(), &model.Account{UID: "u1", AccessToken: "access", DeviceID: "device"})
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	// extra_credits=100 为「升级会员每日多领 100 积分」展示项，免费号实得应为 credits=100
	if !result.OK || result.CreditsEarned != 100 {
		t.Fatalf("签到奖励或确认状态错误: %+v", result)
	}
	want := []string{epCheckinStatus, epCheckinClaim, epCheckinStatus}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("状态/领取/回查顺序错误: %v", paths)
	}
}

func TestMarkCachePrefixOnlyMarksStableSystemText(t *testing.T) {
	obj := map[string]any{"tools": []any{map[string]any{"type": "function"}}, "messages": []any{
		map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": "instructions"}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "request"}}},
	}}
	markCachePrefix(obj)
	got := obj["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["cache_control"].(map[string]string)
	if got["type"] != "ephemeral" {
		t.Fatalf("稳定系统提示缺少缓存断点: %v", got)
	}
	if got := obj["messages"].([]any)[1].(map[string]any)["content"].([]any)[0].(map[string]any)["cache_control"]; got != nil {
		t.Fatalf("用户消息不应被单独设置为缓存前缀: %v", got)
	}
}

func TestCheckinReportsAlreadySignedAndInvalidClaim(t *testing.T) {
	for _, tt := range []struct {
		name                string
		responses           []string
		wantOK, wantAlready bool
	}{
		{name: "already signed", responses: []string{`{"code":0,"enable":true,"checked_in":false,"did_checked_in":true}`}, wantOK: true, wantAlready: true},
		{name: "rejected claim", responses: []string{`{"code":0,"enable":true,"checked_in":false}`, `{"code":4001,"message":"try again"}`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			index := 0
			p := New()
			p.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if index >= len(tt.responses) {
					t.Fatal("unexpected upstream request")
				}
				responseBody := tt.responses[index]
				index++
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(responseBody)), Header: make(http.Header), Request: req}, nil
			})
			result, err := p.Checkin(context.Background(), &model.Account{UID: "u1", AccessToken: "access"})
			if tt.wantOK {
				if err != nil || !result.OK || result.Already != tt.wantAlready {
					t.Fatalf("已签到状态识别失败: result=%+v err=%v", result, err)
				}
				return
			}
			if err == nil || index != 2 {
				t.Fatalf("无效的领取响应应返回错误: result=%+v err=%v requests=%d", result, err, index)
			}
		})
	}
}

// TestBuildLoginURL 登录 URL 关键参数（含 Trae CN 3.4.28 豆包通行证入口）。
func TestBuildLoginURL(t *testing.T) {
	u := buildLoginURL("m123", "d456", normalizeCallbackBase("http://localhost:8318")+"/authorize", "trace123", "verifier-abc")
	for _, want := range []string{
		"auth_callback_url=http%3A%2F%2F127.0.0.1%3A8318%2Fauthorize",
		"machine_id=m123",
		"device_id=d456",
		"client_id=" + clientID,
		"code_challenge=",
		"login_trace_id=trace123",
		"doubao_passport=1",
		"loginScope=toc",
		"x_app_version=" + ideVersion,
		"plugin_version=" + pluginVersion,
	} {
		if !strings.Contains(u, want) {
			t.Errorf("URL 缺少 %s: %s", want, u)
		}
	}
	if !strings.Contains(u, "doubao_passport=1") {
		t.Errorf("默认模式缺少 doubao_passport=1: %s", u)
	}
	legacy := buildLoginURLWithMode("m123", "d456", normalizeCallbackBase("http://localhost:8318")+"/authorize", "trace123", "verifier-abc", "legacy")
	if strings.Contains(legacy, "doubao_passport") || strings.Contains(legacy, "loginScope=") {
		t.Errorf("legacy 模式不应携带豆包通行证参数: %s", legacy)
	}
}

func TestSignDeviceProofAndV3Refresh(t *testing.T) {
	privPEM, _, err := generateDeviceKey()
	if err != nil {
		t.Fatalf("generateDeviceKey: %v", err)
	}
	priv, err := parseDeviceKey(privPEM)
	if err != nil {
		t.Fatalf("parseDeviceKey: %v", err)
	}

	p := New()
	p.deviceRegistrar = func(context.Context) (string, error) {
		return "2817412482468844", nil
	}
	var gotPath, gotCloudideHeader string
	var gotBody struct {
		ClientID     string         `json:"ClientID"`
		ClientSecret string         `json:"ClientSecret"`
		RefreshToken string         `json:"RefreshToken"`
		IDEVersion   string         `json:"IDEVersion"`
		DeviceInfo   map[string]any `json:"DeviceInfo"`
		DeviceProof  deviceProof    `json:"DeviceProof"`
	}
	p.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotPath = req.URL.String()
		gotCloudideHeader = req.Header.Get("x-cloudide-token")
		raw, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Fatalf("unmarshal request: %v", err)
		}
		resp := `{"Result":{"Token":"new-jwt","RefreshToken":"new-rt","TokenExpireDuration":3600}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(resp)), Header: make(http.Header), Request: req}, nil
	})

	legacyHexDevice := "0123456789abcdef0123456789abcdef"
	acct := &model.Account{
		Provider:         "trae",
		UID:              "u1",
		AccessToken:      "old-jwt",
		RefreshToken:     "rt-123",
		ExpiresAt:        1, // 已过期，触发刷新
		MachineID:        "machine-64",
		DeviceID:         legacyHexDevice,
		DevicePrivateKey: privPEM,
		RefreshClientID:  clientID,
	}
	changed, err := p.RefreshToken(context.Background(), acct)
	if err != nil || !changed {
		t.Fatalf("RefreshToken failed: changed=%v err=%v", changed, err)
	}
	if gotPath != ugHost+epExchangeCode {
		t.Fatalf("v3 refresh URL 错误: got %s, want %s", gotPath, ugHost+epExchangeCode)
	}
	if gotCloudideHeader != "old-jwt" {
		t.Fatalf("缺少 x-cloudide-token: %q", gotCloudideHeader)
	}
	if gotBody.DeviceInfo["DeviceID"] != legacyHexDevice {
		t.Fatalf("OAuth DeviceInfo.DeviceID 不应破坏历史密钥绑定: %v", gotBody.DeviceInfo["DeviceID"])
	}
	if acct.UgDeviceID != "2817412482468844" {
		t.Fatalf("应为旧 32hex 账号自动补齐 UgDeviceID: %q", acct.UgDeviceID)
	}
	if pub, _ := gotBody.DeviceInfo["DevicePublicKey"].(string); !strings.Contains(pub, "BEGIN PUBLIC KEY") {
		t.Fatalf("缺少 DevicePublicKey: %q", pub)
	}
	// 验证 ECDSA P-256 签名本身与 Trae CN EHe() 规范严格一致
	sigBytes, err := base64.StdEncoding.DecodeString(gotBody.DeviceProof.Signature)
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	expectedPayload := strings.Join([]string{
		"POST",
		epExchangeCode,
		clientID,
		"rt-123",
		strconv.FormatInt(gotBody.DeviceProof.Timestamp, 10),
		gotBody.DeviceProof.Nonce,
	}, "\n")
	sum := sha256.Sum256([]byte(expectedPayload))
	if !ecdsa.VerifyASN1(&priv.PublicKey, sum[:], sigBytes) {
		t.Fatalf("ECDSA DeviceProof 验签失败，payload=%q", expectedPayload)
	}
	if acct.AccessToken != "new-jwt" || acct.RefreshToken != "new-rt" {
		t.Fatalf("令牌未更新: %+v", acct)
	}
}

func TestLegacyHex32DeviceIDAutoUpgradesForCheckinAndNestedData(t *testing.T) {
	p := New()
	p.deviceRegistrar = func(context.Context) (string, error) {
		return "1281348327769331", nil
	}
	step := 0
	var seenDeviceIDs []string
	p.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		seenDeviceIDs = append(seenDeviceIDs, req.Header.Get("X-Device-Id"))
		step++
		switch step {
		case 1:
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"enable":true,"checked_in":false,"credits":100}}`)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		case 2:
			// claim 空响应体（Sve(t) 兼容场景）
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(``)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"enable":true,"checked_in":true,"credits":100}`)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}
	})

	acct := &model.Account{
		Provider:    "trae",
		UID:         "u1",
		AccessToken: "jwt",
		DeviceID:    "abcdef0123456789abcdef0123456789",
	}
	res, err := p.Checkin(context.Background(), acct)
	if err != nil {
		t.Fatalf("Checkin err: %v", err)
	}
	if !res.OK || res.CreditsEarned != 100 {
		t.Fatalf("unexpected checkin result: %+v", res)
	}
	for _, did := range seenDeviceIDs {
		if did != "1281348327769331" {
			t.Fatalf("签到请求未携带升级后的真实注册 did: got %q", did)
		}
	}
}

func TestQuotaParsesDoubaoFusedBalanceSummary(t *testing.T) {
	p := New()
	p.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		if string(raw) != `{"require_usage":true,"req_source":1}` {
			t.Errorf("Quota 请求体应携带 require_usage 与 req_source: %s", raw)
		}
		resp := `{
			"code": 0,
			"is_credits_billing": true,
			"total_balance": 1880,
			"balance_summary": [
				{"source": 1, "total_balance": 1880},
				{"source": 2, "total_balance": 0}
			],
			"user_entitlement_pack_list": [
				{"entitlement_base_info": {"quota": {"credits_limit": 2000}}, "usage": {"credits_amount": 120}}
			]
		}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(resp)), Header: make(http.Header), Request: req}, nil
	})
	q, err := p.Quota(context.Background(), &model.Account{UID: "u1", AccessToken: "jwt", DeviceID: "2817412482468844"})
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if q.Remaining != 1880 || q.Used != 120 || q.Limit != 2000 {
		t.Fatalf("融合积分解析错误: %+v", q)
	}
	if q.Detail["source"] != "balance_summary" {
		t.Fatalf("detail.source 错误: %+v", q.Detail)
	}
}

func TestGetUserInfoParsesUIDFusionAndScreenName(t *testing.T) {
	p := New()
	p.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		if !strings.Contains(string(raw), `"GetUIDFusionInfo":true`) {
			t.Errorf("GetUserInfo 未传 GetUIDFusionInfo: %s", raw)
		}
		resp := `{"Result":{"UserID":"999999","ScreenName":"仁王祭司","UIDFusionInfo":{"OldUID":"888888","BusinessUID":"999999","NewUID":"999999","BusinessStatus":1}}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(resp)), Header: make(http.Header), Request: req}, nil
	})
	uid, nick, _, err := p.getUserInfo(context.Background(), &model.Account{AccessToken: "jwt"})
	if err != nil {
		t.Fatalf("getUserInfo: %v", err)
	}
	if uid != "888888" || nick != "仁王祭司" {
		t.Fatalf("融合用户信息提取错误: uid=%q nick=%q", uid, nick)
	}
}

// TestSumPacks 权益包汇总：credits_limit<=0 的包（仅功能开关）必须跳过，
// 否则会把无数值的包算进 limit 分母。
func TestSumPacks(t *testing.T) {
	mk := func(limit int64, used float64) entPack {
		var p entPack
		p.EntitlementBaseInfo.Quota.CreditsLimit = limit
		p.Usage.CreditsAmount = used
		return p
	}
	list := []entPack{
		mk(100, 0),     // 签到奖励 100/100
		mk(500, 500),   // 每月登录赠送 0/500（已用完）
		mk(2000, 2000), // 新用户福利 0/2000（已用完）
		mk(0, 0),       // 纯功能开关包：无数值，跳过
	}
	remain, limit, used, packs := sumPacks(list)
	if packs != 3 {
		t.Errorf("应只计 3 个数值包，得 %d", packs)
	}
	if limit != 2600 || used != 2500 || remain != 100 {
		t.Errorf("汇总错误: limit=%d used=%d remain=%d，期望 2600/2500/100", limit, used, remain)
	}
	// 全为开关包时 packs=0，调用方才会回落签到池
	_, _, _, p0 := sumPacks([]entPack{mk(0, 0)})
	if p0 != 0 {
		t.Errorf("无数值包时 packs 应为 0，得 %d", p0)
	}
}
