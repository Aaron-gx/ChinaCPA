package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"chinacpa/internal/model"
	"chinacpa/internal/pool"
	"chinacpa/internal/provider"
	"chinacpa/internal/store"
)

// TestAggregateToolCalls 工具调用分片按 index 合并。
func TestAggregateToolCalls(t *testing.T) {
	sse := "" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get\",\"arguments\":\"{\\\"a\\\"\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\":1}\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_2\",\"type\":\"function\",\"function\":{\"name\":\"set\",\"arguments\":\"{\\\"b\\\":2}\"}}]}}]}\n\n" +
		"data: [DONE]\n\n"
	out, _, _, err := provider.AggregateOpenAISSE(strings.NewReader(sse), "pub-m")
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	var resp struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("unmarshal: %v (out=%s)", err, out)
	}
	tc := resp.Choices[0].Message.ToolCalls
	if len(tc) != 2 {
		t.Fatalf("期望 2 个合并后的工具调用，实际 %d: %+v", len(tc), tc)
	}
	if tc[0].ID != "call_1" || tc[0].Function.Name != "get" || tc[0].Function.Arguments != "{\"a\":1}" {
		t.Fatalf("工具调用 0 合并错误: %+v", tc[0])
	}
	if tc[1].ID != "call_2" || tc[1].Function.Arguments != "{\"b\":2}" {
		t.Fatalf("工具调用 1 合并错误: %+v", tc[1])
	}
	if resp.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("有工具调用且无 content 时应 finish=tool_calls，实际 %q", resp.Choices[0].FinishReason)
	}
}

// TestAggregateContent 普通文本聚合 + usage 保留。
func TestAggregateContent(t *testing.T) {
	sse := "" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"你\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"好\"}}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	out, _, finish, err := provider.AggregateOpenAISSE(strings.NewReader(sse), "m")
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Choices[0].Message.Content != "你好" {
		t.Fatalf("内容聚合错误: %q", resp.Choices[0].Message.Content)
	}
	if resp.Usage.PromptTokens != 10 || resp.Usage.CompletionTokens != 2 {
		t.Fatalf("usage 保留错误: %+v", resp.Usage)
	}
	if finish != "stop" {
		t.Fatalf("finish 错误: %q", finish)
	}
}

// TestSessionKeyConversationIsolationAndStability 验证：
//  1. 同一对话跨多轮（含每轮变化的 x-anthropic-billing-header）生成完全相同的 sessionKey；
//  2. 共用同一 metadata.user_id 的两个窗口/子 Agent 生成不同的 sessionKey，并在多账号池中分流到不同空闲账号；
//  3. 显式 prompt_cache_key 与 X-Conversation-ID 头优先生效。
func TestSessionKeyConversationIsolationAndStability(t *testing.T) {
	turn1 := []byte(`{
		"model": "deepseek-flash",
		"system": [
			{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.0; cch=11111;"},
			{"type": "text", "text": "You are a coding assistant."}
		],
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "分析项目架构"}]}
		],
		"metadata": {"user_id": "zcode-shared-user"}
	}`)
	turn2 := []byte(`{
		"model": "deepseek-flash",
		"system": [
			{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.0; cch=99999;"},
			{"type": "text", "text": "You are a coding assistant."}
		],
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "分析项目架构"}]},
			{"role": "assistant", "content": [{"type": "thinking", "thinking": "先读目录"}, {"type": "tool_use", "id": "t1", "name": "ls", "input": {}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "t1", "content": "main.go"}]}
		],
		"metadata": {"user_id": "zcode-shared-user"}
	}`)
	window2 := []byte(`{
		"model": "deepseek-flash",
		"system": [
			{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.0; cch=22222;"},
			{"type": "text", "text": "You are a coding assistant."}
		],
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "修复 WorkBuddy 缓存消耗问题"}]}
		],
		"metadata": {"user_id": "zcode-shared-user"}
	}`)

	k1 := sessionKeyOf(turn1)
	k2 := sessionKeyOf(turn2)
	kw2 := sessionKeyOf(window2)
	if k1 == "" || k1 != k2 {
		t.Fatalf("同一对话多轮 sessionKey 必须一致: turn1=%q turn2=%q", k1, k2)
	}
	if k1 == kw2 {
		t.Fatalf("共用 metadata.user_id 的不同对话应生成不同 sessionKey: %q == %q", k1, kw2)
	}

	// 验证双账号池：窗口 1 在进行中（Acquire）时，窗口 2 自动落到空闲的第二个账号
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	_ = st.SaveAccount(&model.Account{Provider: "workbuddy", UID: "acct-1"})
	_ = st.SaveAccount(&model.Account{Provider: "workbuddy", UID: "acct-2"})
	pl, err := pool.New(st, nil)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	a1, err := pl.Pick("workbuddy", "deepseek-v4.1-flash", k1, nil)
	if err != nil {
		t.Fatalf("pick 1: %v", err)
	}
	pl.Acquire(a1)
	defer pl.Release(a1)
	a2, err := pl.Pick("workbuddy", "deepseek-v4.1-flash", kw2, nil)
	if err != nil {
		t.Fatalf("pick 2: %v", err)
	}
	if a1.UID == a2.UID {
		t.Fatalf("并发第二窗口应分流到空闲账号，实际均落到 %s", a1.UID)
	}

	// 显式请求头与 prompt_cache_key 优先
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("X-Conversation-ID", "conv-explicit-123")
	if got := sessionKeyOfRequest(req, turn1); got != "cid:conv-explicit-123" {
		t.Fatalf("显式 X-Conversation-ID 头应优先，实际 %q", got)
	}
	if got := sessionKeyOf([]byte(`{"prompt_cache_key":"pck-abc","messages":[{"role":"user","content":"hi"}]}`)); got != "pck:pck-abc" {
		t.Fatalf("显式 prompt_cache_key 应优先，实际 %q", got)
	}
}

type captureProvider struct {
	mu      sync.Mutex
	skeys   []string
	bodies  [][]byte
}

func (c *captureProvider) ID() string          { return "workbuddy" }
func (c *captureProvider) DisplayName() string { return "workbuddy" }
func (c *captureProvider) StartLogin(context.Context, string) (*model.LoginSession, error) {
	return nil, provider.ErrNotSupported
}
func (c *captureProvider) PollLogin(context.Context, *model.LoginSession) (*model.PollResult, error) {
	return nil, provider.ErrNotSupported
}
func (c *captureProvider) ImportCredential(context.Context, string) (*model.Account, error) {
	return nil, provider.ErrNotSupported
}
func (c *captureProvider) RefreshToken(context.Context, *model.Account) (bool, error) {
	return false, nil
}
func (c *captureProvider) Quota(context.Context, *model.Account) (*model.QuotaInfo, error) {
	return nil, provider.ErrNotSupported
}
func (c *captureProvider) Checkin(context.Context, *model.Account) (*model.CheckinResult, error) {
	return nil, provider.ErrNotSupported
}
func (c *captureProvider) Models(context.Context, *model.Account) ([]model.ModelInfo, error) {
	return []model.ModelInfo{{ID: "deepseek-v4.1-flash", Provider: "workbuddy"}}, nil
}
func (c *captureProvider) ChatStream(ctx context.Context, _ *model.Account, _ string, body []byte) (*provider.ChatResult, error) {
	c.mu.Lock()
	c.skeys = append(c.skeys, provider.SessionKeyFromContext(ctx))
	c.bodies = append(c.bodies, append([]byte(nil), body...))
	c.mu.Unlock()
	sse := "data: {\"id\":\"1\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"1\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":5,\"total_tokens\":105,\"prompt_tokens_details\":{\"cached_tokens\":90}}}\n\n" +
		"data: [DONE]\n\n"
	return &provider.ChatResult{
		Body:        io.NopCloser(strings.NewReader(sse)),
		ContentType: "text/event-stream",
	}, nil
}

// TestClaudeMessagesPreservesThinkingAndPropagatesSession 验证 /v1/messages 保留无签名历史 thinking 为 reasoning_content，并向 provider 传递会话标识。
func TestClaudeMessagesPreservesThinkingAndPropagatesSession(t *testing.T) {
	cp := &captureProvider{}
	g, _ := newGateway(t, cp)
	mux := http.NewServeMux()
	g.Register(mux, "")

	payload := []byte(`{
		"model": "workbuddy:deepseek-v4.1-flash",
		"max_tokens": 1024,
		"stream": false,
		"messages": [
			{"role": "user", "content": "排查问题"},
			{"role": "assistant", "content": [
				{"type": "thinking", "thinking": "先看 workbuddy.go 的会话头实现"},
				{"type": "tool_use", "id": "call_1", "name": "read_file", "input": {"path": "workbuddy.go"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "call_1", "content": "package workbuddy"}
			]}
		],
		"metadata": {"user_id": "zcode-user"}
	}`)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(payload))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /v1/messages 失败: status=%d body=%s", w.Code, w.Body.String())
	}
	if len(cp.bodies) != 1 || cp.skeys[0] == "" {
		t.Fatalf("期望捕获 1 次调用且带非空 sessionKey，实际 bodies=%d skeys=%v", len(cp.bodies), cp.skeys)
	}
	outBody := string(cp.bodies[0])
	if !strings.Contains(outBody, `"reasoning_content":"先看 workbuddy.go 的会话头实现"`) {
		t.Fatalf("历史 thinking 应保留为 reasoning_content 以维持前缀缓存连续，实际出站体: %s", outBody)
	}
}
