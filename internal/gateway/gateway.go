// Package gateway OpenAI 兼容网关：/v1/models 与 /v1/chat/completions。
// 模型路由（provider 前缀或裸名模糊匹配）、多账号轮询失败转移、
// SSE 透传/转换、流内 usage 提取落账。
package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"chinacpa/internal/model"
	"chinacpa/internal/pool"
	"chinacpa/internal/provider"
	"chinacpa/internal/reqlog"
	"chinacpa/internal/usage"
	"chinacpa/internal/util"
	"github.com/tidwall/gjson"
)

// Gateway 网关。
type Gateway struct {
	pool       *pool.Pool
	usage      *usage.Tracker
	qwenProv   qwenCounter
	rlog       *reqlog.DB
	videoTasks *videoTaskStore // 视频生成任务表（内存态）
	// apiKey 网关 /v1/* Bearer 密钥（原子存储，支持面板热更换即时生效）
	apiKey atomic.Value // string

	// OnUsageRecorded 成功记录用量后的回调（用于触发 SSE 实时推流）
	OnUsageRecorded func()

	// sleep 退避等待（测试可替换，生产为 time.Sleep）。
	sleep func(time.Duration)
}

// 风控闸门退避重试策略：整条渠道链都失败且失败原因含风控闸门时，
// 延迟后把整条链再跑一遍。同一请求立刻重发会命中相同判定（上游返回同一
// requestId），故必须退避；只重试一次，避免把风控打成封号信号。
const (
	riskGateRetryDelay = 3 * time.Second
)

// qwenCounter Qwen 本地请求计数的最小接口（解耦）。
type qwenCounter interface {
	CountRequest(uid string)
}

// New 构造。
func New(p *pool.Pool, u *usage.Tracker) *Gateway {
	return &Gateway{pool: p, usage: u, videoTasks: &videoTaskStore{tasks: map[string]*videoTask{}}, sleep: time.Sleep}
}

// SetQwenCounter 注入 Qwen 计数器。
func (g *Gateway) SetQwenCounter(c qwenCounter) { g.qwenProv = c }

// SetReqLog 注入请求日志（nil = 不记录）。
func (g *Gateway) SetReqLog(l *reqlog.DB) { g.rlog = l }

// logReq 记录一条请求日志（费用按对外模型单价估算）。client 为请求来源客户端类型。
func (g *Gateway) logReq(proto, pubModel, pid, uid, client string, stream bool, u *usageSnapshot, ok bool, errMsg string, attempts []string, firstMS, totalMS int64, reported, finish string) {
	if g.rlog == nil {
		return
	}
	e := reqlog.Entry{
		Protocol: proto, Model: pubModel, Provider: pid, Account: uid,
		Stream: stream, OK: ok, Error: errMsg, Attempts: attempts,
		FirstMS: firstMS, TotalMS: totalMS, ReportedModel: reported, Finish: finish,
		Client: client,
	}
	if u != nil {
		e.PromptTokens = u.PromptTokens
		e.CompletionTokens = u.CompletionTokens
		e.TotalTokens = u.TotalTokens
		e.CacheTokens = u.cacheTokens()
		e.CostCNY = g.usage.CostWithCache(pubModel, e.PromptTokens, e.CompletionTokens, e.CacheTokens)
	}
	g.rlog.Add(e)
}

// Register 挂载到 mux（调用方保证 /v1 前缀）。authKey 为初始密钥，
// 之后可通过 SetAPIKey 热更换（鉴权实时读取原子值，无需重启）。
func (g *Gateway) Register(mux *http.ServeMux, authKey string) {
	g.apiKey.Store(authKey)
	mux.HandleFunc("/v1/models", g.auth(g.handleModels))
	mux.HandleFunc("/v1/chat/completions", g.auth(g.handleChat))
	mux.HandleFunc("/v1/responses", g.auth(g.handleResponses))
	mux.HandleFunc("/v1/messages", g.auth(g.handleClaudeMessages))
	g.registerMedia(mux) // 图片 / 视频（含火山方舟 /api/v3 路径）
}

// SetAPIKey 热更换网关密钥（调用方负责持久化到 config.json）。
func (g *Gateway) SetAPIKey(k string) { g.apiKey.Store(k) }

// APIKey 当前网关密钥。
func (g *Gateway) APIKey() string {
	if v := g.apiKey.Load(); v != nil {
		return v.(string)
	}
	return ""
}

func (g *Gateway) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := g.APIKey()
		if key != "" {
			got := r.Header.Get("Authorization")
			got = strings.TrimPrefix(got, "Bearer ")
			if got != key {
				// 兼容 x-api-key（Anthropic 客户端习惯）
				if r.Header.Get("x-api-key") != key {
					writeErr(w, http.StatusUnauthorized, "invalid_api_key", "API 密钥错误（可在面板「服务密钥」处修改）")
					return
				}
			}
		}
		next(w, r)
	}
}

// ── /v1/models ───────────────────────────────────────────

// openAIStream 一次成功的 provider 调用（body 恒为 OpenAI 兼容 SSE 流）。
type openAIStream struct {
	acct        *model.Account
	pid         string
	body        io.ReadCloser
	contentType string  // 上游实际响应类型（text/event-stream / application/json）
	attempts    []string // 渠道尝试链路（含失败转移记录）
	client      string  // 请求来源客户端（实时链路可视化用）
	rel         *pool.Pool // 负载计数释放目标（nil = 不计负载）
	releaseOnce sync.Once
}

// release 释放账号负载计数与实时链路计数（幂等，覆盖所有消费出口）。
func (s *openAIStream) release() {
	if s.rel == nil || s.acct == nil {
		return
	}
	s.releaseOnce.Do(func() {
		s.rel.Release(s.acct)
		s.rel.LiveDown(s.client, s.pid)
	})
}

// peekStreamError 探测「HTTP 200 但错误内嵌在流里」的情况：
// 部分平台（Qoder 等）上游出错时不返回非 2xx，而是返回 200 + 错误事件流，
// 若不探测会吞掉跨渠道失败转移。返回消费掉的原始字节（需回放）、接续 reader
// （bufio 缓冲中可能已包含后续数据）、是否错误、错误消息。
func peekStreamError(rc io.ReadCloser) (peeked []byte, cont io.Reader, isErr bool, msg string) {
	br := bufio.NewReader(rc)
	var firstData []byte
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			peeked = append(peeked, line...)
			t := strings.TrimSpace(string(line))
			if t != "" {
				if strings.HasPrefix(t, "data:") {
					payload := strings.TrimSpace(strings.TrimPrefix(t, "data:"))
					if payload != "" && payload != "[DONE]" {
						firstData = []byte(payload)
						break
					}
				} else if strings.HasPrefix(t, "{") {
					// 非 SSE 的单行 JSON（非流式响应）
					firstData = []byte(t)
					break
				} else if !strings.HasPrefix(t, "event:") && !strings.HasPrefix(t, "retry:") && !strings.HasPrefix(t, ":") {
					break // 未知行，放行
				}
			}
		}
		if err != nil {
			break
		}
	}
	if firstData == nil {
		return peeked, br, false, ""
	}
	var probe struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(firstData, &probe) == nil && probe.Error != nil {
		return peeked, br, true, probe.Error.Message
	}
	return peeked, br, false, ""
}

// replayRC 回放探测期消费的字节后接续原流。
type replayRC struct {
	r      io.Reader
	closer io.Closer
}

func (p *replayRC) Read(b []byte) (int, error) { return p.r.Read(b) }
func (p *replayRC) Close() error               { return p.closer.Close() }

// sessionKeyOfRequest 从请求头与请求体提取「对话级」稳定标识（账号池黏性选号 + 下游会话缓存隔离用）：
//  1. 显式会话/缓存键优先：请求头 X-Conversation-ID / Conversation-Id，
//     请求体 prompt_cache_key / conversation_id / conversation.id / session_id / sessionId。
//  2. 对话起点锚点：ZCode / Claude Code 等客户端在多窗口、子 Agent、后台标题生成中常复用同一个
//     metadata.user_id（或完全不传 user_id），仅靠 user_id 会导致多会话挤在同一账号互相冲刷缓存；
//     因此将 user_id/user 与「去除动态归属头后的 system + 首条 user 消息」组合哈希，保证同一对话
//     跨百轮恒定、不同窗口/子 Agent 自动隔离并分流到空闲账号。
func sessionKeyOfRequest(r *http.Request, body []byte) string {
	if r != nil {
		for _, h := range []string{"X-Conversation-ID", "Conversation-Id"} {
			if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
				return "cid:" + v
			}
		}
	}
	return sessionKeyOf(body)
}

// sessionKeyOf 从请求体提取对话级稳定标识。
func sessionKeyOf(body []byte) string {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return ""
	}
	root := gjson.ParseBytes(body)
	if v := strings.TrimSpace(root.Get("prompt_cache_key").String()); v != "" {
		return "pck:" + v
	}
	for _, path := range []string{"conversation_id", "conversation.id", "session_id", "sessionId"} {
		if v := strings.TrimSpace(root.Get(path).String()); v != "" {
			return "cid:" + v
		}
	}
	userScope := strings.TrimSpace(root.Get("metadata.user_id").String())
	if userScope == "" {
		userScope = strings.TrimSpace(root.Get("user").String())
	}
	sysAnchor, firstUser := extractConversationAnchor(root)
	if firstUser != "" {
		sum := sha256.Sum256([]byte("cpa:conv:" + userScope + "\x00" + sysAnchor + "\x00" + firstUser))
		return "conv:" + hex.EncodeToString(sum[:16])
	}
	if userScope != "" {
		return "uid:" + userScope
	}
	return ""
}

// extractConversationAnchor 提取对话起点锚点（稳定的 system 指令 + 首条真实 user 消息文本）。
// 自动跳过 Claude Code 每轮变化的 x-anthropic-billing-header 归属块。
func extractConversationAnchor(root gjson.Result) (sysText, firstUser string) {
	var sysParts []string
	appendSys := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !util.IsClaudeCodeAttributionSystemText(s) {
			sysParts = append(sysParts, s)
		}
	}
	if inst := root.Get("instructions"); inst.Exists() && inst.Type == gjson.String {
		appendSys(inst.String())
	}
	if sys := root.Get("system"); sys.Exists() {
		if sys.Type == gjson.String {
			appendSys(sys.String())
		} else if sys.IsArray() {
			sys.ForEach(func(_, item gjson.Result) bool {
				if item.Type == gjson.String {
					appendSys(item.String())
				} else if item.Get("type").String() == "text" {
					appendSys(item.Get("text").String())
				}
				return true
			})
		}
	}
	if msgs := root.Get("messages"); msgs.IsArray() {
		inLeadingSys := true
		msgs.ForEach(func(_, m gjson.Result) bool {
			role := strings.ToLower(strings.TrimSpace(m.Get("role").String()))
			if inLeadingSys && (role == "system" || role == "developer") {
				appendSys(anchorContentText(m.Get("content"), false))
				return true
			}
			inLeadingSys = false
			if role == "user" && firstUser == "" {
				firstUser = anchorContentText(m.Get("content"), true)
				if firstUser != "" {
					return false
				}
			}
			return true
		})
	}
	if firstUser == "" {
		if inp := root.Get("input"); inp.Exists() {
			if inp.Type == gjson.String {
				firstUser = strings.TrimSpace(inp.String())
			} else if inp.IsArray() {
				inp.ForEach(func(_, item gjson.Result) bool {
					role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
					typ := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
					if role == "user" || (role == "" && typ == "message") {
						firstUser = anchorContentText(item.Get("content"), true)
						if firstUser != "" {
							return false
						}
					}
					return true
				})
			}
		}
	}
	return strings.Join(sysParts, "\n"), firstUser
}

func anchorContentText(content gjson.Result, fallbackRawLen bool) string {
	if !content.Exists() {
		return ""
	}
	if content.Type == gjson.String {
		return strings.TrimSpace(content.String())
	}
	if !content.IsArray() {
		return ""
	}
	var parts []string
	content.ForEach(func(_, p gjson.Result) bool {
		switch p.Get("type").String() {
		case "text", "input_text", "output_text", "":
			if p.Type == gjson.String {
				if t := strings.TrimSpace(p.String()); t != "" && !util.IsClaudeCodeAttributionSystemText(t) {
					parts = append(parts, t)
				}
			} else if t := strings.TrimSpace(p.Get("text").String()); t != "" && !util.IsClaudeCodeAttributionSystemText(t) {
				parts = append(parts, t)
			}
		}
		return true
	})
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	if fallbackRawLen && len(content.Raw) > 2 {
		return "rawlen:" + strconv.Itoa(len(content.Raw))
	}
	return ""
}

// tryProviderStream 单渠道调用：该 provider 内账号轮询直到成功。
// 失败返回聚合错误信息与账号级尝试轨迹（不写响应，供上层跨渠道重试）。
// trail 形如 "a4ad5f80 ✗429…; f029fc7a ✗429…"，写入请求日志的失败转移链路，
// 让「渠道内切账号」在面板上可见。
func (g *Gateway) tryProviderStream(ctx context.Context, pid, mname string, body []byte, sessionKey, client string, accounts []string) (*openAIStream, *provider.Error, int, []byte, string) {
	pr, ok := g.pool.Provider(pid)
	if !ok {
		return nil, &provider.Error{Kind: provider.ErrClient, Msg: "未知平台 " + pid}, 0, nil, ""
	}
	var lastStatus int
	var lastBody []byte
	var lastErr *provider.Error
	var failTrail []string
	addTrail := func(uid string, note string) {
		failTrail = append(failTrail, uidShort(uid)+" ✗"+note)
	}
	tried := map[string]bool{}
	for {
		a, perr := g.pool.Pick(pid, mname, sessionKey, accounts)
		if perr != nil {
			break
		}
		if tried[a.UID] {
			break
		}
		tried[a.UID] = true
		if _, terr := g.pool.EnsureFreshToken(ctx, a); terr != nil {
			lastErr = provider.AsError(terr)
			addTrail(a.UID, lastErr.Error())
			continue
		}
		pctx := provider.WithSessionKey(ctx, sessionKey)
		res, cerr := pr.ChatStream(pctx, a, mname, body)
		if cerr != nil {
			g.pool.MarkError(a, mname, cerr)
			lastErr = provider.AsError(cerr)
			addTrail(a.UID, lastErr.Error())
			continue
		}
		if res.Err != nil || res.Status >= 400 {
			note := ""
			if res.Err != nil {
				g.pool.MarkError(a, mname, res.Err)
				lastErr = res.Err
				note = res.Err.Error()
			} else {
				note = fmt.Sprintf("HTTP %d", res.Status)
				if lastErr == nil {
					lastErr = &provider.Error{Kind: provider.ErrUpstream, Status: res.Status, Msg: note}
				}
			}
			if res.Body != nil {
				res.Body.Close()
			}
			lastStatus, lastBody = res.Status, res.RespBody
			addTrail(a.UID, note)
			continue
		}
		// 200 但错误内嵌流首行（Qoder 等）：探测以实现账号/渠道级失败转移
		if res.Body != nil {
			peeked, cont, isErr, emsg := peekStreamError(res.Body)
			if isErr {
				pe := &provider.Error{Kind: provider.ErrUpstream, Msg: "上游流内错误: " + emsg}
				g.pool.MarkError(a, mname, pe)
				lastErr = pe
				res.Body.Close()
				addTrail(a.UID, pe.Error())
				continue
			}
			if len(peeked) > 0 {
				res.Body = &replayRC{r: io.MultiReader(bytes.NewReader(peeked), cont), closer: res.Body}
			}
		}
		g.pool.MarkSuccess(a, mname)
		if pid == "qwen" && g.qwenProv != nil {
			g.qwenProv.CountRequest(a.UID)
		}
		trail := ""
		if len(failTrail) > 0 {
			trail = "账号 " + uidShort(a.UID) + "（跳过: " + strings.Join(failTrail, "; ") + "）"
		}
		// 标记账号占用：Pick 的实时负载信号依赖此计数，请求结束由 releaseOnce 释放
		g.pool.Acquire(a)
		g.pool.LiveUp(client, pid)
		return &openAIStream{acct: a, pid: pid, body: res.Body, contentType: res.ContentType, client: client, rel: g.pool}, nil, 0, nil, trail
	}
	if lastErr == nil {
		lastErr = &provider.Error{Kind: provider.ErrUpstream, Msg: fmt.Sprintf("平台 %s 无可用账号", pid)}
	}
	trail := ""
	if len(failTrail) > 0 {
		trail = "账号尝试: " + strings.Join(failTrail, "; ")
	}
	return nil, lastErr, lastStatus, lastBody, trail
}

// uidShort 账号短标识（日志用）。
func uidShort(uid string) string {
	if len(uid) > 8 {
		return uid[:8]
	}
	return uid
}

// callRoutedStream 多渠道失败转移：按路由顺序尝试渠道，每渠道内部再账号轮询。
// proto: chat / responses / messages（请求日志用）。失败时已写错误响应，返回 nil。
func (g *Gateway) callRoutedStream(ctx context.Context, w http.ResponseWriter, route *pool.Route, body []byte, proto, sessionKey, client string) *openAIStream {
	t0 := time.Now()
	var attempts []string
	var st *openAIStream
	var lastErr *provider.Error
	var lastStatus int
	var lastBody []byte
	var gateHit bool
	st, lastErr, lastStatus, lastBody, gateHit, attempts = g.tryRouteChannels(ctx, route, body, sessionKey, client, attempts)
	if st == nil && gateHit && ctx.Err() == nil {
		attempts = append(attempts, fmt.Sprintf("风控闸门：退避 %s 后重试整链", riskGateRetryDelay))
		g.backoff(riskGateRetryDelay)
		if ctx.Err() == nil {
			var retryErr *provider.Error
			var retryStatus int
			var retryBody []byte
			st, retryErr, retryStatus, retryBody, _, attempts = g.tryRouteChannels(ctx, route, body, sessionKey, client, attempts)
			if st == nil {
				lastErr, lastStatus, lastBody = retryErr, retryStatus, retryBody
			}
		}
	}
	if st != nil {
		return st
	}
	msg := "上游调用失败"
	if lastErr != nil && lastErr.Error() != "" {
		msg = lastErr.Error()
	} else if len(lastBody) > 0 {
		msg = string(lastBody[:min(300, len(lastBody))])
	}
	status := http.StatusBadGateway
	if lastStatus > 0 {
		status = lastStatus
	} else if lastErr != nil && lastErr.Status > 0 {
		status = lastErr.Status
	}
	if proto == "messages" {
		anthType := "api_error"
		if status == http.StatusBadRequest {
			anthType = "invalid_request_error"
		} else if status == http.StatusTooManyRequests {
			anthType = "rate_limit_error"
		}
		writeAnthropicErr(w, status, anthType, msg)
	} else {
		writeErr(w, status, "upstream_error", msg)
	}
	g.logReq(proto, route.Public, "", "", client, false, nil, false, msg, attempts, 0, time.Since(t0).Milliseconds(), "", "")
	return nil
}

// tryRouteChannels 跑一遍整条渠道链：按顺序尝试，任一渠道成功即返回。
// gateHit 表示链上至少有一个渠道撞上风控闸门（可退避重试）。
// attempts 逐次追加，跨多次调用累积以便面板看到完整链路。
func (g *Gateway) tryRouteChannels(ctx context.Context, route *pool.Route, body []byte, sessionKey, client string, attempts []string) (st *openAIStream, lastErr *provider.Error, lastStatus int, lastBody []byte, gateHit bool, out []string) {
	out = attempts
	for _, ch := range route.Channels {
		if ctx.Err() != nil {
			break
		}
		s, err, status, respBody, trail := g.tryProviderStream(ctx, ch.PID, ch.Model, body, sessionKey, client, ch.Accounts)
		if s != nil {
			g.bumpChannel(route, ch, true)
			out = append(out, reqlog.Attempt(ch.PID, ch.Model, true, trail))
			s.attempts = out
			return s, nil, 0, nil, gateHit, out
		}
		g.bumpChannel(route, ch, false)
		note := ""
		if err != nil {
			note = err.Error()
			if provider.IsRetryable(err) {
				gateHit = true
			}
		}
		if trail != "" {
			if note != "" {
				note += "｜"
			}
			note += trail
		}
		out = append(out, reqlog.Attempt(ch.PID, ch.Model, false, note))
		lastErr, lastStatus, lastBody = err, status, respBody
	}
	return nil, lastErr, lastStatus, lastBody, gateHit, out
}

// backoff 退避等待（sleep 可注入，便于测试）。
func (g *Gateway) backoff(d time.Duration) {
	if g.sleep != nil {
		g.sleep(d)
		return
	}
	time.Sleep(d)
}

// bumpChannel 发布模型渠道调用计数。
func (g *Gateway) bumpChannel(route *pool.Route, ch pool.ChannelTarget, ok bool) {
	if !route.Published {
		return
	}
	if pm := g.pool.Published(); pm != nil {
		pm.BumpChannel(route.Public, ch.PID, ch.Model, ok)
	}
}

// callOpenAIStream 兼容旧签名：单渠道调用（失败已写响应）。
func (g *Gateway) callOpenAIStream(ctx context.Context, w http.ResponseWriter, pid, mname string, body []byte) *openAIStream {
	route := &pool.Route{Public: mname, Channels: []pool.ChannelTarget{{PID: pid, Model: mname}}}
	return g.callRoutedStream(ctx, w, route, body, "chat", sessionKeyOf(body), "")
}

func (g *Gateway) handleModels(w http.ResponseWriter, r *http.Request) {
	type om struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	// 发布模型优先：对外只暴露用户配置的模型
	if pm := g.pool.Published(); pm != nil && !pm.Empty() {
		data := []om{}
		for _, mo := range pm.Get().Models {
			owned := "chinacpa"
			if len(mo.Channels) > 0 {
				owned = mo.Channels[0].Provider
			}
			data = append(data, om{ID: mo.ID, Object: "model", OwnedBy: owned})
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
		return
	}
	all, err := g.pool.AllModels(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "models_error", err.Error())
		return
	}
	data := []om{}
	// 固定 provider 顺序（按注册序），保证裸名归属确定；同名模型仅暴露带前缀形态
	bareOwners := map[string]string{}
	for _, pid := range g.providerOrder() {
		ms := all[pid]
		if ms == nil {
			continue
		}
		for _, m := range ms {
			id := pid + ":" + m.ID
			data = append(data, om{ID: id, Object: "model", OwnedBy: pid})
			if owner, ok := bareOwners[m.ID]; ok && owner != pid {
				// 跨平台重名：裸名不暴露（裸名解析会报多命中）
				bareOwners[m.ID] = "*ambiguous*"
			} else if bareOwners[m.ID] != "*ambiguous*" {
				bareOwners[m.ID] = pid
			}
		}
	}
	// 追加裸名形态（仅唯一归属者）
	for mid, owner := range bareOwners {
		if owner == "*ambiguous*" {
			continue
		}
		data = append(data, om{ID: mid, Object: "model", OwnedBy: owner})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// providerOrder 固定 provider 遍历顺序（注册序），供 /v1/models 确定性输出。
func (g *Gateway) providerOrder() []string {
	provs := g.pool.Providers()
	out := make([]string, 0, len(provs))
	for _, pr := range provs {
		out = append(out, pr.ID())
	}
	return out
}

// ── /v1/chat/completions ─────────────────────────────────

type chatReq struct {
	Model  string          `json:"model"`
	Stream bool            `json:"stream"`
	Body   json.RawMessage `json:"-"`
}

func (g *Gateway) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST only")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read_body", err.Error())
		return
	}
	var cr chatReq
	if err := json.Unmarshal(body, &cr); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "请求体不是合法 JSON")
		return
	}
	skey := sessionKeyOfRequest(r, body)
	route, err := g.pool.ResolveRouteWithSession(r.Context(), cr.Model, skey)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "model_not_found", err.Error())
		return
	}
	// 类型错配守卫：图片/视频模型不能走对话端点（正确调用方式见提示）
	switch route.Type {
	case "image":
		writeErr(w, http.StatusBadRequest, "wrong_endpoint",
			"模型 "+route.Public+" 是图片生成模型：请用 POST /v1/images/generations（body 含 prompt），不是 /v1/chat/completions")
		return
	case "video":
		writeErr(w, http.StatusBadRequest, "wrong_endpoint",
			"模型 "+route.Public+" 是视频生成模型：请用 POST /api/v3/contents/generations/tasks（火山方舟任务协议），不是 /v1/chat/completions")
		return
	}
	t0 := time.Now()
	st := g.callRoutedStream(r.Context(), w, route, body, "chat", skey, clientFromUA(r.Header.Get("User-Agent")))
	if st == nil {
		return
	}
	ct := st.contentType
	if ct == "" {
		ct = "text/event-stream" // 上游未声明类型时按流式处理（兼容老通道）
	}
	defer st.release() // 请求结束释放账号负载计数
	res := &provider.ChatResult{Body: st.body, ContentType: ct}
	g.serve(w, r, res, st.pid, st.acct.UID, route.Public, cr.Stream, "chat", st.attempts, t0)
}

// serve 写出响应并提取 usage 落账。
// serve 写出响应并提取 usage 落账 + 请求日志。
func (g *Gateway) serve(w http.ResponseWriter, r *http.Request, res *provider.ChatResult, pid, uid, model string, wantStream bool, proto string, attempts []string, start time.Time) {
	ct := res.ContentType
	if ct == "" {
		ct = "application/json"
	}
	client := clientFromUA(r.Header.Get("User-Agent"))
	if strings.Contains(ct, "event-stream") || wantStream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		mr := newModelRewriter(res.Body, model)
		rc := &usageRecorder{
			// modelRewriter：把响应自报的 model 改写回请求名（上游渠道返回真实模型 ID，
			// 如发布模型 deepseek-v4.1-flash 经 Qoder 渠道会自报 dfmodel，客户端会校验不一致）
			src:   mr,
			pid:   pid,
			uid:   uid,
			model: model,
			g:     g,
			start: start,
		}
		defer rc.Close()
		func() {
			defer func() {
				// 防御：流式路径的 panic 不再静默掐断连接（记录到 stderr，且其后的请求日志仍会执行）
				if r := recover(); r != nil {
					fmt.Fprintf(os.Stderr, "gateway: stream panic: %v\n", r)
				}
			}()
			buf := make([]byte, 32*1024)
			for {
				n, err := rc.Read(buf)
				if n > 0 {
					if _, werr := w.Write(buf[:n]); werr != nil {
						return
					}
					if flusher != nil {
						flusher.Flush()
					}
				}
				if err != nil {
					return
				}
			}
		}()
		g.logReq(proto, model, pid, uid, client, true, rc.captured, true, "", attempts, rc.firstMS, time.Since(start).Milliseconds(), mr.reported, rc.finish)
		return
	}
	// 非流式 JSON
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	res.Body.Close()
	var probeObj struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
	}
	reported := ""
	finish := ""
	if json.Unmarshal(raw, &probeObj) == nil {
		reported = probeObj.Model
		for _, ch := range probeObj.Choices {
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				finish = *ch.FinishReason
			}
		}
	}
	raw = rewriteModelJSON(raw, model)
	w.Write(raw)
	// 提取 usage 落账（openai 形态）
	var resp struct {
		Model string         `json:"model"`
		Usage *usageSnapshot `json:"usage"`
	}
	totalMS := time.Since(start).Milliseconds()
	if json.Unmarshal(raw, &resp) == nil && resp.Usage != nil {
		g.record(pid, uid, model, resp.Usage)
		g.logReq(proto, model, pid, uid, client, false, resp.Usage, true, "", attempts, totalMS, totalMS, reported, finish)
	} else {
		g.logReq(proto, model, pid, uid, client, false, nil, true, "", attempts, totalMS, totalMS, reported, finish)
	}
}

// modelRewriter 响应流改写器：把 OpenAI SSE 行里的顶层 model 字段改写为请求的对外模型名。
// 上游渠道会自报真实模型 ID（如 Qoder 的 dfmodel），与客户端请求名不一致时严格客户端会报
// model mismatch。仅改写成功解析的 JSON 行，内容增量行零开销透传。
type modelRewriter struct {
	sc       *bufio.Scanner
	src      io.ReadCloser
	want     string
	reported string // 上游自报的模型名（改写前捕获，请求日志用）
	out      []byte
	done     bool
}

func newModelRewriter(src io.ReadCloser, want string) *modelRewriter {
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	return &modelRewriter{sc: sc, src: src, want: want}
}

func (m *modelRewriter) Read(p []byte) (int, error) {
	for len(m.out) == 0 {
		if m.done {
			return 0, io.EOF
		}
		if !m.sc.Scan() {
			m.done = true
			return 0, io.EOF
		}
		m.out = append(m.out, m.rewriteLine(m.sc.Bytes())...)
		m.out = append(m.out, '\n')
	}
	n := copy(p, m.out)
	m.out = m.out[n:]
	return n, nil
}

func (m *modelRewriter) Close() error { return m.src.Close() }

func (m *modelRewriter) rewriteLine(line []byte) []byte {
	if !bytes.Contains(line, []byte(`"model"`)) {
		return line
	}
	t := bytes.TrimSpace(line)
	if !bytes.HasPrefix(t, []byte("data:")) {
		return line
	}
	payload := bytes.TrimSpace(bytes.TrimPrefix(t, []byte("data:")))
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return line
	}
	var obj map[string]any
	if json.Unmarshal(payload, &obj) != nil {
		return line
	}
	if cur, ok := obj["model"].(string); ok {
		if m.reported == "" {
			m.reported = cur
		}
		if cur != m.want {
			obj["model"] = m.want
			if raw, err := json.Marshal(obj); err == nil {
				return append([]byte("data: "), raw...)
			}
		}
	}
	return line
}

// rewriteModelJSON 非流式响应：改写顶层 model 字段为请求的对外模型名。
func rewriteModelJSON(raw []byte, want string) []byte {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return raw
	}
	if cur, ok := obj["model"].(string); ok && cur != want {
		obj["model"] = want
		if out, err := json.Marshal(obj); err == nil {
			return out
		}
	}
	return raw
}

// usageSnapshot OpenAI 形态 usage 对象（含缓存命中字段，兼容多上游形状）。
type usageSnapshot struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	PromptDetails    *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CacheReadTokens int64 `json:"cache_read_input_tokens"`
	PromptCacheHit  int64 `json:"prompt_cache_hit_tokens"`
}

// cacheTokens 缓存命中的输入 tokens。
func (u *usageSnapshot) cacheTokens() int64 {
	if u.PromptDetails != nil && u.PromptDetails.CachedTokens > 0 {
		return u.PromptDetails.CachedTokens
	}
	if u.CacheReadTokens > 0 {
		return u.CacheReadTokens
	}
	return u.PromptCacheHit
}

func (g *Gateway) record(pid, uid, model string, u *usageSnapshot) {
	if g.usage != nil {
		if u == nil {
			g.usage.Record(usage.Record{Provider: pid, Account: uid, Model: model})
		} else {
			g.usage.Record(usage.Record{
				Provider: pid, Account: uid, Model: model,
				PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens,
				TotalTokens: u.TotalTokens, CacheTokens: u.cacheTokens(),
			})
		}
	}
	if g.OnUsageRecorded != nil {
		g.OnUsageRecorded()
	}
}

// usageRecorder 包装响应流：按行扫 usage（OpenAI chunk.usage / 已转换流），
// 同时记录首字延迟、捕获的 usage 与结束原因（请求日志用）。
type usageRecorder struct {
	src      io.ReadCloser
	pid      string
	uid      string
	model    string
	g        *Gateway
	pending  []byte
	recorded atomic.Bool
	start    time.Time
	firstMS  int64
	captured *usageSnapshot
	reported string
	finish   string
}

func (u *usageRecorder) Read(p []byte) (int, error) {
	n, err := u.src.Read(p)
	if n > 0 {
		if u.firstMS == 0 && !u.start.IsZero() {
			u.firstMS = time.Since(u.start).Milliseconds()
		}
		u.pending = append(u.pending, p[:n]...)
		// 按行切出完整 JSON 行
		for {
			i := indexByte(u.pending, '\n')
			if i < 0 {
				break
			}
			line := string(u.pending[:i])
			u.pending = u.pending[i+1:]
			u.scanLine(line)
		}
		// 防爆内存：pending 超大时丢弃头部
		if len(u.pending) > 1<<20 {
			u.pending = u.pending[len(u.pending)-64<<10:]
		}
	}
	if err != nil && !u.recorded.Load() {
		// 流结束兜底：若无 usage 行，记一次请求数（0 token）
		if u.g.usage != nil {
			u.g.usage.Record(usage.Record{Provider: u.pid, Account: u.uid, Model: u.model})
		}
		u.recorded.Store(true)
	}
	return n, err
}

func (u *usageRecorder) scanLine(line string) {
	if u.recorded.Load() {
		return
	}
	trimmed := strings.TrimSpace(line)
	// 兼容两种形态：SSE 行（data: {...}）与 provider 聚合返回的裸 JSON 单行
	// （trae 等平台客户端非流式时上游整体聚合为一条 JSON，Content-Type 被上层
	// 统一标成 event-stream，但行本身无 data: 前缀）。
	payload := trimmed
	if strings.HasPrefix(trimmed, "data:") {
		payload = strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	} else if !strings.HasPrefix(trimmed, "{") {
		return
	}
	if payload == "" || payload == "[DONE]" {
		return
	}
	var chunk struct {
		Usage   *usageSnapshot `json:"usage"`
		Choices []struct {
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal([]byte(payload), &chunk) != nil {
		return
	}
	for _, ch := range chunk.Choices {
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			u.finish = *ch.FinishReason
		}
	}
	if chunk.Usage == nil {
		return
	}
	if chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0 || chunk.Usage.TotalTokens > 0 {
		u.g.record(u.pid, u.uid, u.model, chunk.Usage)
		u.captured = chunk.Usage
		u.recorded.Store(true)
	}
}

func (u *usageRecorder) Close() error {
	if !u.recorded.Load() {
		if u.g.usage != nil {
			u.g.usage.Record(usage.Record{Provider: u.pid, Account: u.uid, Model: u.model})
		}
		u.recorded.Store(true)
	}
	return u.src.Close()
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// ── 响应工具 ─────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, status int, obj any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(obj)
}

func writeErr(w http.ResponseWriter, status int, typ, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": typ, "code": typ},
	})
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
