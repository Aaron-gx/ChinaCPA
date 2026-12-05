package doubao

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"chinacpa/internal/model"
	"chinacpa/internal/provider"
)

func TestCheckinClaimsEligibleDesktopCampaignAndConfirmsResult(t *testing.T) {
	const scene = "g_1229d8e3a1becc5ab073ebf150db7104"
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost || r.URL.Query().Get("aid") != dbAid {
			t.Errorf("豆包活动请求头/参数错误: %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Cookie") != "sessionid=test; s_v_web_id=verify_test" {
			t.Errorf("未传入账号 Cookie")
		}
		switch r.URL.Path {
		case doubaoLandingPath:
			var body struct {
				Target string         `json:"target_card_group_id"`
				Badge  map[string]int `json:"badge_counts"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("landing 请求体无效: %v", err)
			}
			if body.Target != scene || body.Badge["incentive"] != 1 {
				t.Errorf("landing 活动参数错误: %+v", body)
			}
			_, _ = io.WriteString(w, `{"code":200,"data":{"chosen_type":2,"extra_params":{"scene":"`+scene+`"},"complete_page_info":{"title":"今日签到领 200 额度","buttons":[{"interaction_type":2}]}}}`)
		case doubaoCheckinPath:
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("checkin 请求体无效: %v", err)
			}
			if body["scene"] != scene {
				t.Errorf("签到 scene=%q, want %q", body["scene"], scene)
			}
			_, _ = io.WriteString(w, `{"code":200,"data":{"checked_in":true,"credits":200}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	p := New(50, 10)
	p.apiOrigin = server.URL
	p.http = server.Client()
	result, err := p.Checkin(context.Background(), &model.Account{
		UID: "test-user", WebCookie: "sessionid=test; s_v_web_id=verify_test",
	})
	if err != nil {
		t.Fatalf("签到失败: %v", err)
	}
	if !result.OK || result.Already || result.CreditsEarned != 200 || calls != 2 {
		t.Fatalf("签到结果或请求次数错误: result=%+v calls=%d", result, calls)
	}
}

func TestCheckinSkipsUnavailableAndAlreadyClaimedCampaigns(t *testing.T) {
	for _, tt := range []struct {
		name      string
		body      string
		wantOK    bool
		wantInfo  bool
		wantCalls int
	}{
		{name: "no active landing", body: `{"code":0,"data":{"chosen_type":0}}`, wantInfo: true, wantCalls: 1},
		{name: "already checked", body: `{"code":200,"data":{"checked_in":true,"credits":200}}`, wantOK: true, wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			p := New(50, 10)
			p.apiOrigin, p.http = server.URL, server.Client()
			result, err := p.Checkin(context.Background(), &model.Account{UID: "test-user", WebCookie: "sessionid=s; s_v_web_id=fp"})
			if err != nil {
				t.Fatalf("签到查询失败: %v", err)
			}
			if result.OK != tt.wantOK || result.Info != tt.wantInfo || calls != tt.wantCalls {
				t.Fatalf("结果错误: result=%+v calls=%d", result, calls)
			}
		})
	}
}

func TestCheckinDoesNotReportSuccessWhenClaimIsUnconfirmed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case doubaoLandingPath:
			_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":2,"extra_params":{"scene":"g_test"},"complete_page_info":{"buttons":[{"interaction_type":2}]}}}`)
		case doubaoCheckinPath:
			_, _ = io.WriteString(w, `{"code":0,"data":{"checked_in":false}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p := New(50, 10)
	p.apiOrigin, p.http = server.URL, server.Client()
	result, err := p.Checkin(context.Background(), &model.Account{UID: "test-user", WebCookie: "sessionid=s; s_v_web_id=fp"})
	if err != nil || result.OK || result.Already || result.Info {
		t.Fatalf("未确认的领取不可当成成功/说明状态: result=%+v err=%v", result, err)
	}
}

func TestCheckinRequiresCheckedInInsideData(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == doubaoLandingPath {
			_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":2,"extra_params":{"campaign_group_code":"g_test"},"complete_page_info":{"buttons":[{"interaction_type":2}]}}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"checked_in":false,"other":{"checked_in":true}}}`)
	}))
	defer server.Close()
	p := New(50, 10)
	p.apiOrigin, p.http = server.URL, server.Client()
	result, err := p.Checkin(context.Background(), &model.Account{UID: "test-user", WebCookie: "sessionid=s; s_v_web_id=fp"})
	if err != nil || result.OK || result.Already {
		t.Fatalf("data 以外的 checked_in 不可确认为成功: result=%+v err=%v", result, err)
	}
}

func TestCheckinCampaignErrorsAreReturned(t *testing.T) {
	for _, tc := range []struct {
		body string
		kind provider.ErrKind
	}{
		{body: `{"code":710012001,"msg":"登录已过期"}`, kind: provider.ErrAuth},
		{body: `{"code":500,"msg":"活动服务错误"}`, kind: provider.ErrUpstream},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, tc.body)
		}))
		p := New(50, 10)
		p.apiOrigin, p.http = server.URL, server.Client()
		_, err := p.Checkin(context.Background(), &model.Account{UID: "test-user", WebCookie: "sessionid=s; s_v_web_id=fp"})
		server.Close()
		if pe, ok := err.(*provider.Error); !ok || pe.Kind != tc.kind {
			t.Errorf("响应错误分类不正确，want %v, got %T %v", tc.kind, err, err)
		}
	}
}

func TestParseSseAck(t *testing.T) {
	ok := "event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"c1\",\"section_id\":\"s1\"},\"query_list\":[{\"question_id\":\"q1\"}]}\n\n"
	ack, err := parseSseAck(ok)
	if err != nil {
		t.Fatalf("SSE_ACK 解析失败: %v", err)
	}
	if ack.ConversationID != "c1" || ack.SectionID != "s1" || ack.QuestionID != "q1" {
		t.Fatalf("字段解析错误: %+v", ack)
	}

	if _, err := parseSseAck("event: STREAM_ERROR\ndata: {\"code\":1}\n\n"); err == nil {
		t.Fatal("STREAM_ERROR 应报错")
	}
	if _, err := parseSseAck("event: other\ndata: {}\n\n"); err == nil {
		t.Fatal("缺少 SSE_ACK 应报错")
	}
	// CRLF 容错
	ack, err = parseSseAck(strings.ReplaceAll(ok, "\n", "\r\n"))
	if err != nil || ack.ConversationID != "c1" {
		t.Fatalf("CRLF 容错失败: %v %+v", err, ack)
	}
}

func chainResp(t *testing.T, raw string) *chainResponse {
	t.Helper()
	var cr chainResponse
	if err := json.Unmarshal([]byte(raw), &cr); err != nil {
		t.Fatalf("chain 响应解析失败: %v", err)
	}
	return &cr
}

func TestParseConversationText(t *testing.T) {
	cr := chainResp(t, `{"downlink_body":{"pull_singe_chain_downlink_body":{"messages":[
		{"user_type":1,"index_in_conv":1,"content_block":[{"block_type":10000,"content":{"text_block":{"text":"生成图片：猫"}}}]},
		{"user_type":2,"index_in_conv":2,"content_block":[{"block_type":10000,"content":{"text_block":{"text":"第一版"}}}]},
		{"user_type":2,"index_in_conv":4,"content_block":[{"block_type":10000,"content":{"text_block":{"text":"最终版回复"}}}]}
	]}}}`)
	if got := parseConversationText(cr); got != "最终版回复" {
		t.Fatalf("应取最新助手文本，得到 %q", got)
	}
}

func TestParseCreationResult(t *testing.T) {
	// 图片产物（两条消息、三个 creation）
	imgJSON := `{"downlink_body":{"pull_singe_chain_downlink_body":{"messages":[
		{"user_type":2,"content_block":[
			{"block_type":10000,"content":{"creation_block":{"creations":[
				{"id":"r1","image":{"url":"https://img/1.png","width":1024,"height":1024}},
				{"id":"r2","image":{"url":"https://img/2.png"}}
			]}}}
		]},
		{"user_type":2,"content_block":[
			{"block_type":10000,"content":{"creation_block":{"creations":[
				{"id":"r3","image":{"url":"https://img/3.png"}}
			]}}}
		]}
	]}}}`
	c := parseCreationResult(chainResp(t, imgJSON))
	if c == nil || len(c.ImageURLs) != 3 || c.ImageURLs[0] != "https://img/1.png" {
		t.Fatalf("图片产物解析错误: %+v", c)
	}

	// 视频产物（status=3 就绪）
	vidJSON := `{"downlink_body":{"pull_singe_chain_downlink_body":{"messages":[
		{"user_type":2,"content_block":[
			{"block_type":10000,"content":{"creation_block":{"creations":[
				{"id":"v1","video":{"vid":"vid001","status":3,"download_url":"https://v/1.mp4","cover":{"image_thumb":{"url":"https://v/1.jpg"}}}}
			]}}}
		]}
	]}}}`
	c = parseCreationResult(chainResp(t, vidJSON))
	if c == nil || !c.IsVideo || c.VID != "vid001" || c.PlayURL != "https://v/1.mp4" || c.CoverURL != "https://v/1.jpg" {
		t.Fatalf("视频产物解析错误: %+v", c)
	}

	// 视频 status<3：未就绪，不应返回
	pendingJSON := `{"downlink_body":{"pull_singe_chain_downlink_body":{"messages":[
		{"user_type":2,"content_block":[
			{"block_type":10000,"content":{"creation_block":{"creations":[
				{"id":"v2","video":{"vid":"vid002","status":2,"download_url":""}}
			]}}}
		]}
	]}}}`
	if c := parseCreationResult(chainResp(t, pendingJSON)); c != nil {
		t.Fatalf("未就绪视频不应返回: %+v", c)
	}
}

func TestReadClarifyState(t *testing.T) {
	cr := chainResp(t, `{"downlink_body":{"pull_singe_chain_downlink_body":{"messages":[
		{"user_type":2,"index_in_conv":2,"ext":{"is_creation_clarifying":"1"},"content_block":[{"block_type":10000,"content":{"text_block":{"text":"请确认参数"}}}]}
	]}}}`)
	if !readClarifyState(cr) {
		t.Fatal("应识别确认轮标记")
	}
	cr = chainResp(t, `{"downlink_body":{"pull_singe_chain_downlink_body":{"messages":[
		{"user_type":2,"index_in_conv":2,"ext":{"is_creation_clarifying":"0"},"content_block":[{"block_type":10000,"content":{"text_block":{"text":"生成中"}}}]}
	]}}}`)
	if readClarifyState(cr) {
		t.Fatal("非确认轮不应误报")
	}
}

func TestResolveModel(t *testing.T) {
	cases := []struct {
		in   string
		kind modelKind
		want string
	}{
		{"seedream-5.0-flash", modelImage, "Seedream 5.0 Flash"},
		{"Seedream 5.0 Flash", modelImage, "Seedream 5.0 Flash"},
		{"seedream_5_0_pro", modelImage, "Seedream 5.0 Pro"},
		{"seedream-4.5", modelImage, "Seedream 4.5"},
		{"seedance-2.5", modelVideo, "seedance_v2.5"},
		{"seedance_v2.0_std", modelVideo, "seedance_v2.0_std"},
		{"seedance-2.0", modelVideo, "seedance_v2.0"},
		{"seedance-1.0", modelVideo, "ic_mini"},
		{"doubao-chat", modelText, ""},
		{"随便什么", modelText, ""},
	}
	for _, c := range cases {
		got := resolveModel(c.in)
		if got.Kind != c.kind || got.Upstream != c.want {
			t.Errorf("resolveModel(%q) = %+v，期望 kind=%d upstream=%q", c.in, got, c.kind, c.want)
		}
	}
}

func TestSizeToRatio(t *testing.T) {
	cases := map[string]string{
		"1024x1024": "1:1",
		"2048X2048": "1:1",
		"1280x720":  "16:9",
		"720x1280":  "9:16",
		"1024x768":  "4:3",
		"":          "1:1",
		"adaptive":  "1:1",
	}
	for in, want := range cases {
		if got := sizeToRatio(in); got != want {
			t.Errorf("sizeToRatio(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestPickCleanestVideoUrl(t *testing.T) {
	watermarked := "https://v/a.mp4?lr=watermark"
	clean := "https://v/b.mp4?lr=tos-unwatermark"
	original := "https://v/c.mp4"
	got := pickCleanestVideoUrl([]string{watermarked, original, clean})
	if got != clean {
		t.Fatalf("应选无水印地址，得到 %q", got)
	}
	got = pickCleanestVideoUrl([]string{watermarked, original})
	if got != original {
		t.Fatalf("无 unwatermark 时应选无 lr 参数的原片，得到 %q", got)
	}
}

func TestHitFailKeyword(t *testing.T) {
	if kw, quota := hitFailKeyword("抱歉，免费次数用完啦"); kw == "" || !quota {
		t.Fatalf("额度关键词应命中且归类 quota: %q %v", kw, quota)
	}
	if kw, quota := hitFailKeyword("生成失败：内容不合规"); kw == "" || quota {
		t.Fatalf("普通失败应命中且不归类 quota: %q %v", kw, quota)
	}
	if kw, _ := hitFailKeyword("视频生成中"); kw != "" {
		t.Fatalf("正常文本不应命中: %q", kw)
	}
}

func TestBuildImageAbility(t *testing.T) {
	ab := buildImageAbility("Seedream 5.0 Flash", "16:9", "一只猫")
	raw, _ := json.Marshal(ab)
	s := string(raw)
	if !strings.Contains(s, `"ability_type":3`) {
		t.Fatalf("外层 ability_type 应为 3: %s", s)
	}
	var outer struct {
		AbilityType  int    `json:"ability_type"`
		AbilityParam string `json:"ability_param"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		t.Fatal(err)
	}
	var inner struct {
		AbilityParam struct {
			Model string `json:"model"`
			Ratio string `json:"ratio"`
		} `json:"ability_param"`
		AbilityType int `json:"ability_type"`
	}
	if err := json.Unmarshal([]byte(outer.AbilityParam), &inner); err != nil {
		t.Fatalf("内层 ability_param 应为 JSON: %v", err)
	}
	if inner.AbilityType != 1 || inner.AbilityParam.Model != "Seedream 5.0 Flash" || inner.AbilityParam.Ratio != "16:9" {
		t.Fatalf("内层结构错误: %+v", inner)
	}
}

func TestChainBodyShape(t *testing.T) {
	raw, _ := json.Marshal(chainBody("conv1"))
	s := string(raw)
	for _, want := range []string{`"cmd":3100`, "pull_singe_chain_uplink_body", `"conversation_id":"conv1"`, `"channel":2`} {
		if !strings.Contains(s, want) {
			t.Errorf("chainBody 缺少 %q: %s", want, s)
		}
	}
}

func TestCookieValue(t *testing.T) {
	cookie := "ttwid=abc; s_v_web_id=verify_xxx; sessionid=SID123"
	if got := cookieValue(cookie, "s_v_web_id"); got != "verify_xxx" {
		t.Fatalf("s_v_web_id 提取错误: %q", got)
	}
	if got := cookieValue(cookie, "sessionid"); got != "SID123" {
		t.Fatalf("sessionid 提取错误: %q", got)
	}
	if got := cookieValue(cookie, "missing"); got != "" {
		t.Fatalf("不存在字段应返回空: %q", got)
	}
}

func TestDailyCounters(t *testing.T) {
	uid := "test-uid"
	c := usageToday(uid)
	if c.images != 0 || c.videos != 0 || c.chats != 0 {
		t.Fatalf("初始计数应为 0: %+v", c)
	}
	countChat(uid)
	countImages(uid, "seedream-5.0-flash", 4)
	countVideos(uid, "seedance-2.5")
	c = usageToday(uid)
	if c.chats != 1 || c.images != 4 || c.videos != 1 {
		t.Fatalf("计数错误: %+v", c)
	}
	if c.byModel["seedream-5.0-flash"] != 4 || c.byModel["seedance-2.5"] != 1 {
		t.Fatalf("按模型明细错误: %v", c.byModel)
	}
}

func TestCheckQuota(t *testing.T) {
	uid := "quota-uid"
	p := New(2, 1) // 图片 2 张/日，视频 1 条/日
	if err := p.checkQuota(uid, "image"); err != nil {
		t.Fatalf("未达上限不应报错: %v", err)
	}
	countImages(uid, "seedream-5.0-flash", 2)
	if err := p.checkQuota(uid, "image"); err == nil {
		t.Fatal("图片达上限应返回 ErrQuota")
	}
	if err := p.checkQuota(uid, "video"); err != nil {
		t.Fatalf("视频未达上限不应报错: %v", err)
	}
	countVideos(uid, "seedance-2.5")
	if err := p.checkQuota(uid, "video"); err == nil {
		t.Fatal("视频达上限应返回 ErrQuota")
	}
	// 明细结构
	detail := p.buildQuotaDetail(uid)
	if detail["images_used_today"].(int64) != 2 || detail["videos_used_today"].(int64) != 1 {
		t.Fatalf("明细错误: %v", detail)
	}
	byModel := detail["by_model"].(map[string]int64)
	if byModel["seedream-5.0-flash"] != 2 || byModel["seedance-2.5"] != 1 {
		t.Fatalf("按模型明细错误: %v", byModel)
	}
}

// TestCounterPersistence 计数器跨重启恢复（SetCounterPersistence + RestoreAccountCounters）。
func TestCounterPersistence(t *testing.T) {
	// 模拟 store：内存 map
	saved := map[string]CounterSnapshot{}
	SetCounterPersistence(
		func(uid string, c CounterSnapshot) { saved[uid] = c },
		func(uid string) (CounterSnapshot, bool) { c, ok := saved[uid]; return c, ok },
	)
	defer SetCounterPersistence(nil, nil)

	countImages("u1", "seedream", 3)
	countVideos("u1", "seedance")
	countChat("u1")

	// 模拟重启：清空内存计数，再从快照恢复
	qmu.Lock()
	qcounters = map[string]*dbDayCounter{}
	qmu.Unlock()

	RestoreAccountCounters("u1")
	c := usageToday("u1")
	if c.images != 3 || c.videos != 1 || c.chats != 1 {
		t.Fatalf("重启恢复失败: images=%d videos=%d chats=%d", c.images, c.videos, c.chats)
	}
}

// TestClassifyJSONErrorBody 上游 HTTP 200 + JSON 错误体（登录失效/风控）的归类。
func TestClassifyJSONErrorBody(t *testing.T) {
	// 登录失效码 → ErrAuth
	err := classifyJSONErrorBody(`{"code":710012001,"msg":"登录已过期，请重新登录","message":"login invalid"}`)
	if err == nil || err.Kind != provider.ErrAuth {
		t.Fatalf("登录过期应归 ErrAuth，实际 %+v", err)
	}
	// 风控限流码 → ErrRate（短冷却、不罚号）
	for _, code := range []int64{710022002, 710022004} {
		err = classifyJSONErrorBody(`{"code":` + itoa(code) + `,"msg":"请求过于频繁"}`)
		if err == nil || err.Kind != provider.ErrRate {
			t.Fatalf("风控码 %d 应归 ErrRate，实际 %+v", code, err)
		}
	}
	// 其它错误码 → ErrUpstream
	err = classifyJSONErrorBody(`{"code":50000,"msg":"内部错误"}`)
	if err == nil || err.Kind != provider.ErrUpstream {
		t.Fatalf("普通错误应归 ErrUpstream，实际 %+v", err)
	}
	// 正常 SSE 文本 → nil（不误判）
	if e := classifyJSONErrorBody("event: SSE_ACK\ndata: {\"x\":1}\n\n"); e != nil {
		t.Fatalf("SSE 文本不应判错: %v", e)
	}
	// 正常 JSON（无 code/msg）→ nil
	if e := classifyJSONErrorBody(`{"ack_client_meta":{"conversation_id":"c"}}`); e != nil {
		t.Fatalf("正常 JSON 应答不应判错: %v", e)
	}
}

// TestParseSseAckAuthBody 登录失效体经 parseSseAck 归类为 ErrAuth。
func TestParseSseAckAuthBody(t *testing.T) {
	_, err := parseSseAck(`{"code":710012001,"msg":"登录已过期，请重新登录"}`)
	if err == nil {
		t.Fatal("应报错")
	}
	if pe, ok := err.(*provider.Error); !ok || pe.Kind != provider.ErrAuth {
		t.Fatalf("应归 ErrAuth，实际 %T %v", err, err)
	}
}

// TestResolveModelText 文本模型表：菜单反带的三元组与回落行为。
func TestResolveModelText(t *testing.T) {
	cases := []struct {
		in           string
		key          string
		agentMode    int
		deepThink    int
		expectPublic string
	}{
		{"doubao-fast", "0", 2, 0, "doubao-fast"},
		{"doubao-chat", "0", 2, 0, "doubao-chat"}, // 向后兼容别名
		{"doubao-expert", "3", 2, 3, "doubao-expert"},
		{"doubao-2.1-lite", "seed-lite-7b", 1, 10001, "doubao-2.1-lite"},
		{"doubao-2.1-pro", "5", 1, 5, "doubao-2.1-pro"},
		{"doubao-auto", "9", 1, 9, "doubao-auto"},
		{"Doubao-2.1-Pro", "5", 1, 5, "doubao-2.1-pro"}, // 大小写/归一化
		{"glm-5.4", "person-glm-5-4", 1, 10001, "glm-5.4"},
		{"deepseek-v4.1-flash", "person-deepseek-v4-1-flash-261017", 1, 10001, "deepseek-v4.1-flash"},
		{"qwen-4-max", "person-qwen4-max", 1, 10001, "qwen-4-max"},
		{"kimi-k3.1-pro-highspeed", "person-kimi-k3-1-pro-highspeed-261111", 1, 10001, "kimi-k3.1-pro-highspeed"},
		{"person-glm-5-4", "person-glm-5-4", 1, 10001, "glm-5.4"},
		{"person-future-model-270101", "person-future-model-270101", 1, 10001, "person-future-model-270101"},
	}
	for _, c := range cases {
		rm := resolveModel(c.in)
		if rm.Kind != modelText {
			t.Errorf("%q 应为文本模型，实际 kind=%d", c.in, rm.Kind)
		}
		if rm.ModelItemKey != c.key || rm.AgentMode != c.agentMode || rm.DeepThink != c.deepThink {
			t.Errorf("%q 三元组错误: key=%q mode=%d deep=%d", c.in, rm.ModelItemKey, rm.AgentMode, rm.DeepThink)
		}
		if rm.Public != c.expectPublic {
			t.Errorf("%q public=%q 期望 %q", c.in, rm.Public, c.expectPublic)
		}
	}
	// 未知名回落快速，且透传原名
	rm := resolveModel("某个不存在的模型")
	if rm.Kind != modelText || rm.ModelItemKey != "0" || rm.AgentMode != 2 || rm.DeepThink != 0 {
		t.Fatalf("未知名应回落快速: %+v", rm)
	}
	if rm.Public != "某个不存在的模型" {
		t.Fatalf("未知名应透传原名, 实际 %q", rm.Public)
	}
	// 图片/视频不被文本表劫持
	if got := resolveModel("seedream-4.5"); got.Kind != modelImage {
		t.Fatalf("seedream 应是图片模型")
	}
	if got := resolveModel("seedance-2.0-pro"); got.Kind != modelVideo || got.Upstream != "seedance_v2.0_std" {
		t.Fatalf("seedance 应是视频模型: %+v", got)
	}
}

// TestTextSubmitPayloadModelFields 文本 payload 必须带模型选择三元组。
func TestTextSubmitPayloadModelFields(t *testing.T) {
	pro := resolveModel("doubao-2.1-pro")
	p := textSubmitPayload("", "hi", pro)

	ext, _ := p["ext"].(map[string]any)
	if got, _ := ext["model_item_key"].(string); got != "5" {
		t.Fatalf("ext.model_item_key=%v 期望 5", ext["model_item_key"])
	}
	opt, _ := p["option"].(map[string]any)
	if got, _ := opt["agent_mode"].(int); got != 1 {
		t.Fatalf("option.agent_mode=%v 期望 1", opt["agent_mode"])
	}
	if got, _ := opt["need_deep_think"].(int); got != 5 {
		t.Fatalf("option.need_deep_think=%v 期望 5", opt["need_deep_think"])
	}

	// 快速档：need_deep_think=0，agent_mode=2
	fast := resolveModel("doubao-fast")
	pf := textSubmitPayload("", "hi", fast)
	of, _ := pf["option"].(map[string]any)
	if of["need_deep_think"] != 0 || of["agent_mode"] != 2 {
		t.Fatalf("快速档参数错误: deep=%v mode=%v", of["need_deep_think"], of["agent_mode"])
	}
}

// 录制真实的同步模式事件序列（实测 dump_sse_raw.py 输出）。
const recordedSyncSSE = `event: SSE_HEARTBEAT
data: {}

event: SSE_ACK
data: {"query_list":[{"question_id":"q1"}],"ack_client_meta":{"conversation_id":"conv-1","section_id":"s1"}}

event: FULL_MSG_NOTIFY
data: {"message":{"conversation_id":"conv-1"}}

event: STREAM_MSG_NOTIFY
data: {"content":{"content_block":[{"block_type":10000,"content":{"text_block":{"text":"你"}}}]}}

event: STREAM_CHUNK
data: {"patch_op":[{"patch_object":1,"patch_value":{"content_block":[{"block_type":10000,"content":{"text_block":{"text":"好"}}}]}}]}

event: STREAM_CHUNK
data: {"patch_op":[{"patch_object":111,"patch_value":{"tts_content":"好"}}]}

event: CHUNK_DELTA
data: {"text":"吗"}

event: STREAM_CHUNK
data: {"patch_op":[{"patch_object":1,"patch_value":{"content_block":[{"block_type":10000,"content":{"text_block":{"text":""}}}]}}]}

event: SSE_REPLY_END
data: {"end_type":1,"msg_finish_attr":{"msgid":"m1","brief":"你好吗"}}

event: SSE_REPLY_END
data: {"end_type":2}

event: SSE_REPLY_END
data: {"end_type":3}

`

// TestInlineTextAcc 三路文本（notify/chunk/delta）按序拼接，brief 校正补尾。
func TestInlineTextAcc(t *testing.T) {
	rd := bufio.NewReader(strings.NewReader(recordedSyncSSE))
	acc := &inlineTextAcc{}
	var streamed strings.Builder
	ended := false
	for !ended {
		pkt, err := readSSEPacket(rd)
		if pkt == "" && err != nil {
			break
		}
		ev, data := splitSSEPacket(pkt)
		add, done, errMsg := acc.feedPacket(ev, data)
		if errMsg != "" {
			t.Fatalf("不应报错: %s", errMsg)
		}
		streamed.WriteString(add)
		acc.sb.WriteString(add)
		if done {
			ended = true
		}
	}
	if got := streamed.String(); got != "你好吗" {
		t.Fatalf("流式累积=%q 期望 你好吗", got)
	}
	if tail := acc.reconcile(); tail != "" {
		t.Fatalf("brief 与累积一致时不应补发, 实际补发 %q", tail)
	}
	if acc.brief != "你好吗" {
		t.Fatalf("brief 未捕获: %q", acc.brief)
	}
}

// TestInlineTextAccBriefTail brief 比累积长时（丢尾/丢头）应补齐差额。
func TestInlineTextAccBriefTail(t *testing.T) {
	acc := &inlineTextAcc{}
	acc.sb.WriteString("你好")
	acc.brief = "你好吗世界"
	if tail := acc.reconcile(); tail != "吗世界" {
		t.Fatalf("应补发尾部, 实际 %q", tail)
	}
	// 完全空累积 → 整段补发
	empty := &inlineTextAcc{brief: "全文"}
	if tail := empty.reconcile(); tail != "全文" {
		t.Fatalf("空累积应整段补发, 实际 %q", tail)
	}
	// 累积与 brief 不匹配 → 信任已流出的文本（不重复）
	mismatch := &inlineTextAcc{brief: "abc"}
	mismatch.sb.WriteString("xyz")
	if tail := mismatch.reconcile(); tail != "" {
		t.Fatalf("不匹配时不应补发, 实际 %q", tail)
	}
}

// TestStreamInlineEmitsOpenAIChunks 同步模式产出的 chunk 满足 OpenAI 契约。
func TestStreamInlineEmitsOpenAIChunks(t *testing.T) {
	live := &liveAck{
		ack:  &sseAck{ConversationID: "conv-1"},
		read: bufio.NewReader(strings.NewReader(recordedSyncSSE)),
		body: io.NopCloser(bytes.NewReader(nil)),
	}
	pr, pw := io.Pipe()
	go func() {
		(&Provider{}).streamInline(context.Background(), live, "doubao-fast", pw)
	}()
	raw, err := io.ReadAll(pr)
	if err != nil {
		t.Fatalf("读流失败: %v", err)
	}
	out := string(raw)
	if !strings.Contains(out, `"object":"chat.completion.chunk"`) {
		t.Fatal("chunk 缺少 object=chat.completion.chunk")
	}
	if !strings.Contains(out, `"created":`) {
		t.Fatal("chunk 缺少 created 字段")
	}
	if !strings.Contains(out, `"model":"doubao-fast"`) {
		t.Fatal("chunk 的 model 应为对外 ID")
	}
	if !strings.Contains(out, "data: [DONE]") {
		t.Fatal("缺少 [DONE] 收尾")
	}
	// 拼接所有 delta.content 应等于全文
	var got strings.Builder
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk) != nil {
			continue
		}
		if len(chunk.Choices) > 0 {
			got.WriteString(chunk.Choices[0].Delta.Content)
			if chunk.Choices[0].FinishReason == "stop" {
				got.WriteString("")
			}
		}
	}
	if got.String() != "你好吗" {
		t.Fatalf("delta 拼接=%q 期望 你好吗", got.String())
	}
}

// itoa 测试辅助：int64 → 十进制串。
func itoa(v int64) string { return strconv.FormatInt(v, 10) }

// TestCommonQueryMsToken 无真值时 msToken 参数必须整个省略（空值触发风控 710022002）。
func TestCommonQueryMsToken(t *testing.T) {
	ids := deviceIDs{DeviceID: "7123", WebID: "7456"}
	// 无 msToken：不应出现该参数
	q := commonQuery(ids, "fp1", "CN", "")
	if _, ok := q["msToken"]; ok {
		t.Fatalf("无 msToken 时不应携带该参数: %v", q)
	}
	// 有 msToken：应原样带上
	q2 := commonQuery(ids, "fp1", "CN", "tok123")
	if got := q2.Get("msToken"); got != "tok123" {
		t.Fatalf("msToken 应为 tok123，实际 %q", got)
	}
}

func TestCheckinRecognizesDesktopMainPageFallbackAndCompleteCheckinPage(t *testing.T) {
	t.Run("fallback to desktop aid=582478 and extract 200 credits from title", func(t *testing.T) {
		var seenAids []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			aid := r.URL.Query().Get("aid")
			seenAids = append(seenAids, aid)
			if r.URL.Path == doubaoLandingPath {
				if aid != dbDesktopAid {
					// 模拟网页 aid=497858 下无桌面端签到活动
					_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":0}}`)
					return
				}
				_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":1,"main_page_info":{"title":"今日签到领 200 额度","content":"额度可用于完成工作任务","buttons":[{"button_id":"b1","button_type":2,"content":"立即签到"}]}}}`)
				return
			}
			if r.URL.Path == doubaoCheckinPath {
				if aid != dbDesktopAid {
					t.Errorf("checkin 应沿用命中的桌面端 aid=%s, got %s", dbDesktopAid, aid)
				}
				_, _ = io.WriteString(w, `{"code":0,"data":{"checked_in":true}}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		p := New(50, 10)
		// 验证生产默认域名优先依次尝试豆包桌面端 aid=582478、豆包工作 aid=1044603，最后网页 aid=497858
		prodQs := p.campaignQueries(&model.Account{UID: "u1", WebCookie: "sessionid=s; s_v_web_id=fp"})
		if len(prodQs) != 3 || prodQs[0].Get("aid") != dbDesktopAid || prodQs[1].Get("aid") != dbWorkAid || prodQs[2].Get("aid") != dbAid {
			t.Fatalf("生产环境 campaignQueries 顺序错误: %v", prodQs)
		}
		p.apiOrigin, p.http, p.tryDesktopAid = server.URL, server.Client(), true
		res, err := p.Checkin(context.Background(), &model.Account{UID: "u1", WebCookie: "sessionid=s; s_v_web_id=fp"})
		if err != nil {
			t.Fatalf("Checkin error: %v", err)
		}
		if !res.OK || res.Already || res.CreditsEarned != 200 {
			t.Fatalf("unexpected result: %+v (seenAids=%v)", res, seenAids)
		}
	})

	t.Run("chosen_type=2 CompleteCheckinPage without checkin button means already signed", func(t *testing.T) {
		calls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":2,"complete_page_info":{"title":"今日已领 200 额度","buttons":[{"button_id":"go","button_type":1,"content":"去使用"}]}}}`)
		}))
		defer server.Close()

		p := New(50, 10)
		p.apiOrigin, p.http = server.URL, server.Client()
		res, err := p.Checkin(context.Background(), &model.Account{UID: "u1", WebCookie: "sessionid=s; s_v_web_id=fp"})
		if err != nil {
			t.Fatalf("Checkin error: %v", err)
		}
		if !res.OK || !res.Already || res.CreditsEarned != 200 || calls != 1 {
			t.Fatalf("CompleteCheckinPage 应识别为已签且不再调 checkin: res=%+v calls=%d", res, calls)
		}
	})
}

func TestQuotaFetchesRealWorkCredits(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/samantha/aispace/homepage":
			_, _ = io.WriteString(w, `{"code":0,"data":{"nickname":"仁王祭司","user_id":"10086"}}`)
		case "/commerce/benefit_supply/credit/get_credit_num_optional_tasks":
			if r.Header.Get("Agw-Js-Conv") != "str" {
				t.Errorf("缺少 Agw-Js-Conv 头")
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"credit_info":{"total_credit_num":"200"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	p := New(50, 10)
	p.apiOrigin, p.http = server.URL, server.Client()
	q, err := p.Quota(context.Background(), &model.Account{UID: "u-credit", WebCookie: "sessionid=s; s_v_web_id=fp"})
	if err != nil {
		t.Fatalf("Quota error: %v", err)
	}
	if q.Credits != 200 || q.Detail["work_credits"] != int64(200) {
		t.Fatalf("未正确解析真实工作任务额度: %+v", q)
	}
}

func TestThinkingStreamSeparatesReasoningContentFromAnswer(t *testing.T) {
	sseWithThinking := strings.Join([]string{
		"event: STREAM_CHUNK",
		`data: {"patch_op":[{"patch_object":1,"patch_value":{"content_block":[{"block_id":"th-1","parent_id":"","block_type":10040,"content":{}}]}}]}`,
		"",
		"event: STREAM_CHUNK",
		`data: {"patch_op":[{"patch_object":1,"patch_value":{"content_block":[{"block_id":"th-child","parent_id":"th-1","block_type":10000,"content":{"text_block":{"text":"先分析"}}}]}}]}`,
		"",
		"event: CHUNK_DELTA",
		`data: {"text":"问题"}`,
		"",
		"event: STREAM_CHUNK",
		`data: {"patch_op":[{"patch_object":1,"patch_value":{"content_block":[{"block_id":"ans-1","parent_id":"","block_type":10000,"content":{"text_block":{"text":"答案"}}}]}}]}`,
		"",
		"event: CHUNK_DELTA",
		`data: {"text":"是42"}`,
		"",
		"event: SSE_REPLY_END",
		`data: {"end_type":1,"msg_finish_attr":{"brief":"答案是42"}}`,
		"",
	}, "\n")

	live := &liveAck{
		ack:  &sseAck{ConversationID: "conv-think"},
		read: bufio.NewReader(strings.NewReader(sseWithThinking)),
		body: io.NopCloser(bytes.NewReader(nil)),
	}
	pr, pw := io.Pipe()
	go func() {
		(&Provider{}).streamInline(context.Background(), live, "doubao-expert", pw)
	}()
	raw, err := io.ReadAll(pr)
	if err != nil {
		t.Fatal(err)
	}
	var gotText, gotReason strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk) == nil && len(chunk.Choices) > 0 {
			gotText.WriteString(chunk.Choices[0].Delta.Content)
			gotReason.WriteString(chunk.Choices[0].Delta.ReasoningContent)
		}
	}
	if gotReason.String() != "先分析问题" {
		t.Fatalf("reasoning_content=%q, want 先分析问题", gotReason.String())
	}
	if gotText.String() != "答案是42" {
		t.Fatalf("content=%q, want 答案是42", gotText.String())
	}
}

func TestChatStreamAsyncChunkStreamAndToolCalls(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chat/completion":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode completion body: %v", err)
			}
			ext, _ := payload["ext"].(map[string]any)
			if ext["commerce_credit_config_enable"] != "1" {
				t.Errorf("commerce_credit_config_enable 应为 1, got %v", ext["commerce_credit_config_enable"])
			}
			opt, _ := payload["option"].(map[string]any)
			mc, _ := opt["model_config"].(map[string]any)
			if mc["model_item_key"] != "5" {
				t.Errorf("option.model_config.model_item_key 应为 5, got %v", mc["model_item_key"])
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"c-pro\",\"section_id\":\"s1\"}}\n\n")
			_, _ = io.WriteString(w, "event: FETCH_STREAM\ndata: {\"fetch_key\":\"job-pro-1\",\"append_scene\":2}\n\n")
			_, _ = io.WriteString(w, "event: SSE_REPLY_END\ndata: {\"end_type\":1,\"msg_finish_attr\":{\"brief\":\"\"}}\n\n")
		case "/chat/async/chunk_stream":
			var asyncReq struct {
				TaskID      string `json:"task_id"`
				AppendScene int    `json:"append_scene"`
			}
			_ = json.NewDecoder(r.Body).Decode(&asyncReq)
			if asyncReq.TaskID != "job-pro-1" || asyncReq.AppendScene != 2 {
				t.Errorf("chunk_stream 参数错误: %+v", asyncReq)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: CHUNK_DELTA\ndata: {\"text\":\"正在查询天气\\n<tool_call>{\\\"name\\\":\\\"get_weather\\\",\\\"arguments\\\":{\\\"city\\\":\\\"Beijing\\\"}}</tool_call>\"}\n\n")
			_, _ = io.WriteString(w, "event: SSE_REPLY_END\ndata: {\"end_type\":1,\"msg_finish_attr\":{\"brief\":\"\"}}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	p := New(50, 10)
	p.apiOrigin = server.URL
	p.http = server.Client()
	p.streamHTTP = server.Client()

	acct := &model.Account{UID: "u-pro", WebCookie: "sessionid=s; s_v_web_id=fp"}
	reqBody := `{
		"model": "doubao-2.1-pro",
		"stream": false,
		"messages": [{"role": "user", "content": "北京天气怎么样？"}],
		"tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}}}]
	}`
	res, err := p.ChatStream(context.Background(), acct, "doubao-2.1-pro", []byte(reqBody))
	if err != nil {
		t.Fatalf("ChatStream non-stream err: %v", err)
	}
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	var nonStreamResp struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &nonStreamResp); err != nil {
		t.Fatalf("parse non-stream: %v (%s)", err, raw)
	}
	if len(nonStreamResp.Choices) != 1 || nonStreamResp.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("应返回 finish_reason=tool_calls: %s", raw)
	}
	tc := nonStreamResp.Choices[0].Message.ToolCalls
	if len(tc) != 1 || tc[0].Function.Name != "get_weather" || tc[0].Function.Arguments != `{"city":"Beijing"}` {
		t.Fatalf("工具调用解析错误: %+v", tc)
	}

	// 再测流式模式
	streamBody := strings.Replace(reqBody, `"stream": false`, `"stream": true`, 1)
	sres, err := p.ChatStream(context.Background(), acct, "doubao-2.1-pro", []byte(streamBody))
	if err != nil {
		t.Fatalf("ChatStream stream err: %v", err)
	}
	sraw, _ := io.ReadAll(sres.Body)
	sres.Body.Close()
	sout := string(sraw)
	if !strings.Contains(sout, `"name":"get_weather"`) || !strings.Contains(sout, `"finish_reason":"tool_calls"`) {
		t.Fatalf("流式未输出 tool_calls chunk: %s", sout)
	}
}

func TestQRLoginTicketGuardAutoRefreshAndErrorSurface(t *testing.T) {
	const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

	t.Run("65s auto refresh then confirm with TicketGuard and protected sessionid", func(t *testing.T) {
		pollSeq := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/chat/":
				http.SetCookie(w, &http.Cookie{Name: "ttwid", Value: "ttwid_1", Path: "/"})
				w.WriteHeader(http.StatusOK)
			case "/passport/safe/csrf_token/":
				http.SetCookie(w, &http.Cookie{Name: "passport_csrf_token", Value: "csrf_1", Path: "/"})
				_, _ = io.WriteString(w, `{"message":"success","data":{"passport_csrf_token":"csrf_1"}}`)
			case "/passport/web/get_qrcode/":
				if r.URL.Query().Get("account_sdk_source") != "web" {
					t.Errorf("缺少 account_sdk_source=web: %s", r.URL.RawQuery)
				}
				_, _ = io.WriteString(w, `{"message":"success","data":{"error_code":0,"token":"tok_1","qrcode":"`+tinyPNG+`"}}`)
			case "/passport/web/check_qrconnect/":
				if r.Header.Get("bd-ticket-guard-version") != "2" || r.Header.Get("bd-ticket-guard-ree-public-key") == "" {
					t.Errorf("缺少 TicketGuard v2 请求头: %v", r.Header)
				}
				pollSeq++
				switch pollSeq {
				case 1:
					// 模拟首张二维码 65s 未扫过期，上游返回新 token 与新图
					_, _ = io.WriteString(w, `{"message":"success","data":{"error_code":0,"status":"expired","token":"tok_2","qrcode":"data:image/png;base64,`+tinyPNG+`"}}`)
				case 2:
					if r.URL.Query().Get("token") != "tok_2" {
						t.Errorf("续期后应轮询新 token tok_2, got %s", r.URL.Query().Get("token"))
					}
					_, _ = io.WriteString(w, `{"message":"success","data":{"error_code":0,"status":"scanned"}}`)
				default:
					// 模拟字节 Passport 同时下发有效 sessionid 与空值清理同名项
					w.Header().Add("Set-Cookie", "sessionid=real_sid_123; Path=/; Domain=.doubao.com")
					w.Header().Add("Set-Cookie", "sessionid=; Path=/; Max-Age=0")
					_, _ = io.WriteString(w, `{"message":"success","data":{"error_code":0,"status":"confirmed","user_id_str":"8899","screen_name":"仁王祭司"}}`)
				}
			case "/samantha/aispace/homepage":
				if !strings.Contains(r.Header.Get("Cookie"), "sessionid=real_sid_123") {
					t.Errorf("sessionid 不应被空值 Set-Cookie 覆盖丢失: %s", r.Header.Get("Cookie"))
				}
				_, _ = io.WriteString(w, `{"code":0,"data":{"nickname":"仁王祭司","user_id":"8899"}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		p := New(50, 10)
		p.apiOrigin, p.http = server.URL, &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse },
		}
		ls, err := p.StartLogin(context.Background(), "http://127.0.0.1:8318")
		if err != nil {
			t.Fatalf("StartLogin failed: %v", err)
		}

		// 第 1 次轮询：触发无感自动续期，QRVersion 升为 2，状态仍为 pending
		p.qrSessions[ls.ID].lastCheck = time.Time{}
		r1, err := p.PollLogin(context.Background(), ls)
		if err != nil || r1.Status != model.LoginPending || r1.QRVersion != 2 {
			t.Fatalf("期望自动续期 QRVersion=2 pending, got %+v err=%v", r1, err)
		}

		// 第 2 次轮询：已扫码
		p.qrSessions[ls.ID].lastCheck = time.Time{}
		r2, err := p.PollLogin(context.Background(), ls)
		if err != nil || r2.Status != model.LoginPending || !strings.Contains(r2.Message, "已扫码") {
			t.Fatalf("期望已扫码提示, got %+v err=%v", r2, err)
		}

		// 第 3 次轮询：手机确认，成功拿回账号
		p.qrSessions[ls.ID].lastCheck = time.Time{}
		r3, err := p.PollLogin(context.Background(), ls)
		if err != nil || r3.Status != model.LoginDone || r3.Account == nil {
			t.Fatalf("期望登录完成, got %+v err=%v", r3, err)
		}
		if r3.Account.UID != "doubao-8899" || r3.Account.Nickname != "仁王祭司" {
			t.Fatalf("账号信息错误: %+v", r3.Account)
		}
	})

	t.Run("error_code with empty status must fail instead of looping waiting_scan", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/chat/":
				w.WriteHeader(http.StatusOK)
			case "/passport/safe/csrf_token/":
				_, _ = io.WriteString(w, `{"message":"success","data":{"passport_csrf_token":"csrf_1"}}`)
			case "/passport/web/get_qrcode/":
				_, _ = io.WriteString(w, `{"message":"success","data":{"error_code":0,"token":"tok_err","qrcode":"`+tinyPNG+`"}}`)
			case "/passport/web/check_qrconnect/":
				_, _ = io.WriteString(w, `{"message":"error","data":{"error_code":2046,"description":"本次操作需要安全验证","status":""}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		p := New(50, 10)
		p.apiOrigin, p.http = server.URL, server.Client()
		ls, err := p.StartLogin(context.Background(), "http://127.0.0.1:8318")
		if err != nil {
			t.Fatalf("StartLogin failed: %v", err)
		}
		p.qrSessions[ls.ID].lastCheck = time.Time{}
		res, err := p.PollLogin(context.Background(), ls)
		if err != nil || res.Status != model.LoginFailed || !strings.Contains(res.Message, "2046") {
			t.Fatalf("空 status + error_code=2046 应立即报错而非卡在等待扫码: %+v err=%v", res, err)
		}
	})
}

func TestExtractDoubaoCookieFormats(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "powershell copy",
			in: `$session = New-Object Microsoft.PowerShell.Commands.WebRequestSession
$session.Cookies.Add((New-Object System.Net.Cookie("ttwid", "tt1", "/", ".doubao.com")))
$session.Cookies.Add((New-Object System.Net.Cookie("sessionid", "abcdef0123456789abcdef0123456789", "/", ".doubao.com")))`,
			want: "abcdef0123456789abcdef0123456789",
		},
		{
			name: "curl cmd escaped",
			in:   "curl ^\"https://www.doubao.com/chat/^\" ^\r\n  -b ^\"ttwid^=1^; sessionid^=11223344556677889900aabbccddeeff^\"",
			want: "11223344556677889900aabbccddeeff",
		},
		{
			name: "curl bash header",
			in:   "curl 'https://www.doubao.com/samantha/aispace/homepage' -H 'cookie: ttwid=1; sessionid=aabbccdd11223344aabbccdd11223344'",
			want: "aabbccdd11223344aabbccdd11223344",
		},
		{
			name: "fetch copy",
			in:   `fetch("https://www.doubao.com/chat", { "headers": { "cookie": "sessionid=fedcba9876543210fedcba9876543210; s_v_web_id=verify_1" } });`,
			want: "fedcba9876543210fedcba9876543210",
		},
		{
			name: "raw cookie header with prefix",
			in:   "Cookie: sessionid=99887766554433221100998877665544; ttwid=abc",
			want: "99887766554433221100998877665544",
		},
		{
			name: "bare sessionid hex value",
			in:   "00112233445566778899aabbccddeeff",
			want: "00112233445566778899aabbccddeeff",
		},
		{
			name: "cookie editor json array",
			in:   `[{"name":"sessionid","value":"cafebabe00112233cafebabe00112233"},{"name":"ttwid","value":"t2"}]`,
			want: "cafebabe00112233cafebabe00112233",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ck, _, _, err := extractDoubaoCookie(tc.in)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got := cookieValue(ck, "sessionid"); got != tc.want {
				t.Fatalf("sessionid=%q, want %q (cookieStr=%q)", got, tc.want, ck)
			}
		})
	}
}

func TestCDPWebSocketAndPollCDPLogin(t *testing.T) {
	// 搭建本地模拟 CDP 服务（/json/list + RFC 6455 WebSocket 帧收发）与豆包校验端
	var wsURL string
	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTargetInfo{
				{ID: "p1", Type: "page", URL: "https://www.doubao.com/chat/login", WebSocketDebuggerURL: wsURL},
			})
		case "/devtools/page/p1":
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("httptest does not support hijack")
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ok\r\n\r\n")
			_ = rw.Flush()
			for {
				var h2 [2]byte
				if _, err := io.ReadFull(rw, h2[:]); err != nil {
					return
				}
				plen := int(h2[1] & 0x7f)
				if plen == 126 {
					var b2 [2]byte
					_, _ = io.ReadFull(rw, b2[:])
					plen = int(b2[0])<<8 | int(b2[1])
				}
				var mask [4]byte
				_, _ = io.ReadFull(rw, mask[:])
				payload := make([]byte, plen)
				_, _ = io.ReadFull(rw, payload)
				for i := range payload {
					payload[i] ^= mask[i&3]
				}
				var req struct {
					ID     int64  `json:"id"`
					Method string `json:"method"`
				}
				_ = json.Unmarshal(payload, &req)
				var resp string
				switch req.Method {
				case "Network.getCookies":
					resp = `{"id":` + itoa(req.ID) + `,"result":{"cookies":[{"name":"sessionid","value":"cdp_sid_ok"},{"name":"ttwid","value":"tt_cdp"}]}}`
				case "Runtime.evaluate":
					resp = `{"id":` + itoa(req.ID) + `,"result":{"result":{"value":"{\"fp\":\"verify_cdp_fp\",\"tea\":\"{\\\"web_id\\\":\\\"7612345678901234567\\\",\\\"user_unique_id\\\":\\\"7123456789012345\\\"}\"}"}}}`
				case "Browser.close":
					resp = `{"id":` + itoa(req.ID) + `,"result":{}}`
				default:
					resp = `{"id":` + itoa(req.ID) + `,"result":{}}`
				}
				// 故意拆成两帧（FIN=0 + FIN=1 continuation）验证分片重组
				b := []byte(resp)
				mid := len(b) / 2
				_, _ = rw.Write([]byte{0x01, byte(mid)})
				_, _ = rw.Write(b[:mid])
				rest := b[mid:]
				if len(rest) < 126 {
					_, _ = rw.Write([]byte{0x80, byte(len(rest))})
				} else {
					_, _ = rw.Write([]byte{0x80, 126, byte(len(rest) >> 8), byte(len(rest))})
				}
				_, _ = rw.Write(rest)
				_ = rw.Flush()
			}
		case "/samantha/aispace/homepage":
			_, _ = io.WriteString(w, `{"code":0,"data":{"nickname":"仁王祭司","user_id":"202688"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cdpSrv.Close()

	u, _ := url.Parse(cdpSrv.URL)
	_, portStr, _ := net.SplitHostPort(u.Host)
	port, _ := strconv.Atoi(portStr)
	wsURL = "ws://" + u.Host + "/devtools/page/p1"

	p := New(50, 10)
	p.apiOrigin = cdpSrv.URL
	p.http = cdpSrv.Client()

	sess := &qrSession{
		id:        "cdp-test-1",
		cookies:   map[string]string{},
		state:     qrInit,
		createdAt: time.Now(),
		cdp: &cdpBrowserSession{
			port:   port,
			doneCh: make(chan struct{}),
		},
	}
	res, err := p.pollCDPLogin(context.Background(), sess)
	if err != nil {
		t.Fatalf("pollCDPLogin err: %v", err)
	}
	if res.Status != model.LoginDone || res.Account == nil {
		t.Fatalf("expected LoginDone, got %+v", res)
	}
	if res.Account.UID != "doubao-202688" || res.Account.Nickname != "仁王祭司" {
		t.Fatalf("account mismatch: %+v", res.Account)
	}
	if cookieValue(res.Account.WebCookie, "sessionid") != "cdp_sid_ok" || cookieValue(res.Account.WebCookie, "s_v_web_id") != "verify_cdp_fp" {
		t.Fatalf("cookies mismatch: %s", res.Account.WebCookie)
	}
}

func TestDoubaoWorkDynamicBriefListAndReasoningEffortRouting(t *testing.T) {
	var capturedPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chat/":
			http.SetCookie(w, &http.Cookie{Name: "ttwid", Value: "anon_ttwid_1", Path: "/"})
			w.WriteHeader(http.StatusOK)
		case doubaoBriefListPath:
			if r.Header.Get("Agw-Js-Conv") != "str" {
				t.Errorf("brief_list missing Agw-Js-Conv: %v", r.Header)
			}
			_, _ = io.WriteString(w, `{
				"code": 0,
				"data": {
					"entry_list": [{
						"action_bar_key": "coco_deep_thinking",
						"active_switch_conf": {
							"switch_type": 1,
							"menu_conf_v2": {
								"mode_list": {
									"item_list": [
										{"mode_id": "1", "name": "对话", "agent_mode": 2, "conversation_mode": 1},
										{"mode_id": "3", "name": "工作任务", "agent_mode": 1, "conversation_mode": 2}
									]
								},
								"model_list": {
									"item_list": [
										{
											"item_id": 10001, "mode_id": "3", "model_item_key": "person-glm-5-4",
											"name": "GLM 5.4", "agent_mode": 1,
											"tag_list": [{"tag_text": "新上线 0.80x"}],
											"reasoning_effort_config": {
												"supported_efforts": [{"effort": 3}, {"effort": 5}, {"effort": 7}],
												"default_effort": 5
											}
										},
										{
											"item_id": 10001, "mode_id": "3", "model_item_key": "person-deepseek-v4-2-261220",
											"name": "DeepSeek V4.2", "agent_mode": 1,
											"tag_list": [{"tag_text": "限时优惠"}, {"tag_text": "0.02x"}],
											"reasoning_effort_config": {
												"supported_efforts": [{"effort": 3}, {"effort": 4}, {"effort": 5}],
												"default_effort": 5
											}
										}
									]
								}
							}
						}
					}]
				}
			}`)
		case "/chat/completion":
			_ = json.NewDecoder(r.Body).Decode(&capturedPayload)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":\"conv-glm\",\"section_id\":\"s1\"}}\n\n")
			_, _ = io.WriteString(w, "event: CHUNK_DELTA\ndata: {\"text\":\"GLM 5.4 ok\"}\n\n")
			_, _ = io.WriteString(w, "event: SSE_REPLY_END\ndata: {\"end_type\":1,\"msg_finish_attr\":{\"brief\":\"GLM 5.4 ok\"}}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(50, 10)
	p.apiOrigin = srv.URL
	p.http = srv.Client()
	p.streamHTTP = srv.Client()

	// 1) 未传账号时也应能自动通过 /chat/ 拿 ttwid 并拉取实时模型目录（含新上线 DeepSeek V4.2 与倍率）
	models, err := p.Models(context.Background(), nil)
	if err != nil {
		t.Fatalf("Models failed: %v", err)
	}
	byID := map[string]model.ModelInfo{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if got := byID["glm-5.4"]; got.Credits != "新上线 0.80x" {
		t.Fatalf("glm-5.4 倍率标签错误: %+v", got)
	}
	if got := byID["deepseek-v4.2"]; got.ID != "deepseek-v4.2" || got.Credits != "限时优惠 0.02x" {
		t.Fatalf("未动态发现新上线模型 deepseek-v4.2: %+v", got)
	}

	// 2) 调用 glm-5.4 并传入 reasoning_effort="medium"（枚举 4，GLM 5.4 仅支持 [3,5,7]，应收敛到 5）
	acct := &model.Account{UID: "u-work", WebCookie: "sessionid=s; ttwid=t1; s_v_web_id=fp"}
	reqBody := `{"model":"glm-5.4","stream":false,"reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`
	res, err := p.ChatStream(context.Background(), acct, "glm-5.4", []byte(reqBody))
	if err != nil {
		t.Fatalf("ChatStream glm-5.4 err: %v", err)
	}
	res.Body.Close()

	opt, _ := capturedPayload["option"].(map[string]any)
	if opt["need_deep_think"] != float64(10001) || opt["conversation_mode"] != float64(2) || opt["agent_mode"] != float64(1) {
		t.Fatalf("uplink V2 option 顶层字段不匹配: %+v", opt)
	}
	mc, _ := opt["model_config"].(map[string]any)
	if mc["model_item_key"] != "person-glm-5-4" || mc["reasoning_effort"] != float64(5) {
		t.Fatalf("model_config 错误（medium=4 应收敛到支持档位 5）: %+v", mc)
	}
	agg, _ := opt["aggregate_params"].(map[string]any)
	if agg["mode_id"] != "3" || agg["conversation_mode"] != "2" || agg["reasoning_effort"] != "5" {
		t.Fatalf("aggregate_params 错误: %+v", agg)
	}
	initExt, _ := opt["conversation_init_ext"].(map[string]any)
	if initExt["mode_id"] != "3" || initExt["reasoning_effort"] != "5" {
		t.Fatalf("conversation_init_ext 错误: %+v", initExt)
	}
	ext, _ := capturedPayload["ext"].(map[string]any)
	if ext["use_deep_think"] != "10001" || ext["agent_mode"] != "1" || ext["commerce_credit_config_enable"] != "1" {
		t.Fatalf("ext 字段不匹配: %+v", ext)
	}
}

func TestCheckinChosenType3DailySigninCardAndQuotaRecords(t *testing.T) {
	t.Run("chosen_type=3 daily_signin card with font highlight tag claims +200", func(t *testing.T) {
		var checkinBody string
		var seenUA string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/passport/account/info/v2/":
				_, _ = io.WriteString(w, `{"message":"success","data":{"user_id_str":"2245649","screen_name":"仁王祭司"}}`)
			case doubaoLandingPath:
				if r.URL.Query().Get("aid") != dbDesktopAid {
					_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":0,"landing_cards":[]}}`)
					return
				}
				seenUA = r.Header.Get("User-Agent")
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), "target_card_group_id") {
					_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":0,"landing_cards":[]}}`)
					return
				}
				_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":3,"landing_cards":[{"CardStyle":1,"card_code":"daily_signin","card_id":"c_123","title":"今日签到领 <font type='highlight'>200</font> 额度","subtitle":"额度可用于完成工作任务","buttons":[{"button_id":"checkin","button_style":2,"content":"立即签到","interaction_type":2}]}]}}`)
			case doubaoBasicLaunchPath:
				_, _ = io.WriteString(w, `{"code":0,"data":{"ug_campaign_info":{"campaign_group_code":"pc_incentive_task_mvp_v3"}}}`)
			case doubaoCheckinPath:
				raw, _ := io.ReadAll(r.Body)
				checkinBody = strings.TrimSpace(string(raw))
				_, _ = io.WriteString(w, `{"code":0,"data":{"checked_in":true}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		p := New(50, 10)
		p.apiOrigin, p.http, p.tryDesktopAid = srv.URL, srv.Client(), true
		acct := &model.Account{UID: "doubao-ecf952b1", WebCookie: "sessionid=s; s_v_web_id=fp"}
		res, err := p.Checkin(context.Background(), acct)
		if err != nil {
			t.Fatalf("Checkin error: %v", err)
		}
		if !res.OK || res.Already || res.CreditsEarned != 200 {
			t.Fatalf("unexpected checkin result: %+v", res)
		}
		if checkinBody != `{"scene":"pc_incentive_task_mvp_v3"}` {
			t.Fatalf("expected pc_incentive_task_mvp_v3 scene for V2 daily_signin card, got %q", checkinBody)
		}
		if !strings.Contains(seenUA, "SamanthaDoubao/") {
			t.Fatalf("desktop checkin must send SamanthaDoubao UA, got %q", seenUA)
		}
		if acct.Nickname != "仁王祭司" {
			t.Fatalf("expected Nickname backfilled to 仁王祭司, got %q", acct.Nickname)
		}
	})

	t.Run("chosen_type=0 after client checkin detects today daily_signin in quota records", func(t *testing.T) {
		nowMs := time.Now().UnixMilli()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/passport/account/info/v2/":
				_, _ = io.WriteString(w, `{"message":"success","data":{"user_id_str":"2245649","screen_name":"仁王祭司"}}`)
			case doubaoLandingPath:
				_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":0,"landing_cards":[]}}`)
			case doubaoQuotaRecordsPath:
				_, _ = io.WriteString(w, `{"code":0,"data":{"records":[{"amount":"200","create_time_ms":`+itoa(nowMs)+`,"task_code":"daily_signin","task_name":"每日签到"}]}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		p := New(50, 10)
		p.apiOrigin, p.http, p.tryDesktopAid = srv.URL, srv.Client(), true
		res, err := p.Checkin(context.Background(), &model.Account{UID: "u1", Nickname: "仁王祭司", WebCookie: "sessionid=s; s_v_web_id=fp"})
		if err != nil {
			t.Fatalf("Checkin error: %v", err)
		}
		if !res.OK || !res.Already || res.CreditsEarned != 200 {
			t.Fatalf("expected Already=true +200 from quota records, got %+v", res)
		}
	})

	t.Run("710010702 triggers headless CDP auto-checkin and claims +200 on desktop session", func(t *testing.T) {
		nowMs := time.Now().UnixMilli()
		cdpClaimed := false
		var wsURL string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/json/list":
				_ = json.NewEncoder(w).Encode([]cdpTargetInfo{
					{ID: "bg", Type: "page", URL: "doubaowork://doubaowork-background/index.html", WebSocketDebuggerURL: "ws://127.0.0.1:1/unused"},
					{ID: "chat", Type: "page", URL: "doubaowork://doubaowork-chat/chat", WebSocketDebuggerURL: wsURL},
				})
			case "/devtools/page/chat":
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Fatal("httptest hijack unsupported")
				}
				conn, rw, err := hj.Hijack()
				if err != nil {
					return
				}
				defer conn.Close()
				_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ok\r\n\r\n")
				_ = rw.Flush()
				for {
					var h2 [2]byte
					if _, err := io.ReadFull(rw, h2[:]); err != nil {
						return
					}
					plen := int(h2[1] & 0x7f)
					if plen == 126 {
						var b2 [2]byte
						_, _ = io.ReadFull(rw, b2[:])
						plen = int(b2[0])<<8 | int(b2[1])
					}
					var mask [4]byte
					_, _ = io.ReadFull(rw, mask[:])
					payload := make([]byte, plen)
					_, _ = io.ReadFull(rw, payload)
					for i := range payload {
						payload[i] ^= mask[i&3]
					}
					var req struct {
						ID     int64           `json:"id"`
						Method string          `json:"method"`
						Params json.RawMessage `json:"params"`
					}
					_ = json.Unmarshal(payload, &req)
					resp := `{"id":` + itoa(req.ID) + `,"result":{}}`
					switch req.Method {
					case "Runtime.evaluate":
						if strings.Contains(string(req.Params), "立即签到") {
							cdpClaimed = true
							resp = `{"id":` + itoa(req.ID) + `,"result":{"result":{"value":"clicked_button:立即签到"}}}`
						}
					case "Network.getCookies":
						resp = `{"id":` + itoa(req.ID) + `,"result":{"cookies":[{"name":"sessionid","value":"desktop_sid_refreshed"},{"name":"s_v_web_id","value":"verify_300538"}]}}`
					}
					b := []byte(resp)
					if len(b) < 126 {
						_, _ = rw.Write([]byte{0x81, byte(len(b))})
					} else {
						_, _ = rw.Write([]byte{0x81, 126, byte(len(b) >> 8), byte(len(b))})
					}
					_, _ = rw.Write(b)
					_ = rw.Flush()
				}
			case "/passport/account/info/v2/":
				_, _ = io.WriteString(w, `{"message":"success","data":{"user_id_str":"2245649","screen_name":"仁王祭司","app_id":1044603,"device_id":3005382623765828}}`)
			case doubaoLandingPath:
				if r.URL.Query().Get("aid") == dbDesktopAid && !strings.Contains(func() string { b, _ := io.ReadAll(r.Body); return string(b) }(), "target_card_group_id") {
					_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":3,"landing_cards":[{"CardStyle":1,"card_code":"daily_signin","card_id":"c_123","title":"今日签到领 <font type='highlight'>200</font> 额度","buttons":[{"button_id":"checkin","content":"立即签到","interaction_type":2}]}]}}`)
					return
				}
				_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":0,"landing_cards":[]}}`)
			case doubaoBasicLaunchPath:
				_, _ = io.WriteString(w, `{"code":0,"data":{"ug_campaign_info":{"campaign_group_code":"pc_incentive_task_mvp_v3"}}}`)
			case doubaoCheckinPath:
				_, _ = io.WriteString(w, `{"data":null,"code":710010702,"msg":"系统错误","message":"system error"}`)
			case doubaoQuotaRecordsPath:
				if cdpClaimed {
					_, _ = io.WriteString(w, `{"code":0,"data":{"records":[{"amount":"200","create_time_ms":`+itoa(nowMs)+`,"task_code":"daily_signin","task_name":"每日签到"}]}}`)
					return
				}
				_, _ = io.WriteString(w, `{"code":0,"data":{"records":[]}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		u, _ := url.Parse(srv.URL)
		_, portStr, _ := net.SplitHostPort(u.Host)
		port, _ := strconv.Atoi(portStr)
		wsURL = "ws://" + u.Host + "/devtools/page/chat"

		p := New(50, 10)
		p.apiOrigin, p.http, p.tryDesktopAid, p.cdpTestPort = srv.URL, srv.Client(), true, port
		acct := &model.Account{UID: "doubao-2245649", Nickname: "仁王祭司", WebCookie: "sessionid=old_sid; s_v_web_id=fp"}
		res, err := p.Checkin(context.Background(), acct)
		if err != nil {
			t.Fatalf("Checkin error: %v", err)
		}
		if !res.OK || res.Already || res.Info || res.CreditsEarned != 200 {
			t.Fatalf("expected automatic OK=true +200 via CDP fallback, got %+v", res)
		}
		if cookieValue(acct.WebCookie, "sessionid") != "desktop_sid_refreshed" {
			t.Fatalf("expected refreshed sessionid cookie persisted, got %s", acct.WebCookie)
		}
	})

	t.Run("710010702 with legacy web session app_id=497858 prompts 1-time QR upgrade", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/passport/account/info/v2/":
				_, _ = io.WriteString(w, `{"message":"success","data":{"user_id_str":"2245649","screen_name":"仁王祭司","app_id":497858,"device_id":0}}`)
			case doubaoLandingPath:
				if r.URL.Query().Get("aid") == dbDesktopAid && !strings.Contains(func() string { b, _ := io.ReadAll(r.Body); return string(b) }(), "target_card_group_id") {
					_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":3,"landing_cards":[{"CardStyle":1,"card_code":"daily_signin","card_id":"c_123","title":"今日签到领 <font type='highlight'>200</font> 额度","buttons":[{"button_id":"checkin","content":"立即签到","interaction_type":2}]}]}}`)
					return
				}
				_, _ = io.WriteString(w, `{"code":0,"data":{"chosen_type":0,"landing_cards":[]}}`)
			case doubaoBasicLaunchPath:
				_, _ = io.WriteString(w, `{"code":0,"data":{"ug_campaign_info":{"campaign_group_code":"pc_incentive_task_mvp_v3"}}}`)
			case doubaoCheckinPath:
				_, _ = io.WriteString(w, `{"data":null,"code":710010702,"msg":"系统错误","message":"system error"}`)
			case doubaoQuotaRecordsPath:
				_, _ = io.WriteString(w, `{"code":0,"data":{"records":[]}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		p := New(50, 10)
		p.apiOrigin, p.http, p.tryDesktopAid = srv.URL, srv.Client(), true
		res, err := p.Checkin(context.Background(), &model.Account{UID: "doubao-ecf952b1", Nickname: "仁王祭司", WebCookie: "sessionid=s; s_v_web_id=fp"})
		if err != nil {
			t.Fatalf("Checkin error: %v", err)
		}
		if res.OK || res.Info || !strings.Contains(res.Message, "710010702") {
			t.Fatalf("expected OK=false 710010702 guidance, got %+v", res)
		}
	})
}

func TestQuotaSummaryCommaNumbersAndPassportProfile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/samantha/aispace/homepage":
			_, _ = io.WriteString(w, `{"code":0,"data":{}}`)
		case "/passport/account/info/v2/":
			_, _ = io.WriteString(w, `{"message":"success","data":{"user_id_str":"2245649145796708","screen_name":"仁王祭司"}}`)
		case "/alice/commerce/sale/subscription/quota/summary/":
			_, _ = io.WriteString(w, `{"code":0,"data":{"quota_remaining_amount":"9,733","incentive_quota_section":{"entitlement_count":10},"quota_blance_usage":[{"category":1,"total_amount":"9,000","used_amount":"0"},{"category":3,"total_amount":"2,200","used_amount":"1,467"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(50, 10)
	p.apiOrigin, p.http = srv.URL, srv.Client()
	acct := &model.Account{UID: "doubao-ecf952b1", WebCookie: "sessionid=s; s_v_web_id=fp"}
	q, err := p.Quota(context.Background(), acct)
	if err != nil {
		t.Fatalf("Quota error: %v", err)
	}
	if acct.Nickname != "仁王祭司" {
		t.Fatalf("Nickname=%q, want 仁王祭司", acct.Nickname)
	}
	if q.Credits != 9733 || q.Detail["work_credits"] != int64(9733) || q.Detail["work_limit"] != int64(11200) || q.Detail["work_used"] != int64(1467) {
		t.Fatalf("unexpected quota detail: %+v", q)
	}
}

func TestBuildPromptCompactsMassiveMCPToolsAndLongMultiTurnHistory(t *testing.T) {
	// 模拟 ZCode 挂载多个 MCP 服务（35 内置工具 + 285 MCP 工具 = 320 工具，原始 JSON 超 420KB）
	tools := make([]chatTool, 0, 320)
	longManual := strings.Repeat("Detailed usage documentation with examples and edge cases. ", 25)
	for i := 0; i < 320; i++ {
		name := "ReadFile"
		if i > 0 && i < 35 {
			name = "BuiltinTool_" + itoa(int64(i))
		} else if i >= 35 {
			name = "mcp__server_" + itoa(int64(i%8)) + "__action_" + itoa(int64(i))
		}
		var tk chatTool
		tk.Type = "function"
		tk.Function.Name = name
		tk.Function.Description = "Execute " + name + " operation.\n\nExamples:\n" + longManual
		tk.Function.Parameters = json.RawMessage(`{
			"type":"object",
			"properties":{
				"path":{"type":"string","description":"` + longManual + `"},
				"limit":{"type":"integer","description":"max lines"}
			},
			"required":["path"]
		}`)
		tools = append(tools, tk)
	}

	// 构造 30 轮含大体积历史工具输出的多轮对话（原始总长超 380K 字符）
	var msgs []chatMessage
	msgs = append(msgs, chatMessage{Role: "system", Content: json.RawMessage(`"You are ZCode coding assistant."`)})
	msgs = append(msgs, chatMessage{Role: "user", Content: json.RawMessage(`"我的项目代号是 PHOENIX-2026，请帮我分析代码库"`)} )
	bigOutput := strings.Repeat("func exampleLine() { /* large file body */ }\n", 320)
	for turn := 0; turn < 25; turn++ {
		asst := chatMessage{Role: "assistant", Content: json.RawMessage(`""`)}
		asst.ToolCalls = append(asst.ToolCalls, struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		}{ID: "call_" + itoa(int64(turn)), Type: "function"})
		asst.ToolCalls[0].Function.Name = "ReadFile"
		asst.ToolCalls[0].Function.Arguments = `{"path":"pkg/file_` + itoa(int64(turn)) + `.go"}`
		msgs = append(msgs, asst)
		msgs = append(msgs, chatMessage{
			Role:       "tool",
			ToolCallID: "call_" + itoa(int64(turn)),
			Name:       "ReadFile",
			Content:    json.RawMessage(strconv.Quote(bigOutput)),
		})
	}
	msgs = append(msgs, chatMessage{Role: "system", Content: json.RawMessage(`"The user switched to summary mode."`)})
	msgs = append(msgs, chatMessage{Role: "user", Content: json.RawMessage(`"现在总结项目代号并调用 mcp__server_3__action_299"`)} )

	prompt := buildPrompt(msgs, tools, nil)
	runeLen := len([]rune(prompt))
	if runeLen > maxDoubaoPromptRunes {
		t.Fatalf("压缩后提示词长度 %d 仍超过安全上限 %d", runeLen, maxDoubaoPromptRunes)
	}
	// 全部 320 个工具名称必须完整保留，确保任意长尾 MCP 工具仍可被模型准确调用
	if !strings.Contains(prompt, `"mcp__server_7__action_319"`) || !strings.Contains(prompt, `"BuiltinTool_34"`) {
		t.Fatalf("分层压缩丢失了工具名")
	}
	// 首轮锚点、中途 system 提醒与最新用户提问均应保留，且中途提醒位于对话区内而非顶层 System 头
	if !strings.Contains(prompt, "PHOENIX-2026") || !strings.Contains(prompt, "[System Reminder]:\nThe user switched to summary mode.") {
		t.Fatalf("多轮锚点或中途提醒丢失")
	}
}

func TestToolStreamFilterStreamsAngleBracketsWithoutFreezing(t *testing.T) {
	f := newToolStreamFilter(true, true)
	// 多轮开头若模型误带 Assistant:\n 应被自动剥离
	if out := f.Feed("Assistant:\n"); out != "" {
		t.Fatalf("expected empty after stripping role header, got %q", out)
	}
	// 普通代码含 '<' 不应冻结流式输出
	got1 := f.Feed("代码如下：`for i := 0; i < 10; i++` 且 <div>ok</div>\n")
	if !strings.Contains(got1, "i < 10") || !strings.Contains(got1, "<div>ok</div>") {
		t.Fatalf("普通 '<' 不应阻塞实时流式输出, got %q", got1)
	}
	// 跨分片的真实 <tool_call> 应被完整拦截并解析为结构化调用
	partA := f.Feed("准备读取文件<tool_")
	if partA != "准备读取文件" {
		t.Fatalf("安全前缀应立即输出, got %q", partA)
	}
	if mid := f.Feed(`call>{"name":"Read","arguments":{"file_path":"main.go"}}</tool_`); mid != "" {
		t.Fatalf("未闭合的 <tool_call> 不应泄漏到正文, got %q", mid)
	}
	after := f.Feed("call>")
	if after != "" {
		t.Fatalf("闭合标签本身不应产生正文, got %q", after)
	}
	tail, calls := f.Finish()
	if tail != "" || len(calls) != 1 || calls[0].Name != "Read" || calls[0].Arguments != `{"file_path":"main.go"}` {
		t.Fatalf("工具调用解析异常: tail=%q calls=%+v", tail, calls)
	}
}

func TestClassifyStreamErrorCodes(t *testing.T) {
	pe := classifyJSONErrorBody(`{"error_code":710020202,"error_msg":"common invalid param","extra":{"is_replay":"false"}}`)
	if pe == nil || pe.Kind != provider.ErrClient || pe.Status != 400 {
		t.Fatalf("710020202 应归类为 ErrClient(400), got %+v", pe)
	}
	rateErr := classifyJSONErrorBody(`{"error_code":710022002,"error_msg":"rate limit"}`)
	if rateErr == nil || rateErr.Kind != provider.ErrRate {
		t.Fatalf("710022002 应归类为 ErrRate, got %+v", rateErr)
	}
}

func TestStatefulMultiTurnConversationReusesSingleDoubaoConversationID(t *testing.T) {
	var payloads []map[string]any
	turnSeq := 0
	failContinuedOnce := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completion" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		payloads = append(payloads, body)
		turnSeq++

		cm, _ := body["client_meta"].(map[string]any)
		cid, _ := cm["conversation_id"].(string)

		if failContinuedOnce && cid == "conv-zcode-1" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: STREAM_ERROR\ndata: {\"error_code\":710099999,\"error_msg\":\"conversation not found\"}\n\n")
			return
		}

		outConv := cid
		if outConv == "" {
			if turnSeq == 1 {
				outConv = "conv-zcode-1"
			} else {
				outConv = "conv-zcode-2"
			}
		}
		secID := "sec-" + itoa(int64(turnSeq))
		qIdx := int64(turnSeq*2 - 1)
		botIdx := int64(turnSeq * 2)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: SSE_ACK\ndata: {\"ack_client_meta\":{\"conversation_id\":"+strconv.Quote(outConv)+",\"section_id\":"+strconv.Quote(secID)+",\"bot_message_index\":"+itoa(botIdx)+"},\"query_list\":[{\"question_id\":\"q1\",\"message_index\":"+itoa(qIdx)+"}]}\n\n")
		_, _ = io.WriteString(w, "event: FULL_MSG_NOTIFY\ndata: {\"message\":{\"section_id\":"+strconv.Quote(secID)+",\"index_in_conv\":"+itoa(botIdx)+"}}\n\n")
		switch turnSeq {
		case 1:
			_, _ = io.WriteString(w, "event: CHUNK_DELTA\ndata: {\"text\":\"<tool_call>{\\\"name\\\":\\\"Read\\\",\\\"arguments\\\":{\\\"path\\\":\\\"a.go\\\"}}</tool_call>\"}\n\n")
		case 2:
			_, _ = io.WriteString(w, "event: CHUNK_DELTA\ndata: {\"text\":\"已读取 a.go\"}\n\n")
		default:
			_, _ = io.WriteString(w, "event: CHUNK_DELTA\ndata: {\"text\":\"我是豆包工作助手\"}\n\n")
		}
		_, _ = io.WriteString(w, "event: SSE_REPLY_END\ndata: {\"end_type\":1,\"msg_finish_attr\":{\"brief\":\"\"}}\n\n")
	}))
	defer srv.Close()

	p := New(50, 10)
	p.apiOrigin = srv.URL
	p.http = srv.Client()
	p.streamHTTP = srv.Client()

	acct := &model.Account{UID: "u-conv", WebCookie: "sessionid=s; s_v_web_id=fp"}
	ctx := provider.WithSessionKey(context.Background(), "conv:zcode-window-1")

	extractPrompt := func(pl map[string]any) string {
		msgs, _ := pl["messages"].([]any)
		m0, _ := msgs[0].(map[string]any)
		cbs, _ := m0["content_block"].([]any)
		b0, _ := cbs[0].(map[string]any)
		ct, _ := b0["content"].(map[string]any)
		tb, _ := ct["text_block"].(map[string]any)
		s, _ := tb["text"].(string)
		return s
	}

	// 第 1 轮：新建会话（conversation_id=""、need_create_conversation=true），注入 System 与 <tools>
	req1 := `{
		"model":"deepseek-v4.1-flash",
		"stream":true,
		"messages":[
			{"role":"system","content":"You are ZCode."},
			{"role":"user","content":"帮我读一下 a.go"}
		],
		"tools":[{"type":"function","function":{"name":"Read","description":"Read file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]
	}`
	r1, err := p.ChatStream(ctx, acct, "deepseek-v4.1-flash", []byte(req1))
	if err != nil {
		t.Fatalf("turn 1 err: %v", err)
	}
	_, _ = io.ReadAll(r1.Body)
	r1.Body.Close()

	cm1 := payloads[0]["client_meta"].(map[string]any)
	opt1 := payloads[0]["option"].(map[string]any)
	if cm1["conversation_id"] != "" || cm1["local_conversation_id"] == "" || opt1["need_create_conversation"] != true {
		t.Fatalf("第 1 轮应新建会话: client_meta=%+v option=%+v", cm1, opt1)
	}
	if !strings.Contains(extractPrompt(payloads[0]), "<tools>") {
		t.Fatalf("第 1 轮应注入 <tools> 定义")
	}

	// 第 2 轮（回传 tool_result）：必须复用同一个 conv-zcode-1，不新建会话、不重复发送 <tools> 与旧轮次
	req2 := `{
		"model":"deepseek-v4.1-flash",
		"stream":true,
		"messages":[
			{"role":"system","content":"You are ZCode."},
			{"role":"user","content":"帮我读一下 a.go"},
			{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"Read","arguments":"{\"path\":\"a.go\"}"}}]},
			{"role":"tool","tool_call_id":"call_1","name":"Read","content":"package main"}
		],
		"tools":[{"type":"function","function":{"name":"Read","description":"Read file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]
	}`
	r2, err := p.ChatStream(ctx, acct, "deepseek-v4.1-flash", []byte(req2))
	if err != nil {
		t.Fatalf("turn 2 err: %v", err)
	}
	_, _ = io.ReadAll(r2.Body)
	r2.Body.Close()

	cm2 := payloads[1]["client_meta"].(map[string]any)
	opt2 := payloads[1]["option"].(map[string]any)
	if cm2["conversation_id"] != "conv-zcode-1" || cm2["local_conversation_id"] != "" || cm2["last_section_id"] != "sec-1" || cm2["last_message_index"] != float64(2) {
		t.Fatalf("第 2 轮应复用 conv-zcode-1 并携带 section/index: %+v", cm2)
	}
	if opt2["need_create_conversation"] != false || opt2["conversation_init_ext"] != nil || opt2["conversation_mode"] != nil {
		t.Fatalf("第 2 轮续接不应携带新建会话字段: %+v", opt2)
	}
	p2Text := extractPrompt(payloads[1])
	if strings.Contains(p2Text, "<tools>") || strings.Contains(p2Text, "帮我读一下 a.go") || !strings.Contains(p2Text, "package main") {
		t.Fatalf("第 2 轮应仅发送增量 tool_result 而非全量历史: %q", p2Text)
	}

	// 第 3 轮（普通多轮追问「你是谁」）：继续复用同一个 conv-zcode-1，且仅发送纯增量文本「你是谁」
	req3 := `{
		"model":"deepseek-v4.1-flash",
		"stream":false,
		"messages":[
			{"role":"system","content":"You are ZCode."},
			{"role":"user","content":"帮我读一下 a.go"},
			{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"Read","arguments":"{\"path\":\"a.go\"}"}}]},
			{"role":"tool","tool_call_id":"call_1","name":"Read","content":"package main"},
			{"role":"assistant","content":"已读取 a.go"},
			{"role":"user","content":"你是谁"}
		],
		"tools":[{"type":"function","function":{"name":"Read","description":"Read file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]
	}`
	r3, err := p.ChatStream(ctx, acct, "deepseek-v4.1-flash", []byte(req3))
	if err != nil {
		t.Fatalf("turn 3 err: %v", err)
	}
	_, _ = io.ReadAll(r3.Body)
	r3.Body.Close()

	cm3 := payloads[2]["client_meta"].(map[string]any)
	if cm3["conversation_id"] != "conv-zcode-1" || cm3["last_section_id"] != "sec-2" || cm3["last_message_index"] != float64(4) {
		t.Fatalf("第 3 轮应继续复用 conv-zcode-1: %+v", cm3)
	}
	if got3 := extractPrompt(payloads[2]); got3 != "你是谁" {
		t.Fatalf("第 3 轮普通追问应只发原文 \"你是谁\", 实际 %q", got3)
	}

	// 第 4 轮：模拟用户在豆包侧边栏删除了 conv-zcode-1，续接报错后应自动回退新建会话并补全完整上下文
	failContinuedOnce = true
	req4 := `{
		"model":"deepseek-v4.1-flash",
		"stream":false,
		"messages":[
			{"role":"system","content":"You are ZCode."},
			{"role":"user","content":"帮我读一下 a.go"},
			{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"Read","arguments":"{\"path\":\"a.go\"}"}}]},
			{"role":"tool","tool_call_id":"call_1","name":"Read","content":"package main"},
			{"role":"assistant","content":"已读取 a.go"},
			{"role":"user","content":"你是谁"},
			{"role":"assistant","content":"我是豆包工作助手"},
			{"role":"user","content":"总结一下刚才读取的文件"}
		],
		"tools":[{"type":"function","function":{"name":"Read","description":"Read file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]
	}`
	r4, err := p.ChatStream(ctx, acct, "deepseek-v4.1-flash", []byte(req4))
	if err != nil {
		t.Fatalf("turn 4 fallback err: %v", err)
	}
	_, _ = io.ReadAll(r4.Body)
	r4.Body.Close()
	if len(payloads) != 5 {
		t.Fatalf("第 4 轮应包含 1 次续接探测 + 1 次新建兜底共 5 次请求，实际 %d", len(payloads))
	}
	cmFallback := payloads[4]["client_meta"].(map[string]any)
	if cmFallback["conversation_id"] != "" || !strings.Contains(extractPrompt(payloads[4]), "package main") {
		t.Fatalf("回退新建会话应携带完整历史上下文: %+v", cmFallback)
	}
}
