package voicegate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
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
		if n < 0 {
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
		return nil, fmt.Errorf("dial %s: %w", RedactEndpoint(wsURL), err)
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
		return nil, fmt.Errorf("await session.started: %w", err)
	}
	if ev.Type == "error" {
		_ = c.Close()
		return nil, fmt.Errorf("server error before studio.voice.v2: code=%q message=%q", ev.StringField("code"), ev.StringField("message"))
	}
	if ev.Type != "session.started" {
		_ = c.Close()
		return nil, fmt.Errorf("expected session.started, got %q", ev.Type)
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
		return nil, fmt.Errorf("send session.update(studio.voice.v2): %w", err)
	}

	// 3. Await studio.ready (skipping any transient output_audio.cleared emitted during handoff).
	for {
		ev, err = c.ReadEvent(hsCtx)
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("await studio.ready: %w", err)
		}
		if ev.Type == "output_audio.cleared" {
			continue
		}
		if ev.Type == "error" {
			_ = c.Close()
			code := ev.StringField("code")
			msg := ev.StringField("message")
			return nil, fmt.Errorf("studio.voice.v2 rejected (code=%q message=%q)", code, msg)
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
				return nil, fmt.Errorf("unexpected studio.ready mode %q (want studio.voice.v2)", c.ready.Mode)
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
		return nil, fmt.Errorf("send studio.start: %w", err)
	}
	for {
		ev, err = c.ReadEvent(hsCtx)
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("await studio.started: %w", err)
		}
		if ev.Type == "error" {
			_ = c.Close()
			return nil, fmt.Errorf("studio.start error (code=%q message=%q)", ev.StringField("code"), ev.StringField("message"))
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
			c.events <- wsReadResult{err: err}
			return
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(rawStr), &obj); err != nil {
			c.events <- wsReadResult{err: fmt.Errorf("invalid server json: %w", err)}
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

// ReadEvent reads the next JSON frame from the WebSocket respecting ctx deadline/cancellation
// without mutating socket read deadlines (race-free across rapid timeouts/settle windows).
func (c *StudioClient) ReadEvent(ctx context.Context) (*WireEvent, error) {
	select {
	case res, ok := <-c.events:
		if !ok {
			return nil, fmt.Errorf("websocket stream closed")
		}
		return res.ev, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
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
