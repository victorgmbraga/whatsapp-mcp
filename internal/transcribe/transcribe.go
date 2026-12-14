// Package transcribe turns voice notes into searchable text.
//
// Voice notes are the biggest blind spot in a WhatsApp archive. A three minute
// message can hold the whole decision and none of it is findable. Once a
// transcript lands in the store, the FTS5 trigger indexes it automatically and
// it becomes searchable alongside typed messages.
//
// Every provider is optional and off by default. A default install transcribes
// nothing and sends no audio anywhere.
package transcribe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// RetryableError marks a transient transcription failure (such as HTTP 429
// or 5xx) that callers may safely retry after an optional delay.
type RetryableError struct {
	Err        error
	RetryAfter time.Duration
}

func (e *RetryableError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *RetryableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsRetryable reports whether err is a transient failure and returns any
// server-requested retry delay.
func IsRetryable(err error) (time.Duration, bool) {
	var re *RetryableError
	if errors.As(err, &re) && re != nil {
		return re.RetryAfter, true
	}
	return 0, false
}

// Transcriber turns audio bytes into text.
type Transcriber interface {
	// Transcribe returns the spoken text. filename carries the extension so a
	// provider can tell what container it was given.
	Transcribe(ctx context.Context, audio []byte, filename string) (string, error)
	// Name is what gets reported in session_status.
	Name() string
}

// Config selects and configures a provider.
type Config struct {
	// Provider is local, groq, or empty for off.
	Provider string
	// APIKey for groq.
	APIKey string
	// Model overrides the provider default.
	Model string
	// Language is an optional ISO-639-1 hint, for example "es". Leave empty to
	// let the provider detect it, which is what you want for mixed languages.
	Language string
	// Binary is the local whisper executable. Defaults to "whisper", the
	// command line of the openai-whisper Python package.
	Binary string
}

// New builds a Transcriber, or nil if transcription is off.
func New(cfg Config) (Transcriber, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "", "off", "none":
		return nil, nil

	case "local", "whisper":
		bin := cfg.Binary
		if bin == "" {
			bin = "whisper"
		}
		if _, err := exec.LookPath(bin); err != nil {
			return nil, fmt.Errorf("local transcription needs %q on the PATH: install openai-whisper (pip install openai-whisper) and ffmpeg system-wide, or use --transcribe groq", bin)
		}
		return &localWhisper{binary: bin, model: cfg.Model, language: cfg.Language}, nil

	case "groq":
		if cfg.APIKey == "" {
			return nil, fmt.Errorf("groq transcription needs an API key. Set GROQ_API_KEY")
		}
		model := cfg.Model
		if model == "" {
			model = "whisper-large-v3-turbo"
		}
		return &openAICompatible{
			label: "groq", endpoint: "https://api.groq.com/openai/v1/audio/transcriptions",
			apiKey: cfg.APIKey, model: model, language: cfg.Language,
		}, nil

	}

	return nil, fmt.Errorf("unknown transcription provider %q. Choose local or groq", cfg.Provider)
}

// httpClient is shared. Transcription of a long voice note is slow, so the
// timeout is generous rather than the usual few seconds.
var httpClient = &http.Client{Timeout: 5 * time.Minute}

// ── Groq ──
//
// Groq serves an OpenAI compatible transcription endpoint.

type openAICompatible struct {
	label    string
	endpoint string
	apiKey   string
	model    string
	language string
}

func (o *openAICompatible) Name() string { return o.label + "/" + o.model }

func (o *openAICompatible) Transcribe(ctx context.Context, audio []byte, filename string) (string, error) {
	fields := map[string]string{"model": o.model, "response_format": "json"}
	if o.language != "" {
		fields["language"] = o.language
	}

	body, contentType, err := multipartAudio(audio, filename, "file", fields)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.endpoint, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+o.apiKey)
	req.Header.Set("Content-Type", contentType)

	resp, err := httpClient.Do(req)
	return decodeText(ctx, resp, err, o.label)
}

// ── Local whisper ──
//
// The openai-whisper command line. It decodes the Ogg Opus voice note with
// ffmpeg and downloads its model on first use into $XDG_CACHE_HOME/whisper,
// so under systemd that variable must point somewhere writable.

type localWhisper struct {
	binary   string
	model    string
	language string
}

func (l *localWhisper) Name() string { return "local/" + l.binary }

func (l *localWhisper) Transcribe(ctx context.Context, audio []byte, filename string) (string, error) {
	dir, err := os.MkdirTemp("", "whatsapp-mcp-stt")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)

	ext := filepath.Ext(filename)
	if ext == "" {
		ext = ".ogg"
	}
	in := filepath.Join(dir, "audio"+ext)
	if err := os.WriteFile(in, audio, 0o600); err != nil {
		return "", err
	}

	args := []string{in, "--output_format", "txt", "--output_dir", dir, "--fp16", "False"}
	if l.model != "" {
		args = append(args, "--model", l.model)
	}
	if l.language != "" {
		args = append(args, "--language", l.language)
	}

	cmd := exec.CommandContext(ctx, l.binary, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s failed: %v: %s", l.binary, err, strings.TrimSpace(stderr.String()))
	}

	out, err := os.ReadFile(filepath.Join(dir, "audio.txt"))
	if err != nil {
		return "", fmt.Errorf("%s produced no transcript: %w", l.binary, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// ── Shared helpers ──

const maxRetryAfter = 60 * time.Second

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs >= int(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return min(d, maxRetryAfter)
		}
	}
	return 0
}

func multipartAudio(audio []byte, filename, fileField string, fields map[string]string) (io.Reader, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	if filename == "" {
		filename = "audio.ogg"
	}
	part, err := w.CreateFormFile(fileField, filename)
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(audio); err != nil {
		return nil, "", err
	}
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			return nil, "", err
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return &buf, w.FormDataContentType(), nil
}

// decodeText reads the {"text": "..."} response and turns a failure into
// something a person can act on.
func decodeText(ctx context.Context, resp *http.Response, err error, label string) (string, error) {
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		wrapped := fmt.Errorf("%s request failed: %w", label, err)
		if (ctx == nil || ctx.Err() == nil) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return "", &RetryableError{Err: wrapped}
		}
		return "", wrapped
	}
	if resp == nil {
		return "", fmt.Errorf("%s: no response", label)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		wrapped := fmt.Errorf("%s response read failed: %w", label, err)
		if (ctx == nil || ctx.Err() == nil) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return "", &RetryableError{Err: wrapped}
		}
		return "", wrapped
	}

	if resp.StatusCode != http.StatusOK {
		msg := truncateRunes(strings.TrimSpace(string(raw)), 300)
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return "", fmt.Errorf("%s rejected the API key (%d)", label, resp.StatusCode)
		case resp.StatusCode == http.StatusTooManyRequests:
			return "", &RetryableError{
				Err:        fmt.Errorf("%s rate limit reached, try again shortly", label),
				RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			}
		case resp.StatusCode >= http.StatusInternalServerError:
			return "", &RetryableError{
				Err: fmt.Errorf("%s returned %d: %s", label, resp.StatusCode, msg),
			}
		default:
			return "", fmt.Errorf("%s returned %d: %s", label, resp.StatusCode, msg)
		}
	}

	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("%s returned unreadable JSON: %w", label, err)
	}
	return strings.TrimSpace(out.Text), nil
}

func truncateRunes(s string, maxRunes int) string {
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i] + "..."
		}
		count++
	}
	return s
}
