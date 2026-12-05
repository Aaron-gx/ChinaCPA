package trae

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"chinacpa/internal/model"
	"chinacpa/internal/provider"
)

var errCheckinUnavailable = errors.New("trae checkin unavailable")

type checkinStatus struct {
	Enabled      *bool `json:"enable"`
	Checked      *bool `json:"checked_in"`
	DidCheck     *bool `json:"did_checked_in"`
	Credits      int64 `json:"credits"`
	ExtraCredits int64 `json:"extra_credits"`
}

func (s checkinStatus) signed() bool {
	return (s.Checked != nil && *s.Checked) || (s.DidCheck != nil && *s.DidCheck)
}

func (p *Provider) checkinRequest(ctx context.Context, a *model.Account, path string, dst any) error {
	// 对齐 Trae CN 3.4.28 _requestCheckinCredits：Windows IDE 使用 req_source=1。
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ugHost+path, bytes.NewReader([]byte(`{"req_source":1}`)))
	if err != nil {
		return err
	}
	p.ugHeaders(req, a)
	raw, err := p.doJSON(req)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	// 对齐客户端 Sve(t)：claim 成功时响应可能是空串、null 或 {}
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if dst == nil {
			return nil
		}
		return &provider.Error{Kind: provider.ErrUpstream, Msg: "Trae 签到响应为空"}
	}
	if !bytes.HasPrefix(trimmed, []byte("{")) {
		return &provider.Error{Kind: provider.ErrUpstream, Msg: "Trae 签到响应格式错误"}
	}
	var envelope struct {
		Code    *int64          `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return &provider.Error{Kind: provider.ErrUpstream, Msg: "Trae 签到响应格式错误"}
	}
	if envelope.Code != nil && *envelope.Code != 0 {
		codeVal := *envelope.Code
		if codeVal == 9090 {
			return errCheckinUnavailable
		}
		kind := provider.ErrUpstream
		msg := "Trae 签到接口返回错误"
		switch codeVal {
		case 1001, 1002:
			kind, msg = provider.ErrAuth, "Trae 签到登录已失效"
		case 4001:
			kind, msg = provider.ErrClient, "Trae 签到参数校验失败"
		case 9074:
			kind, msg = provider.ErrRate, "Trae 签到繁忙，稍后重试"
		}
		code := strconv.FormatInt(codeVal, 10)
		if detail := strings.TrimSpace(envelope.Message); detail != "" {
			return &provider.Error{Kind: kind, Code: code, Msg: msg + "（" + code + ": " + truncate(detail, 80) + "）"}
		}
		return &provider.Error{Kind: kind, Code: code, Msg: msg + "（" + code + "）"}
	}
	if dst != nil {
		payload := trimmed
		if d := bytes.TrimSpace(envelope.Data); bytes.HasPrefix(d, []byte("{")) {
			payload = d
		}
		if err := json.Unmarshal(payload, dst); err != nil {
			return fmt.Errorf("Trae 签到状态解析失败: %w", err)
		}
	}
	return nil
}

func (p *Provider) checkinStatus(ctx context.Context, a *model.Account) (checkinStatus, error) {
	var status checkinStatus
	if err := p.checkinRequest(ctx, a, epCheckinStatus, &status); err != nil {
		return status, err
	}
	if !status.signed() && (status.Enabled == nil || (*status.Enabled && status.Checked == nil && status.DidCheck == nil)) {
		return status, &provider.Error{Kind: provider.ErrUpstream, Msg: "Trae 未返回有效的签到状态"}
	}
	return status, nil
}

func (p *Provider) Checkin(ctx context.Context, a *model.Account) (*model.CheckinResult, error) {
	if strings.EqualFold(a.Realm, "global") {
		return &model.CheckinResult{Info: true, Message: "Trae 每日积分签到仅在国内版开放"}, nil
	}
	// 旧版 32 位 hex 伪设备号在签到时会被字节风控静默拒绝，自动为其分配真实注册 did
	p.ensureUgDeviceID(ctx, a)

	before, err := p.checkinStatus(ctx, a)
	if err != nil {
		if errors.Is(err, errCheckinUnavailable) {
			return &model.CheckinResult{Info: true, Message: "当前 Trae 账号未开放每日签到"}, nil
		}
		return nil, err
	}
	// status 返回的 credits 为本次签到实得积分（免费号 100 / 会员 200）；
	// extra_credits 是「升级会员每日多领 N 积分」的营销展示字段，不可计入实得奖励。
	earned := max(0, before.Credits)
	if before.signed() {
		if before.Checked != nil && !*before.Checked && before.DidCheck != nil && *before.DidCheck {
			return &model.CheckinResult{OK: true, Already: true, Message: "当前设备今日已领过签到积分"}, nil
		}
		return &model.CheckinResult{OK: true, Already: true, Message: "今天已签到", CreditsEarned: earned}, nil
	}
	if !*before.Enabled {
		return &model.CheckinResult{Info: true, Message: "当前 Trae 账号未开放每日签到"}, nil
	}
	if err := p.checkinRequest(ctx, a, epCheckinClaim, nil); err != nil {
		if errors.Is(err, errCheckinUnavailable) {
			return &model.CheckinResult{Info: true, Message: "当前 Trae 账号未开放每日签到"}, nil
		}
		return nil, err
	}
	after, err := p.checkinStatus(ctx, a)
	if err != nil {
		return nil, err
	}
	if !after.signed() {
		// 主从读延迟兜底：等待 400ms 再复查一次
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
		if retry, rerr := p.checkinStatus(ctx, a); rerr == nil {
			after = retry
		}
	}
	if !after.signed() {
		return &model.CheckinResult{Message: "Trae 暂未确认签到，稍后重新查询"}, nil
	}
	if afterEarned := max(0, after.Credits); earned == 0 && afterEarned > 0 {
		earned = afterEarned
	}
	msg := "签到成功"
	if earned > 0 {
		msg = fmt.Sprintf("签到成功 +%d 积分", earned)
	}
	return &model.CheckinResult{OK: true, Message: msg, CreditsEarned: earned}, nil
}
