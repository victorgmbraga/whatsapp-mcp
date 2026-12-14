package transcribe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

func TestOffByDefault(t *testing.T) {
	for _, p := range []string{"", "off", "none"} {
		got, err := New(Config{Provider: p})
		if err != nil {
			t.Fatalf("provider %q: %v", p, err)
		}
		if got != nil {
			t.Errorf("provider %q should disable transcription, got %v", p, got.Name())
		}
	}
}

func TestUnknownProviderNamesTheValidOnes(t *testing.T) {
	_, err := New(Config{Provider: "assemblyai"})
	if err == nil {
		t.Fatal("want an error for an unknown provider")
	}
	for _, want := range []string{"local", "groq"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error should list %q as a choice, got %q", want, err)
		}
	}
}

func TestGroqRequiresAKey(t *testing.T) {
	if _, err := New(Config{Provider: "groq"}); err == nil {
		t.Error("groq should refuse to start without an API key")
	}
}

// Only local and groq are kept. The others must be refused, not silently
// treated as off.
func TestRemovedProvidersAreRefused(t *testing.T) {
	for _, p := range []string{"openai", "elevenlabs", "eleven"} {
		if _, err := New(Config{Provider: p, APIKey: "k"}); err == nil {
			t.Errorf("%s was removed and should be refused", p)
		}
	}
}

func TestGroqSendsTheExpectedRequest(t *testing.T) {
	var seen *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		seen = r
		w.Write([]byte(`{"text":"hola que tal"}`))
	}))
	defer srv.Close()

	tr := &openAICompatible{
		label: "groq", endpoint: srv.URL,
		apiKey: "k", model: "whisper-large-v3-turbo", language: "es",
	}

	text, err := tr.Transcribe(context.Background(), []byte("audio"), "voice-note.ogg")
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if text != "hola que tal" {
		t.Errorf("want the transcript, got %q", text)
	}

	if h := seen.Header.Get("Authorization"); h != "Bearer k" {
		t.Errorf("want bearer auth, got %q", h)
	}
	if got := seen.FormValue("model"); got != "whisper-large-v3-turbo" {
		t.Errorf("want the model sent, got %q", got)
	}
	if got := seen.FormValue("language"); got != "es" {
		t.Errorf("want the language hint sent, got %q", got)
	}
	if _, _, err := seen.FormFile("file"); err != nil {
		t.Errorf("want the audio in a field called file: %v", err)
	}
}

func TestApiErrorsAreReadable(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{http.StatusUnauthorized, "rejected the API key"},
		{http.StatusTooManyRequests, "rate limit"},
		{http.StatusInternalServerError, "returned 500"},
	}

	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			w.Write([]byte(`{"error":"nope"}`))
		}))

		tr := &openAICompatible{label: "groq", endpoint: srv.URL, apiKey: "k", model: "m"}
		_, err := tr.Transcribe(context.Background(), []byte("a"), "a.ogg")
		srv.Close()

		if err == nil {
			t.Fatalf("status %d should error", c.status)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("status %d: want an error mentioning %q, got %q", c.status, c.want, err)
		}
	}
}

func TestLocalNeedsTheBinaryPresent(t *testing.T) {
	_, err := New(Config{Provider: "local", Binary: "definitely-not-a-real-binary"})
	if err == nil {
		t.Fatal("want an error when the whisper binary is missing")
	}
	if !strings.Contains(err.Error(), "PATH") {
		t.Errorf("the error should explain the PATH problem, got %q", err)
	}
}

func TestIsRetryableStatusCodes(t *testing.T) {
	cases := []struct {
		name          string
		status        int
		retryAfter    string
		wantRetryable bool
		wantDelay     time.Duration
	}{
		{name: "429 without Retry-After", status: http.StatusTooManyRequests, wantRetryable: true},
		{name: "429 with integer Retry-After", status: http.StatusTooManyRequests, retryAfter: "3", wantRetryable: true, wantDelay: 3 * time.Second},
		{name: "429 with large Retry-After capped", status: http.StatusTooManyRequests, retryAfter: "120", wantRetryable: true, wantDelay: 60 * time.Second},
		{name: "429 with invalid Retry-After", status: http.StatusTooManyRequests, retryAfter: "not-a-delay", wantRetryable: true},
		{name: "429 with non-positive Retry-After", status: http.StatusTooManyRequests, retryAfter: "-2", wantRetryable: true},
		{name: "500 internal server error", status: http.StatusInternalServerError, wantRetryable: true},
		{name: "502 bad gateway", status: http.StatusBadGateway, wantRetryable: true},
		{name: "503 service unavailable", status: http.StatusServiceUnavailable, wantRetryable: true},
		{name: "400 bad request", status: http.StatusBadRequest, wantRetryable: false},
		{name: "401 unauthorized", status: http.StatusUnauthorized, wantRetryable: false},
		{name: "403 forbidden", status: http.StatusForbidden, wantRetryable: false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if c.retryAfter != "" {
					w.Header().Set("Retry-After", c.retryAfter)
				}
				w.WriteHeader(c.status)
				w.Write([]byte(`{"error":"test"}`))
			}))
			defer srv.Close()

			tr := &openAICompatible{label: "groq", endpoint: srv.URL, apiKey: "k", model: "m"}
			_, err := tr.Transcribe(context.Background(), []byte("a"), "a.ogg")
			if err == nil {
				t.Fatalf("status %d: expected error", c.status)
			}

			delay, ok := IsRetryable(err)
			if ok != c.wantRetryable {
				t.Fatalf("status %d: IsRetryable ok = %v, want %v (err=%v)", c.status, ok, c.wantRetryable, err)
			}
			if delay != c.wantDelay {
				t.Errorf("status %d: delay = %v, want %v", c.status, delay, c.wantDelay)
			}
		})
	}

	t.Run("429 with HTTP-date Retry-After", func(t *testing.T) {
		future := time.Now().Add(5 * time.Second).UTC().Format(http.TimeFormat)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", future)
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		tr := &openAICompatible{label: "groq", endpoint: srv.URL, apiKey: "k", model: "m"}
		_, err := tr.Transcribe(context.Background(), []byte("a"), "a.ogg")
		delay, ok := IsRetryable(err)
		if !ok || delay <= 0 || delay > 6*time.Second {
			t.Fatalf("expected positive delay <= 6s, got ok=%v delay=%v err=%v", ok, delay, err)
		}
	})

	t.Run("nil and wrapped errors", func(t *testing.T) {
		if delay, ok := IsRetryable(nil); ok || delay != 0 {
			t.Errorf("nil error: got (%v, %v), want (0, false)", delay, ok)
		}
		wrapped := fmt.Errorf("outer: %w", &RetryableError{Err: errors.New("boom"), RetryAfter: 2 * time.Second})
		if delay, ok := IsRetryable(wrapped); !ok || delay != 2*time.Second {
			t.Errorf("wrapped error: got (%v, %v), want (2s, true)", delay, ok)
		}
	})
}

func TestIsRetryableNetworkAndCanceledErrors(t *testing.T) {
	t.Run("network error on closed server is retryable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := srv.URL
		srv.Close()

		tr := &openAICompatible{label: "groq", endpoint: url, apiKey: "k", model: "m"}
		_, err := tr.Transcribe(context.Background(), []byte("a"), "a.ogg")
		if err == nil {
			t.Fatal("expected network error")
		}
		if !strings.Contains(err.Error(), "groq request failed:") {
			t.Errorf("unexpected error message: %q", err)
		}
		if delay, ok := IsRetryable(err); !ok || delay != 0 {
			t.Errorf("expected retryable with 0 delay, got (%v, %v)", delay, ok)
		}
	})

	t.Run("canceled context is not retryable", func(t *testing.T) {
		done := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-done
		}))
		defer func() {
			close(done)
			srv.Close()
		}()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		tr := &openAICompatible{label: "groq", endpoint: srv.URL, apiKey: "k", model: "m"}
		_, err := tr.Transcribe(ctx, []byte("a"), "a.ogg")
		if err == nil {
			t.Fatal("expected error for canceled context")
		}
		if !strings.Contains(err.Error(), "groq request failed:") {
			t.Errorf("unexpected error message: %q", err)
		}
		if _, ok := IsRetryable(err); ok {
			t.Errorf("canceled context error should not be retryable: %v", err)
		}
	})

	t.Run("in-flight canceled context is not retryable", func(t *testing.T) {
		started := make(chan struct{})
		done := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-done
		}))
		defer func() {
			close(done)
			srv.Close()
		}()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started
			cancel()
		}()

		tr := &openAICompatible{label: "groq", endpoint: srv.URL, apiKey: "k", model: "m"}
		_, err := tr.Transcribe(ctx, []byte("a"), "a.ogg")
		if err == nil {
			t.Fatal("expected error for in-flight canceled context")
		}
		if _, ok := IsRetryable(err); ok {
			t.Errorf("in-flight canceled context error should not be retryable: %v", err)
		}
	})

	t.Run("deadline exceeded is not retryable", func(t *testing.T) {
		done := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-done
		}))
		defer func() {
			close(done)
			srv.Close()
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		tr := &openAICompatible{label: "groq", endpoint: srv.URL, apiKey: "k", model: "m"}
		_, err := tr.Transcribe(ctx, []byte("a"), "a.ogg")
		if err == nil {
			t.Fatal("expected error for deadline exceeded")
		}
		if _, ok := IsRetryable(err); ok {
			t.Errorf("deadline exceeded error should not be retryable: %v", err)
		}
	})
}

func writeFakeWhisperScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-whisper.sh")
	content := "#!/bin/sh\nset -eu\n" + body
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write fake whisper script: %v", err)
	}
	return path
}

func TestLocalWhisperTranscribeAndName(t *testing.T) {
	t.Run("success with New, model, language, and fp16 False", func(t *testing.T) {
		argsFile := filepath.Join(t.TempDir(), "args.txt")
		scriptPath := writeFakeWhisperScript(t, fmt.Sprintf(`
printf '%%s\n' "$@" > %q

input="$1"
shift
out_dir=""
fmt=""
model=""
lang=""
fp16=""

while [ "$#" -gt 0 ]; do
  case "$1" in
    --output_format) fmt="$2"; shift 2 ;;
    --output_dir) out_dir="$2"; shift 2 ;;
    --model) model="$2"; shift 2 ;;
    --language) lang="$2"; shift 2 ;;
    --fp16) fp16="$2"; shift 2 ;;
    *) echo "unexpected arg: $1" >&2; exit 1 ;;
  esac
done

[ -f "$input" ] || { echo "missing input: $input" >&2; exit 1; }
[ "$fmt" = "txt" ] || { echo "bad output_format: $fmt" >&2; exit 1; }
[ -n "$out_dir" ] || { echo "missing output_dir" >&2; exit 1; }
[ "$fp16" = "False" ] || { echo "bad fp16: $fp16" >&2; exit 1; }
[ "$model" = "small" ] || { echo "bad model: $model" >&2; exit 1; }
[ "$lang" = "pt" ] || { echo "bad language: $lang" >&2; exit 1; }

printf '  olá mundo  \n' > "$out_dir/audio.txt"
`, argsFile))

		tr, err := New(Config{
			Provider: "local",
			Binary:   scriptPath,
			Model:    "small",
			Language: "pt",
		})
		if err != nil {
			t.Fatalf("New local transcriber: %v", err)
		}
		if got, want := tr.Name(), "local/"+scriptPath; got != want {
			t.Errorf("Name() = %q, want %q", got, want)
		}

		got, err := tr.Transcribe(context.Background(), []byte("ogg-bytes"), "voice-note.ogg")
		if err != nil {
			t.Fatalf("Transcribe: %v", err)
		}
		if got != "olá mundo" {
			t.Errorf("Transcribe = %q, want %q", got, "olá mundo")
		}

		rawArgs, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("read recorded args: %v", err)
		}
		args := strings.Split(strings.TrimSuffix(string(rawArgs), "\n"), "\n")
		if len(args) == 0 || filepath.Base(args[0]) != "audio.ogg" {
			t.Errorf("expected first arg ending in audio.ogg, got %v", args)
		}
		for _, flag := range []string{"--output_format", "txt", "--fp16", "False", "--model", "small", "--language", "pt"} {
			if !slices.Contains(args, flag) {
				t.Errorf("args %v missing %q", args, flag)
			}
		}
	})

	t.Run("non-zero exit propagates stderr", func(t *testing.T) {
		scriptPath := writeFakeWhisperScript(t, `
echo "whisper crashed on CPU" >&2
exit 2
`)
		tr, err := New(Config{Provider: "local", Binary: scriptPath})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = tr.Transcribe(context.Background(), []byte("audio"), "")
		if err == nil {
			t.Fatal("expected error on non-zero exit")
		}
		if !strings.Contains(err.Error(), "failed") || !strings.Contains(err.Error(), "whisper crashed on CPU") {
			t.Errorf("expected stderr propagated in error, got %q", err)
		}
	})

	t.Run("missing audio.txt returns error", func(t *testing.T) {
		scriptPath := writeFakeWhisperScript(t, `
exit 0
`)
		tr, err := New(Config{Provider: "local", Binary: scriptPath})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = tr.Transcribe(context.Background(), []byte("audio"), "clip.mp3")
		if err == nil {
			t.Fatal("expected error when audio.txt is not created")
		}
		if !strings.Contains(err.Error(), "produced no transcript") {
			t.Errorf("unexpected error message: %q", err)
		}
	})

	t.Run("context cancel kills subprocess group", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "child.pid")
		scriptPath := writeFakeWhisperScript(t, fmt.Sprintf(`
sleep 30 &
child=$!
echo "$child" > %q
wait "$child"
`, pidFile))

		tr, err := New(Config{Provider: "local", Binary: scriptPath})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := tr.Transcribe(ctx, []byte("audio"), "voice.ogg")
			done <- err
		}()

		var childPID int
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if raw, err := os.ReadFile(pidFile); err == nil {
				if p, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && p > 0 {
					childPID = p
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		if childPID == 0 {
			cancel()
			t.Fatal("timed out waiting for child process to start")
		}

		cancel()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected error after cancel")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Transcribe did not return promptly after cancel")
		}

		// Verify child process was terminated along with its parent group.
		dead := false
		checkDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(checkDeadline) {
			if err := syscall.Kill(childPID, 0); errors.Is(err, syscall.ESRCH) {
				dead = true
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !dead {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
			t.Fatalf("child process %d survived context cancellation", childPID)
		}
	})
}

func TestTruncatedBodyReadIsRetryableAndUTF8ErrorTruncation(t *testing.T) {
	t.Run("truncated response body is retryable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"text":"par`))
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		defer srv.Close()

		tr := &openAICompatible{label: "groq", endpoint: srv.URL, apiKey: "k", model: "m"}
		_, err := tr.Transcribe(context.Background(), []byte("a"), "a.ogg")
		if err == nil {
			t.Fatal("expected read error on truncated body")
		}
		if _, ok := IsRetryable(err); !ok {
			t.Errorf("expected truncated body error to be retryable, got %v", err)
		}
	})

	t.Run("error message truncation preserves valid UTF-8", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(strings.Repeat("é", 400)))
		}))
		defer srv.Close()

		tr := &openAICompatible{label: "groq", endpoint: srv.URL, apiKey: "k", model: "m"}
		_, err := tr.Transcribe(context.Background(), []byte("a"), "a.ogg")
		if err == nil {
			t.Fatal("expected 400 error")
		}
		if !utf8.ValidString(err.Error()) {
			t.Errorf("truncated error is not valid UTF-8: %q", err.Error())
		}
		if !strings.HasSuffix(err.Error(), "...") {
			t.Errorf("expected ellipsis suffix, got %q", err.Error())
		}
	})
}
