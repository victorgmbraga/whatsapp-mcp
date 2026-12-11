// Command whatsapp-mcp is a Model Context Protocol server for your personal
// WhatsApp account.
//
// One binary. It links to WhatsApp as a companion device, keeps a local
// searchable copy of your history, and serves that history to an AI agent over
// MCP. It only reads: there is no code path that sends a message.
//
// Nothing is uploaded anywhere. Messages reach a model only when the agent
// calls a tool, and only the results of that call.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/victorgmbraga/whatsapp-mcp/internal/mcpserver"
	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
	"github.com/victorgmbraga/whatsapp-mcp/internal/transcribe"
	"github.com/victorgmbraga/whatsapp-mcp/internal/wa"
)

// version is overridden at release time with -ldflags.
var version = "dev"

const usage = `whatsapp-mcp - a read-only WhatsApp MCP server for AI agents

Usage:
  whatsapp-mcp [flags]          Link if needed, then serve MCP over stdio
  whatsapp-mcp login            Link this device and exit
  whatsapp-mcp version          Print the version

Flags:
  --data-dir PATH     Where the session and message database live
                      (default: ~/.whatsapp-mcp)
  --debug             Verbose WhatsApp protocol logging on stderr
  --device-name NAME  What shows under Linked Devices on your phone.
                      Default "WhatsApp MCP". Only applied when pairing, so
                      changing it means unlinking and pairing again

Remote access (for claude.ai, ChatGPT, and any client that needs a URL):
  --http ADDR         Serve MCP over HTTP instead of stdio, for example
                      127.0.0.1:8765. Binds to loopback unless you say
                      otherwise
  --token TOKEN       Bearer token clients must present. One is generated and
                      printed if you do not supply it. Serving without a token
                      is refused
  --public-host HOST  The hostname a reverse proxy reaches this on. Required
                      behind a proxy, and it is what keeps that safe: only
                      this exact Host header is answered

Transcription (optional, off by default):
  --transcribe NAME   local, groq, openai or elevenlabs. Turns voice notes
                      into searchable text
  --transcribe-model  Override the provider's default model
  --transcribe-lang   ISO-639-1 hint such as es. Omit to auto detect, which
                      is what you want for mixed languages

  API keys are read from the environment, never from flags, so they do not
  end up in your shell history or your client's config file:
    GROQ_API_KEY, OPENAI_API_KEY, ELEVENLABS_API_KEY

  local uses a whisper binary on your PATH and sends nothing anywhere.

This server cannot send messages. There is no flag to turn that on.

Everything is written to stderr. Stdout carries the MCP protocol and must stay
clean, so never redirect stderr into stdout.

Docs: https://github.com/victorgmbraga/whatsapp-mcp
`

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "whatsapp-mcp: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	defaultDir := ""
	if home, err := os.UserHomeDir(); err == nil {
		defaultDir = filepath.Join(home, ".whatsapp-mcp")
	}

	fs := flag.NewFlagSet("whatsapp-mcp", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }

	dataDir := fs.String("data-dir", defaultDir, "where session and history live")
	debug := fs.Bool("debug", false, "verbose protocol logging")
	deviceName := fs.String("device-name", "WhatsApp MCP", "name shown under Linked Devices on your phone")
	httpAddr := fs.String("http", "", "serve MCP over HTTP at this address instead of stdio")
	httpToken := fs.String("token", "", "bearer token for the HTTP transport")
	publicHost := fs.String("public-host", "", "hostname a reverse proxy reaches this on, for example whatsapp.example.com")
	sttProvider := fs.String("transcribe", "", "local, groq, openai or elevenlabs")
	sttModel := fs.String("transcribe-model", "", "override the provider default model")
	sttLang := fs.String("transcribe-lang", "", "ISO-639-1 language hint")

	args := os.Args[1:]
	command := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}
	if err := refuseRemovedFlags(args); err != nil {
		return err
	}
	if err := fs.Parse(args); err != nil {
		return err
	}

	switch command {
	case "version":
		fmt.Println(version)
		return nil
	case "", "login", "serve":
		// handled below
	default:
		fs.Usage()
		return fmt.Errorf("unknown command %q", command)
	}

	if *dataDir == "" {
		return fmt.Errorf("could not determine a home directory, pass --data-dir")
	}

	// Ctrl-C and SIGTERM unwind cleanly so the session is not left half open.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(filepath.Join(*dataDir, "messages.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	stt, err := transcribe.New(transcribe.Config{
		Provider: *sttProvider,
		APIKey:   transcriptionKey(*sttProvider),
		Model:    *sttModel,
		Language: *sttLang,
	})
	if err != nil {
		return err
	}
	if stt != nil {
		fmt.Fprintf(os.Stderr, "Transcribing voice notes with %s.\n", stt.Name())
	}

	client, err := wa.New(ctx, wa.Options{
		DataDir:     *dataDir,
		Store:       st,
		Out:         os.Stderr,
		Debug:       *debug,
		Transcriber: stt,
		DeviceName:  *deviceName,
	})
	if err != nil {
		return err
	}
	defer client.Disconnect()

	if err := client.Connect(ctx); err != nil {
		return err
	}

	if command == "login" {
		fmt.Fprintln(os.Stderr, "Linked. You can now add this server to your AI client.")
		return nil
	}

	mcpserver.Version = version
	fmt.Fprintln(os.Stderr, "Read-only. This server cannot send messages.")

	srv := mcpserver.New(mcpserver.Deps{Store: st, Client: client})

	if *httpAddr != "" {
		return serveHTTP(ctx, srv, *httpAddr, *httpToken, *publicHost)
	}

	fmt.Fprintln(os.Stderr, "MCP server ready on stdio.")
	return srv.Run(ctx, &mcp.StdioTransport{})
}

// serveHTTP runs the streamable HTTP transport and shuts down cleanly on
// signal, so the WhatsApp session is not left half open.
func serveHTTP(ctx context.Context, srv *mcp.Server, addr, token, publicHost string) error {
	if strings.TrimSpace(token) == "" {
		generated, err := mcpserver.NewToken()
		if err != nil {
			return err
		}
		token = generated
		fmt.Fprintf(os.Stderr, "\nGenerated a bearer token for this session:\n\n  %s\n\nPass --token to keep the same one across restarts.\n", token)
	}

	httpSrv, err := mcpserver.HTTPServer(srv, addr, token, publicHost)
	if err != nil {
		return err
	}

	if !strings.HasPrefix(addr, "127.0.0.1") && !strings.HasPrefix(addr, "localhost") {
		fmt.Fprintf(os.Stderr, "\nWarning: %s is not loopback, so this is reachable from your network.\n", addr)
	}
	fmt.Fprintf(os.Stderr, "MCP server ready on http://%s\n", addr)

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutdown)
	}
}

// transcriptionKey reads the provider's key from the environment. Keys are
// never taken as flags, because a flag ends up in shell history and in the
// client config file that launches this process.
func transcriptionKey(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "groq":
		return os.Getenv("GROQ_API_KEY")
	case "openai":
		return os.Getenv("OPENAI_API_KEY")
	case "elevenlabs", "eleven":
		return os.Getenv("ELEVENLABS_API_KEY")
	}
	return ""
}

// removedFlags were how sending, spoken replies and auto-reply were switched
// on. That code is gone, so these are refused by name rather than with the flag
// package's generic "not defined", which would read like a typo to fix.
var removedFlags = []string{
	"allow-send", "send-to", "rate-limit", "send-dir",
	"voice", "voice-id",
	"agent-chat", "agent-command", "agent-args", "agent-dir",
}

func refuseRemovedFlags(args []string) error {
	for _, arg := range args {
		if arg == "--" {
			return nil
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		for _, removed := range removedFlags {
			if name == removed {
				return fmt.Errorf("--%s was removed. This server is read-only and cannot send messages; drop the flag from your client config", removed)
			}
		}
	}
	return nil
}
