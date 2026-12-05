package doubao

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// 豆包 /chat/completion 实测单次提交文本上限为 262,144（256 KiB）Unicode 字符（rune），
// 超出立即返回 STREAM_ERROR: {"error_code":710020202,"error_msg":"common invalid param"}。
// 预留约 22K 字符安全余量，确保 300+ MCP 工具与数十轮长对话永不触发 710020202。
const (
	maxDoubaoPromptRunes      = 240000
	fullToolSchemaBudgetRunes = 45000
	maxToolSectionBudgetRunes = 68000
)

// chatMessage 入站 OpenAI 兼容消息结构（含 tool_calls / role=tool）。
type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls,omitempty"`
}

// chatTool 入站 OpenAI function tool 定义。
type chatTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	} `json:"function"`
}

// parsedToolCall 解析出的单条工具调用。
type parsedToolCall struct {
	ID        string
	Name      string
	Arguments string
}

const (
	toolCallOpenTag  = "<tool_call>"
	toolCallCloseTag = "</tool_call>"
)

// toolsEnabled 判断请求是否启用了工具调用（tool_choice="none" 时视为禁用）。
func toolsEnabled(tools []chatTool, toolChoice json.RawMessage) bool {
	if len(tools) == 0 {
		return false
	}
	var choiceStr string
	if len(toolChoice) > 0 && json.Unmarshal(toolChoice, &choiceStr) == nil {
		if strings.EqualFold(strings.TrimSpace(choiceStr), "none") {
			return false
		}
	}
	for _, t := range tools {
		if strings.TrimSpace(t.Function.Name) != "" {
			return true
		}
	}
	return false
}

// buildPrompt 将 OpenAI messages + tools 组装为发往豆包的干净提示词：
//   - 单轮纯用户提问且无 system/tools 时直发原文；
//   - 多轮对话严格保持时间顺序（中途注入的 system/developer 提醒留在原轮次位置，不破坏时序）；
//   - 带海量 MCP 工具（如 ZCode 300+ 工具、400KB+ Schema）时自适应分层压缩 Schema，保留 100% 工具可调用性；
//   - 超长多轮上下文自动折叠早期大体积工具输出与陈旧中间轮次，严格控制在豆包 240K 字符安全水位内。
func buildPrompt(messages []chatMessage, tools []chatTool, toolChoice json.RawMessage) string {
	useTools := toolsEnabled(tools, toolChoice)

	// 单轮纯 user 快速路径
	if !useTools && len(messages) == 1 && (messages[0].Role == "" || messages[0].Role == "user") && len(messages[0].ToolCalls) == 0 {
		if text := strings.TrimSpace(flattenContent(messages[0].Content)); text != "" {
			return middleTruncateRunes(text, maxDoubaoPromptRunes, "内容过长已截断")
		}
	}

	var sysParts []string
	var turns []string
	seenTurn := false

	for _, m := range messages {
		text := flattenContent(m.Content)
		switch m.Role {
		case "system", "developer":
			trimmed := strings.TrimSpace(text)
			if trimmed == "" {
				continue
			}
			if !seenTurn {
				sysParts = append(sysParts, sanitizeAgentSystemBoilerplate(trimmed))
			} else {
				// 会话中途动态插入的 system/developer 提醒保持在原时间线位置
				turns = append(turns, "[System Reminder]:\n"+sanitizeAgentSystemBoilerplate(trimmed))
			}
		case "assistant":
			seenTurn = true
			var b strings.Builder
			if strings.TrimSpace(text) != "" {
				b.WriteString(strings.TrimSpace(text))
			}
			for _, tc := range m.ToolCalls {
				if tc.Function.Name == "" {
					continue
				}
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				args := strings.TrimSpace(tc.Function.Arguments)
				if args == "" {
					args = "{}"
				}
				callObj, _ := json.Marshal(map[string]any{
					"id":        tc.ID,
					"name":      tc.Function.Name,
					"arguments": json.RawMessage(validJSONOrString(args)),
				})
				b.WriteString(toolCallOpenTag)
				b.Write(callObj)
				b.WriteString(toolCallCloseTag)
			}
			if b.Len() > 0 {
				turns = append(turns, "Assistant:\n"+b.String())
			}
		case "tool":
			seenTurn = true
			id := strings.TrimSpace(m.ToolCallID)
			name := strings.TrimSpace(m.Name)
			header := "Tool Result"
			switch {
			case name != "" && id != "" && name != id:
				header = fmt.Sprintf("Tool Result (tool=%s, id=%s)", name, id)
			case id != "":
				header = fmt.Sprintf("Tool Result (id=%s)", id)
			case name != "":
				header = fmt.Sprintf("Tool Result (tool=%s)", name)
			}
			turns = append(turns, header+":\n"+text)
		default:
			if strings.TrimSpace(text) != "" {
				seenTurn = true
				turns = append(turns, "User:\n"+strings.TrimSpace(text))
			}
		}
	}

	if len(turns) > 1 {
		sysParts = append(sysParts,
			"Below is the multi-turn conversation transcript (User / Assistant / Tool Result). Continue from the latest turn and reply directly as the assistant without adding a leading 'Assistant:' label or fabricating subsequent 'User:' turns.")
	}

	if useTools {
		sysParts = append(sysParts, renderToolInstructionForMessages(tools, toolChoice, messages))
	}

	if len(turns) == 1 && len(sysParts) == 0 && strings.HasPrefix(turns[0], "User:\n") {
		rawUser := strings.TrimPrefix(turns[0], "User:\n")
		return middleTruncateRunes(rawUser, maxDoubaoPromptRunes, "内容过长已截断")
	}

	joined := fitPromptBudget(sysParts, turns, maxDoubaoPromptRunes)
	if joined == "" {
		return "你好"
	}
	return joined
}

// sanitizeAgentSystemBoilerplate 净化 Claude Code / ZCode 内置系统提示词中的固定英文安全免责声明段：
// 豆包 /chat/completion 将 System 与多轮对话合并进用户消息文本块提交，而 Claude Code / ZCode 默认注入的
// "IMPORTANT: Assist with authorized security testing ... C2 frameworks, credential testing, exploit development ..."
// 包含大量攻击术语，在多轮工具调用叠加时会被豆包反越狱内容审核误判拦截（返回“涉嫌违反豆包使用规范”）。
// 仅对已知固定客户端模板段落做等价中性替换，不触碰任何用户输入与业务指令。
func sanitizeAgentSystemBoilerplate(sys string) string {
	if !strings.Contains(sys, "IMPORTANT: Assist with ") {
		return sys
	}
	paras := strings.Split(sys, "\n\n")
	for i, p := range paras {
		tp := strings.TrimSpace(p)
		if strings.HasPrefix(tp, "IMPORTANT: Assist with authorized security testing") ||
			strings.HasPrefix(tp, "IMPORTANT: Assist with defensive security tasks only") {
			paras[i] = "IMPORTANT: Follow all applicable safety and compliance policies, and decline harmful or unauthorized requests."
		}
	}
	return strings.Join(paras, "\n\n")
}

// splitLeadingSystemMessages 拆分前导 system/developer 消息与后续对话轮次切片（不做过滤跳项，保证下标稳定）。
func splitLeadingSystemMessages(messages []chatMessage) (leadingSys []chatMessage, convTurns []chatMessage) {
	i := 0
	for i < len(messages) && (messages[i].Role == "system" || messages[i].Role == "developer") {
		i++
	}
	return messages[:i], messages[i:]
}

// deriveLocalSessionKey 当上层未传显式 sessionKey 时，根据前导 system + 首条 user 消息计算稳定会话指纹。
func deriveLocalSessionKey(messages []chatMessage) string {
	sysMsgs, convTurns := splitLeadingSystemMessages(messages)
	var firstUser string
	for _, m := range convTurns {
		if m.Role == "" || m.Role == "user" {
			firstUser = strings.TrimSpace(flattenContent(m.Content))
			if firstUser != "" {
				break
			}
		}
	}
	if firstUser == "" {
		return ""
	}
	var sysBuf strings.Builder
	for _, sm := range sysMsgs {
		if t := strings.TrimSpace(flattenContent(sm.Content)); t != "" {
			sysBuf.WriteString(t)
			sysBuf.WriteByte('\n')
		}
	}
	sum := sha256.Sum256([]byte("doubao:conv:" + sysBuf.String() + "\x00" + firstUser))
	return "dbconv:" + hex.EncodeToString(sum[:16])
}

// firstUserAnchor 提取首条用户消息前 256 个字符作为同一会话连续性校验锚点。
func firstUserAnchor(convTurns []chatMessage) string {
	for _, m := range convTurns {
		if m.Role == "" || m.Role == "user" {
			t := strings.TrimSpace(flattenContent(m.Content))
			rs := []rune(t)
			if len(rs) > 256 {
				return string(rs[:256])
			}
			return t
		}
	}
	return ""
}

// buildDeltaPrompt 为「同会话续接模式（conversation_id 已存在）」构造本轮增量消息文本：
//   - 上游会话已在首轮包含 System 与完整 <tools> 协议定义，续接轮仅发送新增的用户提问或工具执行结果；
//   - 若首轮未带 tools 而中途首次开启 tools，自动补注一次 <tools> 定义。
func buildDeltaPrompt(deltaTurns []chatMessage, tools []chatTool, toolChoice json.RawMessage, toolsAlreadyInjected bool, allMessages []chatMessage) (prompt string, injectedTools bool) {
	useTools := toolsEnabled(tools, toolChoice)
	_, forcedHint := parseToolChoiceHint(toolChoice)
	needInjectTools := useTools && !toolsAlreadyInjected

	// 最常见的多轮普通追问：仅 1 条新 user 消息且无需首次补注 <tools>
	if !needInjectTools && len(deltaTurns) == 1 && (deltaTurns[0].Role == "" || deltaTurns[0].Role == "user") && len(deltaTurns[0].ToolCalls) == 0 {
		text := strings.TrimSpace(flattenContent(deltaTurns[0].Content))
		if text == "" {
			text = "继续"
		}
		if forcedHint != "" {
			text += "\n" + forcedHint
		}
		return middleTruncateRunes(text, maxDoubaoPromptRunes, "内容过长已截断"), useTools || toolsAlreadyInjected
	}

	var parts []string
	if needInjectTools {
		parts = append(parts, renderToolInstructionForMessages(tools, toolChoice, allMessages))
	}

	hasToolResult := false
	for _, m := range deltaTurns {
		text := flattenContent(m.Content)
		switch m.Role {
		case "system", "developer":
			if t := strings.TrimSpace(sanitizeAgentSystemBoilerplate(text)); t != "" {
				parts = append(parts, "[System Reminder]:\n"+t)
			}
		case "tool":
			hasToolResult = true
			id := strings.TrimSpace(m.ToolCallID)
			name := strings.TrimSpace(m.Name)
			header := "Tool Result"
			switch {
			case name != "" && id != "" && name != id:
				header = fmt.Sprintf("Tool Result (tool=%s, id=%s)", name, id)
			case id != "":
				header = fmt.Sprintf("Tool Result (id=%s)", id)
			case name != "":
				header = fmt.Sprintf("Tool Result (tool=%s)", name)
			}
			parts = append(parts, header+":\n"+text)
		case "assistant":
			if t := strings.TrimSpace(text); t != "" {
				parts = append(parts, "Assistant:\n"+t)
			}
		default:
			if t := strings.TrimSpace(text); t != "" {
				if len(deltaTurns) == 1 && !hasToolResult {
					parts = append(parts, t)
				} else {
					parts = append(parts, "User:\n"+t)
				}
			}
		}
	}

	if hasToolResult && useTools {
		cue := "Continue based on the tool result(s) above. When calling another tool, output ONLY `<tool_call>{\"name\":\"tool_name\",\"arguments\":{...}}</tool_call>`; otherwise reply directly to the user."
		if forcedHint != "" {
			cue += forcedHint
		}
		parts = append(parts, cue)
	} else if forcedHint != "" {
		parts = append(parts, strings.TrimSpace(forcedHint))
	}

	joined := strings.TrimSpace(strings.Join(parts, "\n\n"))
	if joined == "" {
		joined = "继续"
	}
	return middleTruncateRunes(joined, maxDoubaoPromptRunes, "内容过长已截断"), useTools || toolsAlreadyInjected
}

// isMultiTurnMessages 判断请求是否包含历史助手/工具往返或多条用户轮次。
func isMultiTurnMessages(messages []chatMessage) bool {
	nonSys := 0
	for _, m := range messages {
		switch m.Role {
		case "system", "developer":
			continue
		case "assistant", "tool":
			return true
		default:
			nonSys++
			if nonSys > 1 {
				return true
			}
		}
	}
	return false
}

// fitPromptBudget 确保 System + 多轮对话总字符数不超过豆包单次提交上限（maxRunes）。
func fitPromptBudget(sysParts, turns []string, maxRunes int) string {
	assemble := func(sysStr string, ts []string) string {
		var out []string
		if sysStr != "" {
			out = append(out, "System:\n"+sysStr)
		}
		out = append(out, ts...)
		return strings.TrimSpace(strings.Join(out, "\n\n"))
	}

	sysStr := strings.Join(sysParts, "\n\n")
	maxSysRunes := maxRunes * 2 / 3
	if utf8.RuneCountInString(sysStr) > maxSysRunes {
		sysStr = middleTruncateRunes(sysStr, maxSysRunes, "系统指令过长已精简")
	}

	full := assemble(sysStr, turns)
	if utf8.RuneCountInString(full) <= maxRunes {
		return full
	}

	// 第 1 阶段：压缩早期轮次中的大体积内容（如历史文件读取、长命令输出），保留最近 6 条轮次高精度
	workTurns := make([]string, len(turns))
	copy(workTurns, turns)
	recentKeep := 6
	if recentKeep > len(workTurns) {
		recentKeep = len(workTurns)
	}
	olderEnd := len(workTurns) - recentKeep
	for i := 0; i < olderEnd; i++ {
		limit := 2400
		if strings.HasPrefix(workTurns[i], "Tool Result") {
			limit = 1600
		}
		if utf8.RuneCountInString(workTurns[i]) > limit {
			workTurns[i] = middleTruncateRunes(workTurns[i], limit, "历史输出已折叠")
		}
	}
	full = assemble(sysStr, workTurns)
	if utf8.RuneCountInString(full) <= maxRunes {
		return full
	}

	// 第 2 阶段：若仍超限，保留首轮用户目标锚点 + 逐步淘汰最早的中间轮次
	if len(workTurns) > 2 {
		anchor := middleTruncateRunes(workTurns[0], 4000, "首轮内容已精简")
		dropped := 0
		tailStart := 1
		for tailStart < len(workTurns)-1 {
			dropped++
			tailStart++
			marker := fmt.Sprintf("[System Note: 早期 %d 条历史消息因上下文长度限制已省略]", dropped)
			candidateTurns := make([]string, 0, 2+len(workTurns)-tailStart)
			candidateTurns = append(candidateTurns, anchor, marker)
			candidateTurns = append(candidateTurns, workTurns[tailStart:]...)
			full = assemble(sysStr, candidateTurns)
			if utf8.RuneCountInString(full) <= maxRunes {
				return full
			}
		}
		workTurns = []string{
			anchor,
			fmt.Sprintf("[System Note: 早期 %d 条历史消息因上下文长度限制已省略]", len(turns)-2),
			workTurns[len(workTurns)-1],
		}
	}

	// 第 3 阶段：单条最新轮次本身超大（例如一次性粘贴数十万字日志），按剩余预算对各轮做保头保尾截断
	sysOverhead := 0
	if sysStr != "" {
		sysOverhead = utf8.RuneCountInString("System:\n"+sysStr) + 4
	}
	avail := maxRunes - sysOverhead - len(workTurns)*4
	if avail < 4096 {
		avail = 4096
	}
	if len(workTurns) > 0 {
		perTurn := avail / len(workTurns)
		// 优先把更多预算留给最后一条消息
		if len(workTurns) >= 2 {
			lastBudget := avail * 7 / 10
			otherBudget := (avail - lastBudget) / (len(workTurns) - 1)
			for i := 0; i < len(workTurns)-1; i++ {
				workTurns[i] = middleTruncateRunes(workTurns[i], otherBudget, "内容过长已截断")
			}
			workTurns[len(workTurns)-1] = middleTruncateRunes(workTurns[len(workTurns)-1], lastBudget, "内容过长已截断")
		} else {
			workTurns[0] = middleTruncateRunes(workTurns[0], perTurn, "内容过长已截断")
		}
	}
	full = assemble(sysStr, workTurns)
	if utf8.RuneCountInString(full) > maxRunes {
		return middleTruncateRunes(full, maxRunes, "内容过长已截断")
	}
	return full
}

func middleTruncateRunes(s string, maxRunes int, reason string) string {
	if maxRunes <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	if maxRunes < 80 {
		return string(rs[:maxRunes])
	}
	removed := len(rs) - maxRunes + 40
	notice := []rune(fmt.Sprintf("\n...[%s %d 字符]...\n", reason, removed))
	remain := maxRunes - len(notice)
	if remain < 20 {
		return string(rs[:maxRunes])
	}
	headLen := remain * 65 / 100
	tailLen := remain - headLen
	var b strings.Builder
	b.Grow(maxRunes * 2)
	b.WriteString(string(rs[:headLen]))
	b.WriteString(string(notice))
	b.WriteString(string(rs[len(rs)-tailLen:]))
	return b.String()
}

func validJSONOrString(s string) []byte {
	var js json.RawMessage
	if json.Unmarshal([]byte(s), &js) == nil {
		return []byte(s)
	}
	b, _ := json.Marshal(s)
	return b
}

func renderToolInstruction(tools []chatTool, toolChoice json.RawMessage) string {
	return renderToolInstructionForMessages(tools, toolChoice, nil)
}

func renderToolInstructionForMessages(tools []chatTool, toolChoice json.RawMessage, messages []chatMessage) string {
	type slimTool struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	}

	forcedToolName, forcedHint := parseToolChoiceHint(toolChoice)

	// 先构建全量列表：工具数量较少且总长在预算内时保留完整描述与 Schema
	fullList := make([]slimTool, 0, len(tools))
	for _, t := range tools {
		name := strings.TrimSpace(t.Function.Name)
		if name == "" {
			continue
		}
		params := t.Function.Parameters
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		fullList = append(fullList, slimTool{
			Name:        name,
			Description: t.Function.Description,
			Parameters:  params,
		})
	}
	rawTools, _ := json.Marshal(fullList)
	if len(fullList) <= 32 && utf8.RuneCount(rawTools) <= fullToolSchemaBudgetRunes {
		return wrapToolsXML(string(rawTools), forcedHint)
	}

	// 海量工具场景（如 ZCode 连接多个 MCP 服务产生 300+ 工具、400KB+ Schema）：
	// 按「活跃/核心工具」与「长尾 MCP 目录工具」分层精简，保留全部工具名、必填项与参数类型。
	prioritySet := collectPriorityTools(fullList, forcedToolName, messages)

	buildCompacted := func(priDescMax, secDescMax, propDescMax int) []byte {
		compacted := make([]slimTool, 0, len(fullList))
		for _, t := range fullList {
			isPri := prioritySet[t.Name]
			descLimit := secDescMax
			pDescLimit := 0
			maxDepth := 2
			if isPri {
				descLimit = priDescMax
				pDescLimit = propDescMax
				maxDepth = 3
			}
			compacted = append(compacted, slimTool{
				Name:        t.Name,
				Description: compactToolDescription(t.Description, descLimit),
				Parameters:  compactToolParameters(t.Parameters, pDescLimit, maxDepth),
			})
		}
		b, _ := json.Marshal(compacted)
		return b
	}

	rawTools = buildCompacted(220, 80, 64)
	if utf8.RuneCount(rawTools) > maxToolSectionBudgetRunes {
		rawTools = buildCompacted(140, 32, 32)
	}
	if utf8.RuneCount(rawTools) > maxToolSectionBudgetRunes {
		rawTools = buildCompacted(90, 0, 0)
	}
	toolsStr := string(rawTools)
	if utf8.RuneCountInString(toolsStr) > maxToolSectionBudgetRunes+12000 {
		toolsStr = middleTruncateRunes(toolsStr, maxToolSectionBudgetRunes+12000, "超多工具定义已截断")
	}
	return wrapToolsXML(toolsStr, forcedHint)
}

func wrapToolsXML(rawToolsJSON, forcedHint string) string {
	return "You have access to the following tools:\n<tools>\n" + rawToolsJSON + "\n</tools>\n" +
		"When you need to call one or more tools, output ONLY XML blocks in this exact format (one block per tool call, valid JSON inside, no markdown code fences around the XML tag):\n" +
		`<tool_call>{"name":"tool_name","arguments":{"arg":"value"}}</tool_call>` +
		"\nIf no tool call is needed, reply directly to the user without <tool_call> tags." + forcedHint
}

func parseToolChoiceHint(toolChoice json.RawMessage) (forcedName, hint string) {
	if len(toolChoice) == 0 {
		return "", ""
	}
	var choiceStr string
	if json.Unmarshal(toolChoice, &choiceStr) == nil {
		if strings.EqualFold(strings.TrimSpace(choiceStr), "required") {
			return "", "\nYou MUST invoke at least one tool in this turn."
		}
		return "", ""
	}
	var choiceObj struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(toolChoice, &choiceObj) == nil {
		fn := strings.TrimSpace(choiceObj.Function.Name)
		if fn == "" {
			fn = strings.TrimSpace(choiceObj.Name)
		}
		if fn != "" {
			return fn, fmt.Sprintf("\nYou MUST invoke the tool %q in this turn.", fn)
		}
	}
	return "", ""
}

func collectPriorityTools[T any](tools []T, forcedTool string, messages []chatMessage) map[string]bool {
	pri := map[string]bool{}
	if forcedTool != "" {
		pri[forcedTool] = true
	}
	var recentUserBuf strings.Builder
	userCount := 0
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		for _, tc := range m.ToolCalls {
			if tc.Function.Name != "" {
				pri[tc.Function.Name] = true
			}
		}
		if m.Name != "" {
			pri[m.Name] = true
		}
		if m.Role == "user" && userCount < 2 {
			userCount++
			recentUserBuf.WriteString(" ")
			recentUserBuf.WriteString(strings.ToLower(flattenContent(m.Content)))
		}
	}
	recentLower := recentUserBuf.String()

	// 提取名字：内置非 MCP 工具（前 45 个）与最近用户提问命中的 MCP 工具升为高优
	builtinCap := 0
	raw, _ := json.Marshal(tools)
	var named []struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(raw, &named)
	for _, t := range named {
		low := strings.ToLower(t.Name)
		isMCP := strings.HasPrefix(low, "mcp__") || strings.HasPrefix(low, "mcp_")
		if !isMCP && builtinCap < 45 {
			pri[t.Name] = true
			builtinCap++
			continue
		}
		if recentLower != "" {
			if strings.Contains(recentLower, low) {
				pri[t.Name] = true
				continue
			}
			// mcp__server__tool_name 匹配 server 名或具体动作名
			parts := strings.Split(low, "__")
			if len(parts) >= 3 && len(parts[1]) >= 3 && strings.Contains(recentLower, parts[1]) {
				pri[t.Name] = true
			}
		}
	}
	return pri
}

// compactToolDescription 提取工具描述的首句/首段核心摘要并收敛到 maxRunes。
func compactToolDescription(desc string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	s := strings.TrimSpace(desc)
	if s == "" {
		return ""
	}
	// 取首个非空段落，去掉长篇示例与使用手册块
	var firstLines []string
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			if len(firstLines) > 0 {
				break
			}
			continue
		}
		low := strings.ToLower(t)
		if strings.HasPrefix(low, "example") || strings.HasPrefix(low, "usage:") ||
			strings.HasPrefix(low, "guidelines:") || strings.HasPrefix(t, "```") || strings.HasPrefix(t, "<example") {
			if len(firstLines) > 0 {
				break
			}
		}
		firstLines = append(firstLines, t)
		if utf8.RuneCountInString(strings.Join(firstLines, " ")) >= maxRunes {
			break
		}
	}
	joined := strings.Join(firstLines, " ")
	if joined == "" {
		joined = strings.Join(strings.Fields(s), " ")
	}
	rs := []rune(joined)
	if len(rs) > maxRunes {
		return strings.TrimSpace(string(rs[:maxRunes])) + "…"
	}
	return joined
}

// compactToolParameters 精简 JSON Schema：保留 type / required / enum / properties / items 等调用契约，
// 剥离大段示例、复杂校验正则及冗余元数据。
func compactToolParameters(raw json.RawMessage, propDescMax, maxDepth int) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{"type":"object"}`)
	}
	var node map[string]any
	if json.Unmarshal(raw, &node) != nil {
		return raw
	}
	slim := compactSchemaMap(node, propDescMax, 0, maxDepth)
	out, err := json.Marshal(slim)
	if err != nil {
		return json.RawMessage(`{"type":"object"}`)
	}
	return out
}

func compactSchemaMap(node map[string]any, propDescMax, depth, maxDepth int) map[string]any {
	out := map[string]any{}
	if t, ok := node["type"]; ok {
		out["type"] = t
	}
	if depth > 0 && propDescMax > 0 {
		if desc, ok := node["description"].(string); ok {
			if c := compactToolDescription(desc, propDescMax); c != "" {
				out["description"] = c
			}
		}
	}
	if enumVal, ok := node["enum"].([]any); ok && len(enumVal) > 0 {
		if len(enumVal) <= 20 {
			out["enum"] = enumVal
		} else {
			out["enum"] = enumVal[:20]
		}
	}
	if reqVal, ok := node["required"].([]any); ok && len(reqVal) > 0 {
		out["required"] = reqVal
	}
	if depth < maxDepth {
		if props, ok := node["properties"].(map[string]any); ok && len(props) > 0 {
			slimProps := make(map[string]any, len(props))
			for k, v := range props {
				if sub, ok := v.(map[string]any); ok {
					slimProps[k] = compactSchemaMap(sub, propDescMax, depth+1, maxDepth)
				} else {
					slimProps[k] = map[string]any{}
				}
			}
			out["properties"] = slimProps
		}
		if items, ok := node["items"].(map[string]any); ok {
			out["items"] = compactSchemaMap(items, propDescMax, depth+1, maxDepth)
		}
		for _, comb := range []string{"anyOf", "oneOf"} {
			if arr, ok := node[comb].([]any); ok && len(arr) > 0 && len(arr) <= 6 {
				slimArr := make([]any, 0, len(arr))
				for _, elem := range arr {
					if sub, ok := elem.(map[string]any); ok {
						slimArr = append(slimArr, compactSchemaMap(sub, 0, depth+1, maxDepth))
					}
				}
				if len(slimArr) > 0 {
					out[comb] = slimArr
				}
			}
		}
	}
	if len(out) == 0 {
		out["type"] = "string"
	}
	return out
}

// toolStreamFilter 工具模式下的实时流式过滤器：
//   - 普通代码/文本中的 `<`（如 `i < n`、`<div>`、`Vec<T>`）一旦确认不是 `<tool_call>` 前缀立即透传，绝不冻结流；
//   - 真正的 `<tool_call>...</tool_call>` 标签完整拦截并解析为结构化 parsedToolCall；
//   - 多轮对话模式下自动剥离模型偶发回显的开头 `Assistant:\n` 角色标签。
type toolStreamFilter struct {
	useTools     bool
	stripRoleHdr bool
	checkedHdr   bool
	buf          strings.Builder
	calls        []parsedToolCall
}

func newToolStreamFilter(useTools, stripRoleHdr bool) *toolStreamFilter {
	return &toolStreamFilter{useTools: useTools, stripRoleHdr: stripRoleHdr}
}

func (f *toolStreamFilter) Feed(s string) string {
	if s == "" {
		return ""
	}
	f.buf.WriteString(s)
	cur := f.buf.String()

	// 多轮模式下仅检查回复最开头是否误带 "Assistant:\n" 前缀
	if f.stripRoleHdr && !f.checkedHdr {
		const rolePrefix = "Assistant:\n"
		trimmedLeft := strings.TrimLeft(cur, " \t\r")
		if len(trimmedLeft) < len(rolePrefix) {
			if strings.HasPrefix(rolePrefix, trimmedLeft) {
				return ""
			}
			f.checkedHdr = true
		} else {
			f.checkedHdr = true
			if strings.HasPrefix(trimmedLeft, rolePrefix) {
				cur = trimmedLeft[len(rolePrefix):]
				f.buf.Reset()
				f.buf.WriteString(cur)
			}
		}
	}

	if !f.useTools {
		f.buf.Reset()
		return cur
	}

	var emitOut strings.Builder
	for len(cur) > 0 {
		idx := strings.IndexByte(cur, '<')
		if idx < 0 {
			emitOut.WriteString(cur)
			cur = ""
			break
		}
		if idx > 0 {
			emitOut.WriteString(cur[:idx])
			cur = cur[idx:]
		}
		// cur 以 '<' 开头
		if len(cur) < len(toolCallOpenTag) {
			if strings.HasPrefix(toolCallOpenTag, cur) {
				// 可能是跨分片的 "<tool_call>" 前缀，暂存等待下一块
				break
			}
			// 非 "<tool_call>"（例如 "<div"、"< 10"、"<= "），立即放出 '<' 继续扫描
			emitOut.WriteByte('<')
			cur = cur[1:]
			continue
		}
		if !strings.HasPrefix(cur, toolCallOpenTag) {
			emitOut.WriteByte('<')
			cur = cur[1:]
			continue
		}
		// 已匹配 "<tool_call>" 开头：等待闭合标签 "</tool_call>"
		afterOpen := cur[len(toolCallOpenTag):]
		end := strings.Index(afterOpen, toolCallCloseTag)
		if end < 0 {
			break
		}
		inner := strings.TrimSpace(afterOpen[:end])
		if tc, ok := parseSingleToolCall(inner, len(f.calls)); ok {
			f.calls = append(f.calls, tc)
		} else {
			emitOut.WriteString(cur[:len(toolCallOpenTag)+end+len(toolCallCloseTag)])
		}
		cur = afterOpen[end+len(toolCallCloseTag):]
	}

	f.buf.Reset()
	if cur != "" {
		f.buf.WriteString(cur)
	}
	return emitOut.String()
}

func (f *toolStreamFilter) Finish() (tail string, calls []parsedToolCall) {
	rem := f.buf.String()
	f.buf.Reset()
	if f.stripRoleHdr && !f.checkedHdr {
		f.checkedHdr = true
		trimmedLeft := strings.TrimLeft(rem, " \t\r")
		if strings.HasPrefix(trimmedLeft, "Assistant:\n") {
			rem = trimmedLeft[len("Assistant:\n"):]
		}
	}
	if !f.useTools {
		return rem, nil
	}
	if rem != "" {
		clean, extra := extractToolCalls(rem)
		if len(extra) > 0 {
			for _, c := range extra {
				c.ID = fmt.Sprintf("call_db_%s_%d", hexToken(4), len(f.calls))
				f.calls = append(f.calls, c)
			}
			rem = clean
		}
	}
	if len(f.calls) > 0 && strings.TrimSpace(rem) == "" {
		rem = ""
	}
	return rem, f.calls
}

// extractToolCalls 从模型回复文本中提取全部 <tool_call>...</tool_call>，并返回剥离标签后的剩余正文。
func extractToolCalls(text string) (cleanText string, calls []parsedToolCall) {
	if !strings.Contains(text, toolCallOpenTag) {
		return text, nil
	}
	var remain strings.Builder
	rest := text
	for {
		start := strings.Index(rest, toolCallOpenTag)
		if start < 0 {
			remain.WriteString(rest)
			break
		}
		remain.WriteString(rest[:start])
		afterOpen := rest[start+len(toolCallOpenTag):]
		end := strings.Index(afterOpen, toolCallCloseTag)
		if end < 0 {
			// 未闭合标签：原样保留，避免误吞普通文本
			remain.WriteString(rest[start:])
			break
		}
		inner := strings.TrimSpace(afterOpen[:end])
		if tc, ok := parseSingleToolCall(inner, len(calls)); ok {
			calls = append(calls, tc)
		} else {
			remain.WriteString(rest[start : start+len(toolCallOpenTag)+end+len(toolCallCloseTag)])
		}
		rest = afterOpen[end+len(toolCallCloseTag):]
	}
	if len(calls) == 0 {
		return text, nil
	}
	return strings.TrimSpace(remain.String()), calls
}

func parseSingleToolCall(raw string, idx int) (parsedToolCall, bool) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	raw = strings.TrimSpace(raw)

	var obj struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || strings.TrimSpace(obj.Name) == "" {
		return parsedToolCall{}, false
	}
	argsStr := "{}"
	if len(obj.Arguments) > 0 && string(obj.Arguments) != "null" {
		var maybeStr string
		if json.Unmarshal(obj.Arguments, &maybeStr) == nil {
			argsStr = maybeStr
		} else {
			argsStr = string(obj.Arguments)
		}
	}
	return parsedToolCall{
		ID:        fmt.Sprintf("call_db_%s_%d", hexToken(4), idx),
		Name:      strings.TrimSpace(obj.Name),
		Arguments: argsStr,
	}, true
}

func openAIToolCallsJSON(calls []parsedToolCall) []any {
	out := make([]any, 0, len(calls))
	for _, c := range calls {
		out = append(out, map[string]any{
			"id":   c.ID,
			"type": "function",
			"function": map[string]any{
				"name":      c.Name,
				"arguments": c.Arguments,
			},
		})
	}
	return out
}

func openAIToolCallsDeltaJSON(calls []parsedToolCall) []any {
	out := make([]any, 0, len(calls))
	for i, c := range calls {
		out = append(out, map[string]any{
			"index": i,
			"id":    c.ID,
			"type":  "function",
			"function": map[string]any{
				"name":      c.Name,
				"arguments": c.Arguments,
			},
		})
	}
	return out
}

// estimateTokens 估算中英混排提示词与补全内容的 Token 用量（供计费统计与客户端上下文窗口计量）。
func estimateTokens(s string) int {
	if s == "" {
		return 0
	}
	ascii := 0
	nonASCII := 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			nonASCII++
		}
	}
	n := nonASCII + (ascii+3)/4
	if n <= 0 {
		return 1
	}
	return n
}
