package voicegate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/websocket"
)

// WireEvent is a decoded JSON frame received from `/v1/live` (`studio.voice.v2`).
type WireEvent struct {
	Type string
	Raw  map[string]any
	At   time.Time
}

// StringField extracts a string field from Raw, returning "" if absent or wrong type.
func (e *WireEvent) StringField(key string) string {
	v, ok := e.Raw[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

// Uint64Field extracts an unsigned integer field from Raw.
func (e *WireEvent) Uint64Field(key string) (uint64, bool) {
	v, ok := e.Raw[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || math.Trunc(n) != n {
			return 0, false
		}
		return uint64(n), true
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case json.Number:
		u, err := n.Int64()
		if err != nil || u < 0 {
			return 0, false
		}
		return uint64(u), true
	default:
		return 0, false
	}
}

// Int64Field extracts a signed integer field from Raw.
func (e *WireEvent) Int64Field(key string) (int64, bool) {
	v, ok := e.Raw[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}

// BoolField extracts a boolean field from Raw.
func (e *WireEvent) BoolField(key string) (bool, bool) {
	v, ok := e.Raw[key]
	if !ok || v == nil {
		return false, false
	}
	b, ok := v.(bool)
	return b, ok
}

// StudioReadyInfo holds the negotiated session parameters from `studio.ready`.
type StudioReadyInfo struct {
	Mode         string
	Channel      string
	Local        bool
	SampleRateHz int
	StreamingTTS bool
}

type wsReadResult struct {
	ev  *WireEvent
	err error
}

// StudioClient manages a live `studio.voice.v2` WebSocket connection to `/v1/live`.
type StudioClient struct {
	ws     *websocket.Conn
	ready  StudioReadyInfo
	events chan wsReadResult

	mu           sync.Mutex
	currentEpoch uint64
	closed       bool
}

// DialStudioV2 connects to a real `/v1/live` WebSocket endpoint, performs the
// `session.started` -> `session.update (studio.voice.v2)` -> `studio.ready` -> `studio.start` -> `studio.started`
// handshake, and returns a ready StudioClient.
func DialStudioV2(ctx context.Context, wsURL, bearerToken string, allowRemote bool, instructions string) (*StudioClient, error) {
	parsed, err := url.Parse(strings.TrimSpace(wsURL))
	if err != nil {
		return nil, fmt.Errorf("parse ws-url: %w", err)
	}
	if parsed.Scheme != "ws" && parsed.Scheme != "wss" {
		return nil, fmt.Errorf("ws-url must use ws:// or wss:// scheme, got %q", parsed.Scheme)
	}

	originScheme := "http"
	if parsed.Scheme == "wss" {
		originScheme = "https"
	}
	origin := fmt.Sprintf("%s://%s", originScheme, parsed.Host)

	cfg, err := websocket.NewConfig(wsURL, origin)
	if err != nil {
		return nil, fmt.Errorf("websocket config: %w", err)
	}
	if cfg.Header == nil {
		cfg.Header = make(http.Header)
	}
	if tok := strings.TrimSpace(bearerToken); tok != "" {
		cfg.Header.Set("Authorization", "Bearer "+tok)
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < dialer.Timeout {
			dialer.Timeout = rem
		}
	}
	cfg.Dialer = dialer

	conn, err := websocket.DialConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %s", RedactEndpoint(wsURL), classifyTransportErr(err))
	}

	c := &StudioClient{
		ws:     conn,
		events: make(chan wsReadResult, 512),
	}
	go c.readLoop()

	// 1. Expect initial session.started frame from `/v1/live`.
	hsCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	ev, err := c.ReadEvent(hsCtx)
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("await session.started: %s", classifyReadErr(err))
	}
	if ev.Type == "error" {
		_ = c.Close()
		return nil, fmt.Errorf("server_error_pre_handshake:%s", sanitizeErrorCode(ev.StringField("code")))
	}
	if ev.Type != "session.started" {
		_ = c.Close()
		return nil, fmt.Errorf("unexpected_handshake_event:%s", sanitizeErrorCode(ev.Type))
	}

	// 2. Request upgrade into studio.voice.v2 mode.
	sessObj := map[string]any{
		"mode": "studio.voice.v2",
	}
	if strings.TrimSpace(instructions) != "" {
		sessObj["instructions"] = instructions
	}
	if err := c.SendJSON(map[string]any{
		"type":    "session.update",
		"session": sessObj,
	}); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("send_session_update:%s", classifyTransportErr(err))
	}

	// 3. Await studio.ready (skipping any transient output_audio.cleared emitted during handoff).
	for {
		ev, err = c.ReadEvent(hsCtx)
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("await_studio_ready:%s", classifyReadErr(err))
		}
		if ev.Type == "output_audio.cleared" {
			continue
		}
		if ev.Type == "error" {
			_ = c.Close()
			return nil, fmt.Errorf("studio_v2_rejected:%s", sanitizeErrorCode(ev.StringField("code")))
		}
		if ev.Type == "studio.ready" {
			sr, _ := ev.Uint64Field("sample_rate_hz")
			if sr == 0 {
				sr, _ = ev.Uint64Field("sample_rate")
			}
			local, _ := ev.BoolField("local")
			streaming, _ := ev.BoolField("streaming_tts")
			c.ready = StudioReadyInfo{
				Mode:         ev.StringField("mode"),
				Channel:      ev.StringField("channel"),
				Local:        local,
				SampleRateHz: int(sr),
				StreamingTTS: streaming,
			}
			if c.ready.Mode != "studio.voice.v2" {
				_ = c.Close()
				return nil, fmt.Errorf("unexpected_studio_mode:%s", sanitizeErrorCode(c.ready.Mode))
			}
			break
		}
	}

	// 4. Send studio.start and await studio.started.
	if err := c.SendJSON(map[string]any{
		"type":         "studio.start",
		"allow_remote": allowRemote,
	}); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("send_studio_start:%s", classifyTransportErr(err))
	}
	for {
		ev, err = c.ReadEvent(hsCtx)
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("await_studio_started:%s", classifyReadErr(err))
		}
		if ev.Type == "error" {
			_ = c.Close()
			return nil, fmt.Errorf("studio_start_error:%s", sanitizeErrorCode(ev.StringField("code")))
		}
		if ev.Type == "studio.started" {
			break
		}
	}

	return c, nil
}

func (c *StudioClient) readLoop() {
	defer close(c.events)
	for {
		var rawStr string
		if err := websocket.Message.Receive(c.ws, &rawStr); err != nil {
			if errors.Is(err, io.EOF) {
				c.events <- wsReadResult{err: fmt.Errorf("ws_eof: %w", io.EOF)}
			} else {
				c.events <- wsReadResult{err: fmt.Errorf("ws_read_error:%s", classifyReadErr(err))}
			}
			return
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(rawStr), &obj); err != nil {
			c.events <- wsReadResult{err: fmt.Errorf("ws_invalid_json")}
			return
		}
		ev := &WireEvent{
			Type: stringVal(obj["type"]),
			Raw:  obj,
			At:   time.Now(),
		}
		if ep, ok := ev.Uint64Field("epoch"); ok {
			c.mu.Lock()
			if ep > c.currentEpoch {
				c.currentEpoch = ep
			}
			c.mu.Unlock()
		}
		c.events <- wsReadResult{ev: ev}
	}
}

// ReadyInfo returns the negotiated studio.ready parameters.
func (c *StudioClient) ReadyInfo() StudioReadyInfo {
	return c.ready
}

// Epoch returns the latest server epoch observed by this client.
func (c *StudioClient) Epoch() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.currentEpoch
}

// SendJSON serializes and transmits a JSON frame over the WebSocket.
func (c *StudioClient) SendJSON(payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return fmt.Errorf("websocket closed")
	}
	_ = c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return websocket.Message.Send(c.ws, string(raw))
}

// TryReadEvent pops the next queued event without blocking. Returns (ev, err, true) if an
// event or stream error was ready, or (nil, nil, false) if no event is queued yet.
func (c *StudioClient) TryReadEvent() (*WireEvent, error, bool) {
	select {
	case res, ok := <-c.events:
		if !ok {
			return nil, fmt.Errorf("ws_stream_closed: %w", io.EOF), true
		}
		return res.ev, res.err, true
	default:
		return nil, nil, false
	}
}

// ReadEvent reads the next JSON frame from the WebSocket respecting ctx deadline/cancellation
// without mutating socket read deadlines (race-free across rapid timeouts/settle windows).
func (c *StudioClient) ReadEvent(ctx context.Context) (*WireEvent, error) {
	select {
	case res, ok := <-c.events:
		if !ok {
			return nil, fmt.Errorf("ws_stream_closed: %w", io.EOF)
		}
		return res.ev, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SendCandidateUtterance submits a server-issued candidate_id utterance bound to an exact epoch.
func (c *StudioClient) SendCandidateUtterance(candidateID, text string, epoch uint64) error {
	return c.SendJSON(map[string]any{
		"type":         "voice.utterance",
		"candidate_id": candidateID,
		"utterance_id": candidateID,
		"epoch":        epoch,
		"text":         text,
	})
}

// SetInstructions updates session persona instructions and multi-turn history in studio.voice.v2.
func (c *StudioClient) SetInstructions(instructions string, history []HistoryMessage) error {
	hist := make([]map[string]string, 0, len(history))
	for _, h := range history {
		hist = append(hist, map[string]string{
			"role":    h.Role,
			"content": h.Content,
		})
	}
	return c.SendJSON(map[string]any{
		"type":         "session.instructions",
		"instructions": instructions,
		"history":      hist,
	})
}

// SendUtterance submits an epoch-bound, deduplicated user utterance to studio.voice.v2.
func (c *StudioClient) SendUtterance(utteranceID, text string) error {
	return c.SendJSON(map[string]any{
		"type":         "voice.utterance",
		"utterance_id": utteranceID,
		"epoch":        c.Epoch(),
		"text":         text,
	})
}

// SendSpeak triggers direct TTS synthesis on the current epoch via studio.speak.
func (c *StudioClient) SendSpeak(text string) error {
	return c.SendJSON(map[string]any{
		"type":  "studio.speak",
		"epoch": c.Epoch(),
		"text":  text,
	})
}

// SendAudioFrame transmits one 400-sample (800-byte) 24 kHz mono PCM16 hop to studio.voice.v2.
func (c *StudioClient) SendAudioFrame(offset uint64, pcm []int16, suppressed, overlap bool) error {
	if len(pcm) != HopSamples {
		return fmt.Errorf("input_audio.append requires exactly %d samples, got %d", HopSamples, len(pcm))
	}
	return c.SendJSON(map[string]any{
		"type":       "input_audio.append",
		"offset":     offset,
		"audio":      base64.StdEncoding.EncodeToString(EncodePCM16LE(pcm)),
		"suppressed": suppressed,
		"overlap":    overlap,
	})
}

// SendResync resets server-side audio capture offset cleanly.
func (c *StudioClient) SendResync() error {
	return c.SendJSON(map[string]any{
		"type": "input_audio.resync",
	})
}

// SendBargeInCancel sends a local barge-in cancel (preserving delegated High Brain).
func (c *StudioClient) SendBargeInCancel(detectedMs, stoppedMs int64, source string) error {
	return c.SendJSON(map[string]any{
		"type":                   "response.cancel",
		"reset_input":            false,
		"cancel_brain":           false,
		"barge_in":               true,
		"barge_in_detected_ms":   detectedMs,
		"local_audio_stopped_ms": stoppedMs,
		"vad_trigger_source":     source,
	})
}

// SendStopWorkCancel sends an explicit stop-work cancel targeting an active Brain job_id.
func (c *StudioClient) SendStopWorkCancel(jobID string) error {
	return c.SendJSON(map[string]any{
		"type":         "response.cancel",
		"reset_input":  false,
		"cancel_brain": true,
		"job_id":       jobID,
	})
}

// SendMuteCancel sends R5's mute cancellation/reset sequence (matching liveVoice.ts:709-730).
func (c *StudioClient) SendMuteCancel() error {
	return c.SendJSON(map[string]any{
		"type":         "response.cancel",
		"reset_input":  true,
		"cancel_brain": false,
	})
}

// SendMuteState sends a voice.mute_state transition event (G-V4).
func (c *StudioClient) SendMuteState(muted bool, tsMs int64) error {
	return c.SendJSON(map[string]any{
		"type":  "voice.mute_state",
		"muted": muted,
		"ts_ms": tsMs,
	})
}

// Close sends session.close and closes the underlying WebSocket connection.
func (c *StudioClient) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()

	_ = c.ws.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = websocket.Message.Send(c.ws, `{"type":"session.close"}`)
	return c.ws.Close()
}

func stringVal(v any) string {
	s, _ := v.(string)
	return s
}

func classifyTransportErr(err error) string {
	if err == nil {
		return "ok"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "ws_dial_timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "ws_dial_canceled"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "ws_dial_refused"
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return "ws_conn_reset"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "ws_dial_dns_failed"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "ws_dial_timeout"
	}
	low := strings.ToLower(err.Error())
	switch {
	case strings.Contains(low, "connection refused"):
		return "ws_dial_refused"
	case strings.Contains(low, "timeout"):
		return "ws_dial_timeout"
	case strings.Contains(low, "tls") || strings.Contains(low, "x509") || strings.Contains(low, "certificate"):
		return "ws_dial_tls_failed"
	case strings.Contains(low, "bad status"):
		return "ws_handshake_rejected"
	default:
		return "ws_dial_failed"
	}
}

func classifyReadErr(err error) string {
	if err == nil {
		return "ok"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "ws_read_timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "ws_read_canceled"
	}
	if errors.Is(err, io.EOF) {
		return "ws_read_eof"
	}
	if strings.Contains(err.Error(), "ws_invalid_json") {
		return "ws_invalid_json"
	}
	return "ws_read_failed"
}

func sanitizeErrorCode(code string) string {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" || len(trimmed) > 48 {
		return "unknown_code"
	}
	for _, r := range trimmed {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.') {
			return "unknown_code"
		}
	}
	return trimmed
}
