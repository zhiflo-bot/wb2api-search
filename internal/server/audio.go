// audio.go 语音能力的两条 OpenAI 兼容端点：
//
//	POST /v1/audio/transcriptions   语音转文本（multipart: file / audio）
//	POST /v1/audio/speech           文本转语音（JSON → WAV 或裸 PCM）
//
// 上游协议见 internal/upstream/speech.go。选号与在途名额与 chat/search 同口径：
// 纯轮换、不粘性（一次转写没有上下文，粘住单号只会把该号打穿）。
package server

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"

	"workbuddy2api/internal/upstream"
)

const (
	// audioAttempts 一条请求最多试几个号（与 chat 的轮转口径一致）。
	audioAttempts = 3
	// maxAudioBytes 上游接受的音频上限（3MiB），超了在本地就拒，不打上游。
	maxAudioBytes = 3 << 20
	// audioBodySlack multipart 头与 boundary 的余量；超出部分是畸形请求。
	audioBodySlack = 64 << 10
)

// speechRequest /v1/audio/speech 的请求体（OpenAI 形状的一个子集）。
type speechRequest struct {
	Model          string `json:"model"`
	Voice          string `json:"voice"`
	Input          string `json:"input"`
	ResponseFormat string `json:"response_format"`
	Realm          string `json:"realm"`
}

// transcriptions 处理语音转文本。
func (h *Handler) transcriptions(w http.ResponseWriter, r *http.Request) {
	// 先钳住请求体再解析：ParseMultipartForm 会把超出内存的部分落到临时文件，
	// 限额必须在读盘之前生效。
	r.Body = http.MaxBytesReader(w, r.Body, maxAudioBytes+audioBodySlack)
	if err := r.ParseMultipartForm(maxAudioBytes); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeAudioError(w, http.StatusRequestEntityTooLarge, "audio_too_large",
				fmt.Sprintf("请求体超过 %d 字节；上游最多接受 3MB 音频", maxAudioBytes))
			return
		}
		writeAudioError(w, http.StatusBadRequest, "invalid_request",
			"需要 multipart/form-data 并带音频文件："+err.Error())
		return
	}
	// 超限部分会被落到 /tmp，不删就每次漏 3MB 临时文件。
	defer func() { _ = r.MultipartForm.RemoveAll() }()

	file, fh, err := audioPart(r)
	if err != nil {
		writeAudioError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	defer file.Close()
	if fh.Size > maxAudioBytes {
		writeAudioError(w, http.StatusRequestEntityTooLarge, "audio_too_large",
			fmt.Sprintf("音频 %d 字节，上游最多接受 %d 字节", fh.Size, maxAudioBytes))
		return
	}
	audio, err := io.ReadAll(io.LimitReader(file, maxAudioBytes))
	if err != nil {
		writeAudioError(w, http.StatusBadRequest, "invalid_request", "读取音频失败："+err.Error())
		return
	}
	if len(audio) == 0 {
		writeAudioError(w, http.StatusBadRequest, "invalid_request", "音频文件为空")
		return
	}

	// response_format：OpenAI 允许 json / text；srt/vtt/verbose_json 要时间戳，
	// 上游不返回，明确拒掉而不是静默降级。
	format := strings.ToLower(strings.TrimSpace(r.FormValue("response_format")))
	switch format {
	case "", "json", "text":
	default:
		writeAudioError(w, http.StatusBadRequest, "invalid_request",
			fmt.Sprintf("不支持 response_format=%q：上游不返回时间戳，可选 json / text", format))
		return
	}
	realm := audioRealm(r.FormValue("realm"), r.FormValue("model"))

	tried := map[string]bool{}
	var lastErr error
	for attempt := 0; attempt < audioAttempts; attempt++ {
		acct := h.cfg.Pool.PickExcludingForRealm(tried, "", realm)
		if acct == nil {
			break
		}
		tried[acct.UID] = true
		if !h.cfg.Pool.Acquire(acct.UID) {
			continue
		}
		text, err := h.cfg.Upstream.Transcribe(r.Context(), acct, fh.Filename, fh.Header.Get("Content-Type"), audio)
		h.cfg.Pool.Release(acct.UID)
		if err == nil {
			if format == "text" {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte(text))
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"text": text})
			return
		}
		lastErr = err
	}

	status := http.StatusServiceUnavailable
	if lastErr != nil {
		status = http.StatusBadGateway
		if ue, ok := lastErr.(*upstream.Error); ok && ue.Status >= 400 {
			status = ue.Status
		}
	} else {
		lastErr = fmt.Errorf("没有可用的 %s 账号", realm)
	}
	writeAudioError(w, status, "upstream_error", lastErr.Error())
}

// speech 处理文本转语音。
func (h *Handler) speech(w http.ResponseWriter, r *http.Request) {
	var req speechRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeAudioError(w, http.StatusBadRequest, "invalid_request", "请求体不是合法 JSON："+err.Error())
		return
	}
	req.Input = strings.TrimSpace(req.Input)
	if req.Input == "" {
		writeAudioError(w, http.StatusBadRequest, "invalid_request", "input 不能为空")
		return
	}
	// 只出 pcm / wav：上游给的是裸 PCM，mp3/opus 需要编码器，不在这里做。
	format := strings.ToLower(strings.TrimSpace(req.ResponseFormat))
	switch format {
	case "", "wav":
		format = "wav"
	case "pcm":
	default:
		writeAudioError(w, http.StatusBadRequest, "invalid_request",
			fmt.Sprintf("不支持 response_format=%q：可选 wav / pcm", req.ResponseFormat))
		return
	}
	realm := audioRealm(req.Realm, req.Model)

	tried := map[string]bool{}
	var lastErr error
	for attempt := 0; attempt < audioAttempts; attempt++ {
		acct := h.cfg.Pool.PickExcludingForRealm(tried, "", realm)
		if acct == nil {
			break
		}
		tried[acct.UID] = true
		if !h.cfg.Pool.Acquire(acct.UID) {
			continue
		}
		pcm, err := h.cfg.Upstream.Speech(r.Context(), acct, req.Input, req.Voice)
		h.cfg.Pool.Release(acct.UID)
		if err == nil {
			if format == "pcm" {
				w.Header().Set("Content-Type", "audio/pcm")
				w.Header().Set("X-Sample-Rate", fmt.Sprint(upstream.TTSSampleRate))
				_, _ = w.Write(pcm)
				return
			}
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wavFromPCM(pcm, upstream.TTSSampleRate))
			return
		}
		lastErr = err
	}

	status := http.StatusServiceUnavailable
	if lastErr != nil {
		status = http.StatusBadGateway
		if ue, ok := lastErr.(*upstream.Error); ok && ue.Status >= 400 {
			status = ue.Status
		}
	} else {
		lastErr = fmt.Errorf("没有可用的 %s 账号", realm)
	}
	writeAudioError(w, status, "upstream_error", lastErr.Error())
}

// audioRealm 决定用哪一域账号：显式 realm 优先，其次 model 的 [cn:] / [global:] 前缀，
// 都没有就按 cn（与 chat 默认一致）。
func audioRealm(reqRealm, model string) string {
	switch strings.ToLower(strings.TrimSpace(reqRealm)) {
	case "cn", "global":
		return strings.ToLower(strings.TrimSpace(reqRealm))
	}
	switch {
	case strings.HasPrefix(model, "[global:]"):
		return "global"
	case strings.HasPrefix(model, "[cn:]"):
		return "cn"
	}
	return "cn"
}

// audioPart 取上传的音频：OpenAI 用 file，其它工具用 audio，两个都认。
func audioPart(r *http.Request) (multipart.File, *multipart.FileHeader, error) {
	for _, field := range []string{"file", "audio"} {
		if f, fh, err := r.FormFile(field); err == nil {
			// 上游按 mime 判格式；客户端不带时按扩展名补一次。
			if fh.Header.Get("Content-Type") == "" {
				if ct := mime.TypeByExtension(filepath.Ext(fh.Filename)); ct != "" {
					fh.Header.Set("Content-Type", ct)
				}
			}
			return f, fh, nil
		}
	}
	return nil, nil, errors.New("缺少音频文件：multipart 字段需为 file（OpenAI）或 audio")
}

// wavFromPCM 把 s16le 单声道 PCM 包成 WAV（44 字节标准头）。
func wavFromPCM(pcm []byte, sampleRate int) []byte {
	const (
		channels    = 1
		bitsPerByte = 8
	)
	byteRate := sampleRate * channels * 16 / bitsPerByte
	blockAlign := channels * 16 / bitsPerByte

	buf := make([]byte, 44, 44+len(pcm))
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+len(pcm)))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(buf[22:24], channels)
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(byteRate))
	binary.LittleEndian.PutUint16(buf[32:34], uint16(blockAlign))
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(len(pcm)))
	return append(buf, pcm...)
}

// writeAudioError 输出 OpenAI 形状的错误体。
func writeAudioError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "invalid_request_error",
			"code":    code,
		},
	})
}
