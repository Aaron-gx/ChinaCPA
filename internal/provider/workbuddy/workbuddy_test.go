package workbuddy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"chinacpa/internal/model"
	"chinacpa/internal/provider"
)

// riskGateBody 是智谱实际返回的报文（截断形式，字段顺序与线上一致）。
const riskGateBody = `{"code":11128,"msg":"Illegal API invocation from an unapproved channel","requestId":"702ee7cde0a8c23c85eec6f435d7aa47","displayMsg":{"en":"Request blocked. Please send it again","zh":"请求被拦截，请重新发送"}}`

// TestClassifyHTTPRiskGate 线上 11128 走的是 HTTP 400 分支（错误体为原始 JSON），
// 必须被识别为可重试的风控闸门，而不是普通客户端错误。
func TestClassifyHTTPRiskGate(t *testing.T) {
	pe := classifyHTTP(http.StatusBadRequest, []byte(riskGateBody))
	if !pe.Retryable {
		t.Fatalf("11128 应标记 Retryable，实际 %+v", pe)
	}
	if pe.Kind == provider.ErrAuth {
		t.Fatal("11128 不是凭证问题，ErrAuth 会把账号标记需重新登录")
	}
	if pe.Code != "11128" {
		t.Fatalf("Code = %q, want 11128", pe.Code)
	}
}

// TestClassifyBizRiskGate 业务码分支同样命中，且优先于 11140/illegal 判定。
func TestClassifyBizRiskGate(t *testing.T) {
	pe := classifyBiz(11128, "Illegal API invocation from an unapproved channel")
	if !pe.Retryable || pe.Kind == provider.ErrAuth {
		t.Fatalf("业务码 11128 分类错误: %+v", pe)
	}
	// 报文含大写 Illegal，若先走 illegal 分支会被误判成 ErrAuth
	if strings.Contains(pe.Msg, "凭证") {
		t.Fatalf("不应给出凭证类提示: %q", pe.Msg)
	}
}

// TestClassifyBizIllegalCaseInsensitive 凭证类 illegal 报文大小写都要能识别。
func TestClassifyBizIllegalCaseInsensitive(t *testing.T) {
	for _, msg := range []string{"illegal request", "Illegal Request", "ILLEGAL"} {
		pe := classifyBiz(11140, msg)
		if pe.Kind != provider.ErrAuth {
			t.Errorf("classifyBiz(11140, %q).Kind = %v, want ErrAuth", msg, pe.Kind)
		}
	}
}

// TestClassifyUnaffected 其他错误分类不受影响（防回归）。
func TestClassifyUnaffected(t *testing.T) {
	if pe := classifyHTTP(http.StatusUnauthorized, []byte(`{"msg":"nope"}`)); pe.Kind != provider.ErrAuth {
		t.Errorf("401 应为 ErrAuth，实际 %v", pe.Kind)
	}
	if pe := classifyHTTP(http.StatusTooManyRequests, nil); pe.Kind != provider.ErrRate {
		t.Errorf("429 应为 ErrRate，实际 %v", pe.Kind)
	}
	if pe := classifyHTTP(http.StatusServiceUnavailable, nil); pe.Kind != provider.ErrUpstream {
		t.Errorf("503 应为 ErrUpstream，实际 %v", pe.Kind)
	}
	if pe := classifyHTTP(http.StatusBadRequest, []byte(`{"msg":"bad param"}`)); pe.Kind != provider.ErrClient {
		t.Errorf("普通 400 应为 ErrClient，实际 %v", pe.Kind)
	}
	if pe := classifyBiz(10001, "今天已签到"); pe.Kind != provider.ErrNone {
		t.Errorf("10001 应为 ErrNone，实际 %v", pe.Kind)
	}
	if pe := classifyBiz(12153, "token expired"); pe.Kind != provider.ErrAuth {
		t.Errorf("12153 应为 ErrAuth，实际 %v", pe.Kind)
	}
	// 普通客户端错误不应被误标为可重试
	if pe := classifyHTTP(http.StatusBadRequest, []byte(`{"msg":"bad param"}`)); pe.Retryable {
		t.Error("普通 400 不应标记 Retryable")
	}
}

// TestConversationStabilityAndIsolation 验证：
//  1. 同一会话多轮请求携带完全相同的 32 位 X-Conversation-ID 与 <=64 字符的会话级 prompt_cache_key，但 X-Request-ID 每轮唯一；
//  2. 同一账号下的不同并发会话生成互不冲突的 X-Conversation-ID 与 prompt_cache_key；
//  3. 国产推理模型保留 reasoning_content，GPT/o 系列剥离 reasoning_content。
func TestConversationStabilityAndIsolation(t *testing.T) {
	var gotConvIDs, gotReqIDs, gotCacheKeys []string
	var gotBodies []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotConvIDs = append(gotConvIDs, r.Header.Get("X-Conversation-ID"))
		gotReqIDs = append(gotReqIDs, r.Header.Get("X-Request-ID"))
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		pck, _ := obj["prompt_cache_key"].(string)
		gotCacheKeys = append(gotCacheKeys, pck)
		gotBodies = append(gotBodies, string(raw))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	// 通过 rewriteChatBody + conversationID + chatHeaders 直接核验协议细节
	p := New("cn")
	acct := &model.Account{Provider: "workbuddy", UID: "c588762d-c9bb-4dda-b735-47d07e9d97b9", AccessToken: "tok"}

	sendSim := func(sessKey, mdl, body string) {
		ctx := provider.WithSessionKey(context.Background(), sessKey)
		convID, ok := conversationID(acct.UID, provider.SessionKeyFromContext(ctx), []byte(body))
		cacheConv := ""
		if ok {
			cacheConv = convID
		}
		rewritten := rewriteChatBody([]byte(body), mdl, acct.UID, cacheConv)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v2/chat/completions", strings.NewReader(string(rewritten)))
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		p.chatHeaders(req, acct, convID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do req: %v", err)
		}
		resp.Body.Close()
	}

	bodyTurn1 := `{"messages":[{"role":"user","content":"会话A第1轮"}]}`
	bodyTurn2 := `{"messages":[{"role":"user","content":"会话A第1轮"},{"role":"assistant","content":"","reasoning_content":"思考过程","tool_calls":[{"id":"c1","type":"function","function":{"name":"ls","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"ok"}]}`
	bodySessB := `{"messages":[{"role":"user","content":"会话B并发任务"}]}`

	sendSim("conv:session-a", "deepseek-v4.1-flash", bodyTurn1)
	sendSim("conv:session-a", "deepseek-v4.1-flash", bodyTurn2)
	sendSim("conv:session-b", "deepseek-v4.1-flash", bodySessB)
	sendSim("conv:session-gpt", "gpt-6-astra", bodyTurn2)

	if len(gotConvIDs[0]) != 32 || gotConvIDs[0] != gotConvIDs[1] {
		t.Fatalf("同一会话多轮 X-Conversation-ID 应恒定为 32 hex: %q vs %q", gotConvIDs[0], gotConvIDs[1])
	}
	if gotReqIDs[0] == gotReqIDs[1] {
		t.Fatalf("每轮 X-Request-ID 应独立随机: %q", gotReqIDs[0])
	}
	if gotCacheKeys[0] == "" || len(gotCacheKeys[0]) > 64 || gotCacheKeys[0] != gotCacheKeys[1] {
		t.Fatalf("同一会话 prompt_cache_key 应一致且 <=64 字符: %q vs %q", gotCacheKeys[0], gotCacheKeys[1])
	}
	if gotConvIDs[0] == gotConvIDs[2] || gotCacheKeys[0] == gotCacheKeys[2] {
		t.Fatalf("同账号并发会话 B 必须隔离会话头与缓存键: conv=%q/%q pck=%q/%q",
			gotConvIDs[0], gotConvIDs[2], gotCacheKeys[0], gotCacheKeys[2])
	}
	if !strings.Contains(gotBodies[1], `"reasoning_content":"思考过程"`) {
		t.Fatalf("deepseek 模型应保留 reasoning_content: %s", gotBodies[1])
	}
	if strings.Contains(gotBodies[3], `"reasoning_content"`) {
		t.Fatalf("gpt 系列模型应剥离 reasoning_content: %s", gotBodies[3])
	}
}
