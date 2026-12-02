package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"doubao2api/internal/config"
	"doubao2api/internal/doubao"
)

// Anthropic Messages API（POST /v1/messages）兼容层：
// 支持流式 / 非流式文本与 thinking 块、x-api-key 鉴权及 Anthropic 错误体。
// 说明：目前仅支持文本/思考对话（stop_reason 恒为 end_turn），暂不支持 tool_use。

type anthropicRequest struct {
	Model     string          `json:"model"`
	MaxTokens int             `json:"max_tokens"`
	System    json.RawMessage `json:"system"`
	Messages  []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Stream   bool `json:"stream"`
	Thinking *struct {
		Type         string `json:"type"` // enabled / disabled
		BudgetTokens int    `json:"budget_tokens"`
	} `json:"thinking"`
	Metadata map[string]any `json:"metadata"`
}

func extractAnthropicText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var b strings.Builder
		for _, blk := range blocks {
			switch blk.Type {
			case "text":
				if blk.Text != "" {
					if b.Len() > 0 {
						b.WriteString("\n")
					}
					b.WriteString(blk.Text)
				}
			case "tool_result":
				if t := extractAnthropicText(blk.Content); t != "" {
					if b.Len() > 0 {
						b.WriteString("\n")
					}
					b.WriteString(t)
				}
			}
		}
		return b.String()
	}
	return ""
}

func writeAnthropicErr(w http.ResponseWriter, status int, msg string) {
	errType := "api_error"
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		errType = "invalid_request_error"
	case http.StatusUnauthorized:
		errType = "authentication_error"
	case http.StatusForbidden:
		errType = "permission_error"
	case http.StatusNotFound:
		errType = "not_found_error"
	case http.StatusTooManyRequests:
		errType = "rate_limit_error"
	case http.StatusServiceUnavailable:
		errType = "overloaded_error"
	}
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": msg},
	})
}

func writeAnthropicEvent(w http.ResponseWriter, fl http.Flusher, event string, data any) {
	b, _ := json.Marshal(data)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
	if fl != nil {
		fl.Flush()
	}
}

func (s *Server) anthropicMessages(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	raw, ok := readBody(w, r)
	if !ok {
		return
	}
	var areq anthropicRequest
	if err := json.Unmarshal(raw, &areq); err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if len(areq.Messages) == 0 {
		writeAnthropicErr(w, http.StatusBadRequest, "messages 不能为空")
		return
	}

	mod := s.parseModelModifiers(areq.Model)
	if !s.modelEnabled(mod.baseModel) {
		writeAnthropicErr(w, http.StatusNotFound, "模型已停用: "+mod.displayModel)
		return
	}

	var msgs []doubao.Msg
	if sys := strings.TrimSpace(extractAnthropicText(areq.System)); sys != "" {
		b, _ := json.Marshal(sys)
		msgs = append(msgs, doubao.Msg{Role: "system", Content: b})
	}
	for _, m := range areq.Messages {
		text := extractAnthropicText(m.Content)
		if text == "" {
			continue
		}
		b, _ := json.Marshal(text)
		msgs = append(msgs, doubao.Msg{Role: m.Role, Content: b})
	}
	if len(msgs) == 0 {
		writeAnthropicErr(w, http.StatusBadRequest, "缺少可用文本消息")
		return
	}

	effort := mod.effortOverride
	if areq.Thinking != nil {
		switch strings.ToLower(areq.Thinking.Type) {
		case "disabled":
			effort = "0"
		case "enabled":
			switch {
			case areq.Thinking.BudgetTokens > 0 && areq.Thinking.BudgetTokens <= 2048:
				effort = "2"
			case areq.Thinking.BudgetTokens > 0 && areq.Thinking.BudgetTokens <= 8192:
				effort = "3"
			default:
				effort = "4"
			}
		}
	}
	effort = effortOr(effort, s.cfg.WorkMode.ReasoningEffort)

	creq := doubao.ChatRequest{
		Model:    mod.displayModel,
		Messages: msgs,
		Stream:   areq.Stream,
		Metadata: areq.Metadata,
	}
	if areq.Metadata != nil {
		if uid, ok := areq.Metadata["user_id"].(string); ok {
			creq.User = uid
		}
	}

	opt := chatDispatchOpts{
		displayModel: mod.displayModel,
		baseModel:    mod.baseModel,
		effort:       effort,
		promptTokens: estimatePromptTokens(msgs),
		started:      started,
	}
	opt.emit = func(w http.ResponseWriter, r *http.Request, body io.Reader, convKey string, acct config.Account) (int, bool) {
		if areq.Stream {
			return s.anthropicStreamOut(w, r, body, convKey, acct.Name, opt)
		}
		return s.anthropicWholeOut(w, r, body, convKey, acct.Name, opt)
	}
	s.dispatchChat(w, r, &creq, raw, opt)
}

func (s *Server) anthropicStreamOut(w http.ResponseWriter, r *http.Request, body io.Reader, convKey, acct string, opt chatDispatchOpts) (int, bool) {
	hdr := w.Header()
	hdr.Set("Content-Type", "text/event-stream; charset=utf-8")
	hdr.Set("Cache-Control", "no-cache")
	hdr.Set("Connection", "keep-alive")
	hdr.Set("X-Accel-Buffering", "no")
	fl, _ := w.(http.Flusher)
	w.WriteHeader(http.StatusOK)

	sk := &sink{ch: make(chan ev, 64)}
	go func() {
		defer close(sk.ch)
		if err := doubao.Pump(body, sk); err != nil && err != io.EOF {
			logf("pump_error acct=%s err=%v", acct, err)
		}
	}()

	msgID := "msg_" + shortHash(convKey+newUUID())
	writeAnthropicEvent(w, fl, "message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": msgID, "type": "message", "role": "assistant", "model": opt.displayModel,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": opt.promptTokens, "output_tokens": 0},
		},
	})

	hb := time.Duration(s.cfg.Upstream.HeartbeatSeconds) * time.Second
	ticker := time.NewTicker(hb)
	defer ticker.Stop()

	curType := ""
	curIdx := -1
	wrote := false

	closeBlock := func() {
		if curType != "" {
			writeAnthropicEvent(w, fl, "content_block_stop", map[string]any{
				"type": "content_block_stop", "index": curIdx,
			})
			curType = ""
		}
	}
	openBlock := func(kind string) {
		if curType == kind {
			return
		}
		closeBlock()
		curIdx++
		curType = kind
		if kind == "thinking" {
			writeAnthropicEvent(w, fl, "content_block_start", map[string]any{
				"type": "content_block_start", "index": curIdx,
				"content_block": map[string]any{"type": "thinking", "thinking": ""},
			})
		} else {
			writeAnthropicEvent(w, fl, "content_block_start", map[string]any{
				"type": "content_block_start", "index": curIdx,
				"content_block": map[string]any{"type": "text", "text": ""},
			})
		}
	}

	for {
		select {
		case <-r.Context().Done():
			logf("client_gone acct=%s proto=anthropic elapsed=%s", acct, time.Since(opt.started).Round(time.Millisecond))
			return 0, false
		case <-ticker.C:
			writeAnthropicEvent(w, fl, "ping", map[string]any{"type": "ping"})
		case e, ok := <-sk.ch:
			if !ok {
				if !wrote && sk.final.Len() == 0 && sk.reason.Len() == 0 {
					openBlock("text")
					writeAnthropicEvent(w, fl, "content_block_delta", map[string]any{
						"type": "content_block_delta", "index": curIdx,
						"delta": map[string]any{"type": "text_delta", "text": "(空响应)"},
					})
				}
				closeBlock()
				outTok := estimateTokens(sk.final.String() + sk.reason.String())
				writeAnthropicEvent(w, fl, "message_delta", map[string]any{
					"type":  "message_delta",
					"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
					"usage": map[string]any{"output_tokens": outTok},
				})
				writeAnthropicEvent(w, fl, "message_stop", map[string]any{"type": "message_stop"})

				chars := utf8.RuneCountInString(sk.final.String())
				logf("ok acct=%s model=%s proto=anthropic stream=true latency=%s chars=%d", acct, opt.displayModel, time.Since(opt.started).Round(time.Millisecond), chars)
				s.recordUsage(apiKeyFrom(r.Context()), opt.displayModel, chars, http.StatusOK, int(time.Since(opt.started)/time.Millisecond))
				return http.StatusOK, false
			}
			switch e.kind {
			case evReason:
				openBlock("thinking")
				writeAnthropicEvent(w, fl, "content_block_delta", map[string]any{
					"type": "content_block_delta", "index": curIdx,
					"delta": map[string]any{"type": "thinking_delta", "thinking": e.text},
				})
			case evText:
				openBlock("text")
				wrote = true
				writeAnthropicEvent(w, fl, "content_block_delta", map[string]any{
					"type": "content_block_delta", "index": curIdx,
					"delta": map[string]any{"type": "text_delta", "text": e.text},
				})
			case evConv:
				s.setConv(convKey, e.conv, e.section, acct)
			case evFinish:
				if e.brief != "" && !wrote && sk.final.Len() == 0 {
					openBlock("text")
					wrote = true
					sk.final.WriteString(e.brief)
					writeAnthropicEvent(w, fl, "content_block_delta", map[string]any{
						"type": "content_block_delta", "index": curIdx,
						"delta": map[string]any{"type": "text_delta", "text": e.brief},
					})
				}
			}
		}
	}
}

func (s *Server) anthropicWholeOut(w http.ResponseWriter, r *http.Request, body io.Reader, convKey, acct string, opt chatDispatchOpts) (int, bool) {
	sk := &sink{ch: make(chan ev, 256)}
	var briefFallback string
	done := make(chan struct{})
	go func() {
		for e := range sk.ch {
			switch e.kind {
			case evConv:
				s.setConv(convKey, e.conv, e.section, acct)
			case evFinish:
				if e.brief != "" && briefFallback == "" {
					briefFallback = e.brief
				}
			}
		}
		close(done)
	}()
	err := doubao.Pump(body, sk)
	close(sk.ch)
	<-done
	if err != nil && err != io.EOF {
		writeAnthropicErr(w, http.StatusBadGateway, "上游流读取失败: "+err.Error())
		return http.StatusBadGateway, false
	}
	text := sk.final.String()
	if text == "" {
		text = briefFallback
	}
	reasoning := sk.reason.String()
	if text == "" && reasoning == "" {
		writeAnthropicErr(w, http.StatusBadGateway, "上游没有返回内容")
		return http.StatusBadGateway, false
	}
	content := make([]map[string]any, 0, 2)
	if reasoning != "" {
		content = append(content, map[string]any{"type": "thinking", "thinking": reasoning})
	}
	if text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	outTok := estimateTokens(text + reasoning)
	writeJSON(w, http.StatusOK, map[string]any{
		"id":            "msg_" + shortHash(convKey+newUUID()),
		"type":          "message",
		"role":          "assistant",
		"model":         opt.displayModel,
		"content":       content,
		"stop_reason":   "end_turn",
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":  opt.promptTokens,
			"output_tokens": outTok,
		},
	})
	chars := utf8.RuneCountInString(text)
	logf("ok acct=%s model=%s proto=anthropic stream=false latency=%s chars=%d", acct, opt.displayModel, time.Since(opt.started).Round(time.Millisecond), chars)
	s.recordUsage(apiKeyFrom(r.Context()), opt.displayModel, chars, http.StatusOK, int(time.Since(opt.started)/time.Millisecond))
	return http.StatusOK, false
}
