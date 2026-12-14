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
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/victorgmbraga/whatsapp-mcp/internal/mcpserver"
	"github.com/victorgmbraga/whatsapp-mcp/internal/store"
	"github.com/victorgmbraga/whatsapp-mcp/internal/transcribe"
	"github.com/victorgmbraga/whatsapp-mcp/internal/wa"
)

// version is overridden at release time with -ldflags.
var version = "dev"

const defaultMediaCacheMax = "10GiB"

const usage = `whatsapp-mcp - a read-only WhatsApp MCP server for a local agent

Usage:
  whatsapp-mcp [flags]          Serve MCP over HTTP (run login first)
  whatsapp-mcp login            Link this device and exit
  whatsapp-mcp version          Print the version

Flags:
  --data-dir PATH     Where the session and message database live
                      (default: ~/.whatsapp-mcp)
  --http ADDR         Loopback address to listen on (default 127.0.0.1:8787).
                      Anything that is not loopback is refused
  --token-file PATH   File holding the bearer token the agent must present.
                      Required to serve. A file rather than a flag, because
                      every user on the machine can read a process's flags.
                      Under systemd, pass it with LoadCredential
  --media-cache-max SIZE
                      Maximum downloaded media kept on disk (default 10GiB).
                      Pass 0 to disable cache eviction. Or set
                      WHATSAPP_MEDIA_CACHE_MAX
  --debug             Verbose WhatsApp protocol logging on stderr
  --device-name NAME  What shows under Linked Devices on your phone.
                      Default "WhatsApp MCP". Only applied when pairing, so
                      changing it means unlinking and pairing again

Transcription (optional, off by default):
  --transcribe NAME   local or groq. Turns voice notes into searchable text
  --transcribe-model  Override the provider's default model
  --transcribe-lang   ISO-639-1 hint such as pt. Omit to auto detect, which
                      is what you want for mixed languages

  groq reads GROQ_API_KEY from the environment, never from a flag.
  local runs the openai-whisper command, which needs ffmpeg, and sends
  nothing anywhere.

Optional WHATSAPP_ALLOWED_CHATS restricts reads to comma-separated chat JIDs.
An empty value is refused. Unset it to read all chats.

This server cannot send messages. There is no flag to turn that on.

Docs: https://github.com/victorgmbraga/whatsapp-mcp
`

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "whatsapp-mcp: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	return runArgs(os.Args[1:], os.Stdout, os.Stderr)
}

func runArgs(args []string, stdout, stderr io.Writer) error {
	defaultDir := ""
	if home, err := os.UserHomeDir(); err == nil {
		defaultDir = filepath.Join(home, ".whatsapp-mcp")
	}

	fs := flag.NewFlagSet("whatsapp-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }

	dataDir := fs.String("data-dir", defaultDir, "where session and history live")
	debug := fs.Bool("debug", false, "verbose protocol logging")
	deviceName := fs.String("device-name", "WhatsApp MCP", "name shown under Linked Devices on your phone")
	httpAddr := fs.String("http", "127.0.0.1:8787", "loopback address to listen on")
	tokenFile := fs.String("token-file", "", "file holding the bearer token")
	mediaCacheRaw := fs.String("media-cache-max", defaultMediaCacheMax, "maximum downloaded media kept on disk (0 disables eviction)")
	sttProvider := fs.String("transcribe", "", "local or groq")
	sttModel := fs.String("transcribe-model", "", "override the provider default model")
	sttLang := fs.String("transcribe-lang", "", "ISO-639-1 language hint")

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
		fmt.Fprintln(stdout, version)
		return nil
	case "", "login":
		// handled below
	default:
		fs.Usage()
		return fmt.Errorf("unknown command %q", command)
	}

	var mediaCacheFlagSet bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "media-cache-max" {
			mediaCacheFlagSet = true
		}
	})
	mediaCacheMax, err := resolveMediaCacheMax(*mediaCacheRaw, mediaCacheFlagSet, os.LookupEnv)
	if err != nil {
		return err
	}

	if *dataDir == "" {
		return fmt.Errorf("could not determine a home directory, pass --data-dir")
	}

	// Check everything serving needs before touching WhatsApp, so a bad
	// config fails at once instead of after a connection is made.
	var token string
	var allowed []string
	if command == "" {
		var err error
		if raw, set := os.LookupEnv("WHATSAPP_ALLOWED_CHATS"); set {
			allowed, err = parseAllowedChats(raw)
			if err != nil {
				return err
			}
		}
		if token, err = readToken(*tokenFile); err != nil {
			return err
		}
		if err := mcpserver.RequireLoopback(*httpAddr); err != nil {
			return err
		}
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
		APIKey:   os.Getenv("GROQ_API_KEY"),
		Model:    *sttModel,
		Language: *sttLang,
	})
	if err != nil {
		return err
	}
	if stt != nil {
		fmt.Fprintf(stderr, "Transcribing voice notes with %s.\n", stt.Name())
	}

	client, err := wa.New(ctx, wa.Options{
		DataDir:            *dataDir,
		Store:              st,
		Out:                stderr,
		Debug:              *debug,
		Transcriber:        stt,
		DeviceName:         *deviceName,
		MediaCacheMaxBytes: mediaCacheMax,
	})
	if err != nil {
		return err
	}
	defer client.Disconnect()

	// A service must not sit drawing QR codes into its log. Pairing is done
	// once, by hand, with the login command.
	if command == "" && !client.Status().Paired {
		return fmt.Errorf("not linked to WhatsApp yet. Run the login command first, as the same user and with the same --data-dir")
	}

	if err := client.Connect(ctx); err != nil {
		return err
	}

	if command == "login" {
		if err := client.WaitForAuthentication(ctx); err != nil {
			return err
		}
		fmt.Fprintln(stderr, "Linked. Start the service now.")
		return nil
	}

	mcpserver.Version = version
	fmt.Fprintln(stderr, "Read-only. This server cannot send messages.")

	return serveHTTP(ctx, mcpserver.Deps{Store: st.Scope(allowed), Client: client}, *httpAddr, token, stderr)
}

var byteSizeUnits = map[string]uint64{
	"":    1,
	"b":   1,
	"k":   1 << 10,
	"kib": 1 << 10,
	"kb":  1000,
	"m":   1 << 20,
	"mib": 1 << 20,
	"mb":  1000 * 1000,
	"g":   1 << 30,
	"gib": 1 << 30,
	"gb":  1000 * 1000 * 1000,
	"t":   1 << 40,
	"tib": 1 << 40,
	"tb":  1000 * 1000 * 1000 * 1000,
}

func resolveMediaCacheMax(flagVal string, flagSet bool, envLookup func(string) (string, bool)) (int64, error) {
	raw := flagVal
	if !flagSet {
		if envVal, ok := envLookup("WHATSAPP_MEDIA_CACHE_MAX"); ok {
			raw = envVal
		}
	}
	n, err := parseByteSize(raw)
	if err != nil {
		return 0, fmt.Errorf("--media-cache-max: %w", err)
	}
	return n, nil
}

func parseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("size cannot be empty")
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}
	n, err := strconv.ParseUint(s[:i], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid byte size %q: %w", raw, err)
	}
	unit := strings.ToLower(strings.TrimSpace(s[i:]))
	mult, ok := byteSizeUnits[unit]
	if !ok {
		return 0, fmt.Errorf("unknown size suffix in %q", raw)
	}
	if n > uint64(math.MaxInt64)/mult {
		return 0, fmt.Errorf("byte size %q is too large", raw)
	}
	return int64(n * mult), nil
}

func parseAllowedChats(raw string) ([]string, error) {
	valid := regexp.MustCompile(`^([0-9]+@(s\.whatsapp\.net|lid)|[0-9]+(-[0-9]+)?@g\.us)$`)
	jids := strings.Split(raw, ",")
	for i, jid := range jids {
		jids[i] = strings.TrimSpace(jid)
		if !valid.MatchString(jids[i]) {
			return nil, fmt.Errorf("WHATSAPP_ALLOWED_CHATS requires exact chat JIDs separated by commas")
		}
	}
	return jids, nil
}

// readToken loads the bearer token from a file.
//
// A flag would be visible to every user on the machine through ps, and so
// would the token. A file readable by others is refused for the same reason.
func readToken(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("serving needs --token-file: a file holding the bearer token the agent presents")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("token file: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("token file %s is a directory", path)
	}
	if info.Mode().Perm()&0o004 != 0 {
		return "", fmt.Errorf("token file %s is readable by every user on this machine. chmod o-r it", path)
	}
	if info.Mode().Perm()&0o002 != 0 {
		return "", fmt.Errorf("token file %s is writable by every user on this machine. chmod o-w it", path)
	}
	if info.Size() > 4096 {
		return "", fmt.Errorf("token file %s is unexpectedly large", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("token file: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if len(token) < 32 {
		return "", fmt.Errorf("token in %s is too short to resist guessing; use at least 32 characters", path)
	}
	return token, nil
}

// serveHTTP runs the streamable HTTP transport and shuts down cleanly on
// signal, so the WhatsApp session is not left half open.
func serveHTTP(ctx context.Context, deps mcpserver.Deps, addr, token string, out io.Writer) error {
	return serveHTTPReady(ctx, deps, addr, token, out, nil)
}

func serveHTTPReady(ctx context.Context, deps mcpserver.Deps, addr, token string, out io.Writer, ready chan<- string) error {
	if err := mcpserver.RequireLoopback(addr); err != nil {
		return err
	}
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("refusing to serve HTTP without a token")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	bound := ln.Addr().String()
	httpSrv, err := mcpserver.NewHTTP(deps, bound, token)
	if err != nil {
		_ = ln.Close()
		return err
	}
	// Tie request contexts (including open MCP SSE streams) to ctx so SIGTERM
	// unblocks active streams immediately instead of burning Shutdown's budget.
	httpSrv.BaseContext = func(net.Listener) context.Context { return ctx }

	fmt.Fprintf(out, "MCP server ready on http://%s\n", bound)
	if ready != nil {
		ready <- bound
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err, ok := <-errCh:
		if ok && err != nil {
			return err
		}
		return nil
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := httpSrv.Shutdown(shutdown)
		if errors.Is(err, context.DeadlineExceeded) {
			_ = httpSrv.Close()
			err = nil
		}
		<-errCh
		return err
	}
}

// removedFlags are refused by name with the reason, rather than with the flag
// package's generic "not defined", which would read like a typo to fix.
var removedFlags = func() map[string]string {
	const readOnly = "This server is read-only and cannot send messages"
	m := map[string]string{
		"token":       "Put the token in a file and pass --token-file, so it does not show up in ps",
		"public-host": "The server only listens on loopback for an agent on this machine",
	}
	for _, f := range []string{
		"allow-send", "send-to", "rate-limit", "send-dir",
		"voice", "voice-id",
		"agent-chat", "agent-command", "agent-args", "agent-dir",
	} {
		m[f] = readOnly
	}
	return m
}()

func refuseRemovedFlags(args []string) error {
	for _, arg := range args {
		if arg == "--" {
			return nil
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if reason, ok := removedFlags[name]; ok {
			return fmt.Errorf("--%s was removed. %s", name, reason)
		}
	}
	return nil
}
