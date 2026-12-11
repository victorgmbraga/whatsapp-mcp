package transcribe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
