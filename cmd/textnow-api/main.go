package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"textnow-api/internal/auth"
	"textnow-api/internal/server"
	"textnow-api/internal/textnow"
	"textnow-api/internal/watcher"
)

type config struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	Cookie       string `json:"cookie"`
	CookieFile   string `json:"cookieFile"`
	Username     string `json:"username"`
	XSRFToken    string `json:"xsrfToken"`
	UserAgent    string `json:"userAgent"`
	PollInterval string `json:"pollInterval"`
	WebhookURL   string `json:"webhookUrl"`
	BrowserPath  string `json:"browser"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Support `textnow-api login` subcommand.
	if len(os.Args) > 1 && os.Args[1] == "login" {
		runLoginSubcommand(ctx, os.Args[2:])
		return
	}

	var (
		flagAddr         = flag.String("addr", "", "listen address (e.g. 127.0.0.1:8737)")
		flagCookieFile   = flag.String("cookie-file", "", "path to file containing the TextNow Cookie header")
		flagConfig       = flag.String("config", "server-config.json", "path to optional JSON config file")
		flagPollInterval = flag.String("poll-interval", "", "continuous inbound scan interval (e.g. 5s, 0 to disable)")
		flagWebhookURL   = flag.String("webhook", "", "optional URL to POST incoming SMS JSON to")
		flagBrowser      = flag.String("browser", "", "path to Chrome/Edge/Brave binary for interactive login")
		flagLogin        = flag.Bool("login", false, "force interactive browser sign-in before starting the server")
	)
	flag.Parse()

	cfg := loadConfig(*flagConfig)

	var (
		cookie       string
		cookieSource string
		err          error
	)

	if !*flagLogin {
		cookie, cookieSource, err = resolveCookie(cfg, *flagCookieFile)
	}
	if *flagLogin || err != nil {
		if err != nil && !*flagLogin {
			log.Println("No saved TextNow session found — launching browser sign-in...")
		}
		outPath := firstNonEmpty(*flagCookieFile, os.Getenv("TEXTNOW_COOKIE_FILE"), cfg.CookieFile, "textnow-auth-cookie.txt")
		res, loginErr := auth.InteractiveLogin(ctx, auth.LoginOptions{
			BrowserPath: firstNonEmpty(*flagBrowser, os.Getenv("TEXTNOW_BROWSER"), cfg.BrowserPath),
			OutputPath:  outPath,
		})
		if loginErr != nil {
			log.Fatalf("FATAL: login failed: %v", loginErr)
		}
		log.Printf("Signed in as %s! Saved session to %s", res.Username, res.OutputPath)
		cookie = res.Cookie
		cookieSource = res.OutputPath
	}

	startServer(ctx, cfg, cookie, cookieSource, *flagAddr, *flagPollInterval, *flagWebhookURL)
}

func runLoginSubcommand(ctx context.Context, args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	flagBrowser := fs.String("browser", "", "path to Chrome/Edge/Brave binary")
	flagOut := fs.String("out", "textnow-auth-cookie.txt", "output path for saved cookie file")
	flagStart := fs.Bool("start", false, "start the REST API server immediately after login")
	flagAddr := fs.String("addr", "", "listen address when -start is set")
	flagPoll := fs.String("poll-interval", "", "poll interval when -start is set")
	flagWebhook := fs.String("webhook", "", "webhook URL when -start is set")
	_ = fs.Parse(args)

	res, err := auth.InteractiveLogin(ctx, auth.LoginOptions{
		BrowserPath: firstNonEmpty(*flagBrowser, os.Getenv("TEXTNOW_BROWSER")),
		OutputPath:  *flagOut,
	})
	if err != nil {
		log.Fatalf("FATAL: login failed: %v", err)
	}
	log.Printf("Signed in as %s! Session saved to %s", res.Username, res.OutputPath)

	if *flagStart {
		cfg := loadConfig("server-config.json")
		startServer(ctx, cfg, res.Cookie, res.OutputPath, *flagAddr, *flagPoll, *flagWebhook)
	}
}

func startServer(ctx context.Context, cfg config, cookie, cookieSource, flagAddr, flagPollInterval, flagWebhookURL string) {
	client, err := textnow.NewClient(textnow.Options{
		Cookie:    cookie,
		Username:  firstNonEmpty(os.Getenv("TEXTNOW_USERNAME"), cfg.Username),
		XSRFToken: firstNonEmpty(os.Getenv("TEXTNOW_XSRF_TOKEN"), cfg.XSRFToken),
		UserAgent: firstNonEmpty(os.Getenv("TEXTNOW_USER_AGENT"), cfg.UserAgent),
	})
	if err != nil {
		log.Fatalf("FATAL: %v", err)
	}

	pollInterval := resolvePollInterval(cfg, flagPollInterval)
	webhookURL := firstNonEmpty(flagWebhookURL, os.Getenv("TEXTNOW_WEBHOOK_URL"), cfg.WebhookURL)

	var inboundWatcher *watcher.Watcher
	if pollInterval > 0 {
		inboundWatcher = watcher.New(client, watcher.Options{
			Interval:   pollInterval,
			WebhookURL: webhookURL,
		})
		go inboundWatcher.Start(ctx)
	}

	addr := resolveAddr(cfg, flagAddr)
	srv := &http.Server{
		Addr:              addr,
		Handler:           server.New(client, inboundWatcher),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		log.Printf("TEXTNOW_SMS_API (go standalone) listening on http://%s (cookie: %s)", addr, cookieSource)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("FATAL: listen: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("Shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("Shutdown error: %v", err)
	}
}

func loadConfig(path string) config {
	var cfg config
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Printf("Warning: failed to parse %s: %v", path, err)
	}
	return cfg
}

func resolveAddr(cfg config, flagAddr string) string {
	if strings.TrimSpace(flagAddr) != "" {
		return strings.TrimSpace(flagAddr)
	}
	host := firstNonEmpty(os.Getenv("HOST"), cfg.Host, "127.0.0.1")
	port := 8737
	if cfg.Port > 0 {
		port = cfg.Port
	}
	if envPort := strings.TrimSpace(os.Getenv("PORT")); envPort != "" {
		if p, err := strconv.Atoi(envPort); err == nil && p > 0 {
			port = p
		}
	}
	return fmt.Sprintf("%s:%d", host, port)
}

func resolveCookie(cfg config, flagCookieFile string) (string, string, error) {
	if env := strings.TrimSpace(os.Getenv("TEXTNOW_COOKIE")); env != "" {
		return env, "env:TEXTNOW_COOKIE", nil
	}
	if strings.TrimSpace(cfg.Cookie) != "" {
		return strings.TrimSpace(cfg.Cookie), "server-config.json", nil
	}

	var candidates []string
	if flagCookieFile != "" {
		candidates = append(candidates, flagCookieFile)
	}
	if envFile := strings.TrimSpace(os.Getenv("TEXTNOW_COOKIE_FILE")); envFile != "" {
		candidates = append(candidates, envFile)
	}
	if strings.TrimSpace(cfg.CookieFile) != "" {
		candidates = append(candidates, strings.TrimSpace(cfg.CookieFile))
	}

	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}

	defaultNames := []string{"textnow-auth-cookie.txt", "textnow-cookie.txt"}
	for _, name := range defaultNames {
		candidates = append(candidates, name)
		candidates = append(candidates, filepath.Join("..", name))
		if exeDir != "" {
			candidates = append(candidates, filepath.Join(exeDir, name))
			candidates = append(candidates, filepath.Join(exeDir, "..", name))
		}
	}

	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if content := strings.TrimSpace(string(data)); content != "" {
			abs, _ := filepath.Abs(p)
			if abs != "" {
				return content, abs, nil
			}
			return content, p, nil
		}
	}

	return "", "", errors.New("no TextNow session cookie found")
}

func resolvePollInterval(cfg config, flagVal string) time.Duration {
	raw := firstNonEmpty(flagVal, os.Getenv("POLL_INTERVAL"), cfg.PollInterval)
	if raw == "" {
		return 5 * time.Second
	}
	if raw == "0" || strings.EqualFold(raw, "off") || strings.EqualFold(raw, "false") {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		log.Printf("Warning: invalid poll interval %q (%v); defaulting to 5s", raw, err)
		return 5 * time.Second
	}
	return d
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
