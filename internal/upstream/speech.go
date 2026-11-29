// speech.go 官方语音能力（协议取自 misakano7545/workbuddy2api-panel 的
// internal/upstream/speech.go，来源为官方桌面端包 main/server.js 的静态反查）：
//
//	POST {chatBase}/agenttool/v1/asr   语音转文本（multipart 字段 audio）
//	POST {chatBase}/v2/audio/speech    文本转语音（SSE，PCM base64 分片）
//
// 与 chat 同域（chatBase，realm 决定 CN/global）、同头套件。
//
// 官方还有 WebSocket 流式 ASR（/clientcap/v2/asr/stream），本网关不做。
package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/session"
)

const (
	// ASRPath 语音转文本（multipart，非流式；流式是 WebSocket，不接）。
	ASRPath = "/agenttool/v1/asr"
	// SpeechPath 文本转语音（SSE）。
	SpeechPath = "/v2/audio/speech"

	// TTSModel 官方客户端写死的模型（不在 /v1/models 目录里，是独立端点）。
	TTSModel = "hunyuan-tts-2.5"
	// TTSDefaultVoice 官方默认音色；调用方可覆盖。
	TTSDefaultVoice = "f191_female_cn_tts2.5_flash"
	// TTSSampleRate 官方固定 24kHz；回程 PCM 是 s16le 单声道，转 WAV 时必须用它。
	TTSSampleRate = 24000

	// asrTimeout 单次转写的硬超时（音频最大 3MB，上游实测亚秒级，留足余量）。
	asrTimeout = 60 * time.Second
	// ttsTimeout 单次合成的硬超时（SSE 分片，长文本要多等）。
	ttsTimeout = 120 * time.Second
)

// applySpeechHeaders 给 ASR/TTS 请求套上与 agenttool/chat 同款的指纹与账号头。
//
// 单独一份而不复用 AgentToolSearch 的内联块：那处在 upstream 的文件里，
// 我们只动自己的文件，宁可重复二十行也不去改上游代码。
func (c *Client) applySpeechHeaders(req *http.Request, a *auth.Auth) {
	c.CommonHeaders(req, a)
	c.injectAttribution(req)
	if at := a.AccessTokenValue(); at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	} else {
		req.Header.Set("X-No-Authorization", "1")
	}
	if a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	}
	if !a.IsGlobal() {
		if a.EnterpriseID != "" {
			req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
		} else {
			req.Header.Set("X-No-Enterprise-Id", "1")
		}
		if d := a.DomainValue(); d != "" {
			req.Header.Set("X-Domain", d)
		} else {
			req.Header.Set("X-No-Department-Info", "1")
		}
	}
	c.injectConversationHeaders(req, ChatMeta{
		ConversationID:        session.NewMessageID(),
		ConversationRequestID: session.NewMessageID(),
	})
}

// Transcribe 语音转文本，返回上游识别文本。
//
// 上游要 multipart 字段 `audio`（带文件名与 mime），回 {code,text}；code 非 0 即失败
// （与官方客户端 speechToText 的判定一致）。音频字节原样转发，不转码。
func (c *Client) Transcribe(ctx context.Context, a *auth.Auth, filename, contentType string, audio []byte) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if filename == "" {
		filename = "audio.wav"
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	// 文件名与 mime 都要写进 part 头：上游按 mime 判格式，缺了就报解析失败。
	part, err := mw.CreatePart(map[string][]string{
		"Content-Disposition": {`form-data; name="audio"; filename="` + filename + `"`},
		"Content-Type":        {contentType},
	})
	if err != nil {
		return "", &Error{Kind: ErrBadParams, Status: http.StatusBadRequest, Msg: "build asr multipart: " + err.Error()}
	}
	if _, err := part.Write(audio); err != nil {
		return "", &Error{Kind: ErrBadParams, Status: http.StatusBadRequest, Msg: "write asr multipart: " + err.Error()}
	}
	if err := mw.Close(); err != nil {
		return "", &Error{Kind: ErrBadParams, Status: http.StatusBadRequest, Msg: "close asr multipart: " + err.Error()}
	}

	ctx, cancel := context.WithTimeout(ctx, asrTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.chatBase(a)+ASRPath, &buf)
	if err != nil {
		return "", &Error{Kind: ErrBadParams, Status: http.StatusBadRequest, Msg: "build asr request: " + err.Error()}
	}
	c.applySpeechHeaders(req, a)
	// CommonHeaders 会给所有请求写死 Content-Type: application/json，multipart 的
	// boundary 被抹掉后上游只会报 15052「failed to parse multipart form」——必须
	// 在它之后把真实 Content-Type 设回来。
	req.Header.Set("Content-Type", mw.FormDataContentType())

	client, cerr := c.clientFor(a, false)
	if cerr != nil {
		return "", wrapTransport(a, cerr)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", wrapTransport(a, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", wrapTransport(a, fmt.Errorf("read asr body: %w", err))
	}
	if resp.StatusCode >= 400 {
		kind := Classify(resp.StatusCode, string(raw))
		if kind == ErrNone {
			kind = ErrClient
		}
		return "", &Error{Kind: kind, Status: resp.StatusCode, Msg: truncate(string(raw), 200)}
	}
	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", &Error{Kind: ErrServer, Status: resp.StatusCode, Msg: "asr response parse failed: " + truncate(string(raw), 160)}
	}
	if env.Code != 0 {
		// 业务码按 Classify 认的 marker 形态一起交出去：有些码只能靠码本身判。
		mark := fmt.Sprintf(`"code":%d %s`, env.Code, env.Msg)
		kind := Classify(resp.StatusCode, mark)
		if kind == ErrNone {
			kind = ErrClient
		}
		return "", &Error{Kind: kind, Status: resp.StatusCode, Msg: fmt.Sprintf("asr code=%d msg=%s", env.Code, truncate(env.Msg, 160))}
	}
	return env.Text, nil
}

// Speech 合成语音，返回 PCM（s16le 单声道，采样率 TTSSampleRate）。
//
// 返回 PCM 而不是 WAV：PCM 是上游原始产物，封装格式属于对外契约，由 server 层
// 按调用方要的 response_format 决定。
func (c *Client) Speech(ctx context.Context, a *auth.Auth, text, voice string) ([]byte, error) {
	if voice == "" {
		voice = TTSDefaultVoice
	}
	body, err := json.Marshal(map[string]any{
		"model":  TTSModel,
		"stream": true,
		"speech": map[string]any{
			"input":           text,
			"voice":           voice,
			"response_format": "pcm",
			"sample_rate":     TTSSampleRate,
		},
	})
	if err != nil {
		return nil, &Error{Kind: ErrBadParams, Status: http.StatusBadRequest, Msg: "marshal tts body: " + err.Error()}
	}

	ctx, cancel := context.WithTimeout(ctx, ttsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.chatBase(a)+SpeechPath, bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Kind: ErrBadParams, Status: http.StatusBadRequest, Msg: "build tts request: " + err.Error()}
	}
	c.applySpeechHeaders(req, a)
	req.Header.Set("Content-Type", "application/json")
	// 声明 SSE，让中间层不加缓冲（上游不看 Accept，照样回 SSE）。
	req.Header.Set("Accept", "text/event-stream")

	client, cerr := c.clientFor(a, false)
	if cerr != nil {
		return nil, wrapTransport(a, cerr)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, wrapTransport(a, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		kind := Classify(resp.StatusCode, string(raw))
		if kind == ErrNone {
			kind = ErrClient
		}
		return nil, &Error{Kind: kind, Status: resp.StatusCode, Msg: truncate(string(raw), 200)}
	}

	// 一帧 base64 PCM 就有几十 KB，默认 64KiB 的行缓冲不够。
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	var pcm []byte
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			break
		}
		var ev struct {
			Type  string `json:"type"`
			Audio struct {
				Data string `json:"data"`
			} `json:"audio"`
			Error *struct {
				Message string `json:"message"`
				Code    any    `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return nil, &Error{Kind: ErrServer, Status: resp.StatusCode, Msg: "tts stream returned invalid json: " + truncate(string(payload), 120)}
		}
		// 上游会在 SSE 里回错误帧；不认它就会一路掉到「completed without audio」，
		// 把上游的真实原因咽掉。
		if ev.Error != nil && (ev.Error.Message != "" || ev.Error.Code != nil) {
			kind := Classify(http.StatusBadGateway, payload)
			if kind == ErrNone {
				kind = ErrServer
			}
			return nil, &Error{Kind: kind, Status: http.StatusBadGateway, Msg: "tts stream error: " + truncate(ev.Error.Message, 160)}
		}
		switch ev.Type {
		case "speech.audio.delta":
			chunk, derr := base64.StdEncoding.DecodeString(ev.Audio.Data)
			if derr != nil {
				return nil, &Error{Kind: ErrServer, Status: resp.StatusCode, Msg: "tts audio delta is not base64"}
			}
			pcm = append(pcm, chunk...)
		case "speech.audio.done":
			return pcm, nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, wrapTransport(a, fmt.Errorf("read tts stream: %w", err))
	}
	if len(pcm) == 0 {
		return nil, &Error{Kind: ErrServer, Status: resp.StatusCode, Msg: "tts stream completed without audio"}
	}
	// 没见到 done 就说明 SSE 被提前切断，pcm 只是半段音频；当成功返回会让调用方
	// 拿到 200 + 残缺录音。
	return nil, &Error{Kind: ErrServer, Status: resp.StatusCode, Msg: fmt.Sprintf("tts stream truncated after %d bytes: no speech.audio.done", len(pcm))}
}
