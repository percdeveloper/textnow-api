package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"textnow-api/internal/textnow"
)

const TextNowLoginURL = "https://www.textnow.com/login"

// LoginOptions configures the interactive browser login flow.
type LoginOptions struct {
	BrowserPath string
	OutputPath  string
	Timeout     time.Duration
}

// LoginResult is returned when interactive browser sign-in completes.
type LoginResult struct {
	Username   string
	Cookie     string
	OutputPath string
}

type cdpCookie struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
}

// InteractiveLogin opens a fresh, visible Chromium/Edge/Chrome window to TextNow's
// login page, waits for the user to sign in, verifies the session against /api/init,
// writes the minimal auth cookie header to OutputPath, and closes the browser.
func InteractiveLogin(ctx context.Context, opts LoginOptions) (*LoginResult, error) {
	browserPath, err := findBrowser(opts.BrowserPath)
	if err != nil {
		return nil, err
	}
	outputPath := opts.OutputPath
	if outputPath == "" {
		outputPath = "textnow-auth-cookie.txt"
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	port, err := freePort()
	if err != nil {
		return nil, fmt.Errorf("allocate debug port: %w", err)
	}

	tempDir, err := os.MkdirTemp("", "textnow-api-login-*")
	if err != nil {
		return nil, fmt.Errorf("create temp profile dir: %w", err)
	}
	defer func() {
		// Brief pause on Windows so Chrome releases file handles before removal.
		time.Sleep(300 * time.Millisecond)
		_ = os.RemoveAll(tempDir)
	}()

	args := []string{
		"--user-data-dir=" + tempDir,
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--no-first-run",
		"--no-default-browser-check",
		TextNowLoginURL,
	}

	cmd := exec.CommandContext(ctx, browserPath, args...)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("launch browser (%s): %w", browserPath, err)
	}

	browserDone := make(chan error, 1)
	go func() {
		browserDone <- cmd.Wait()
	}()
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}()

	log.Printf("Opened %s — sign in to your TextNow account in the browser window...", filepath.Base(browserPath))

	wsURL, err := waitForCDP(ctx, port, browserDone)
	if err != nil {
		return nil, err
	}

	ws, err := dialWS(ctx, wsURL)
	if err != nil {
		return nil, fmt.Errorf("connect to browser CDP: %w", err)
	}
	defer ws.Close()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	reqID := 1
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("login timed out or canceled: %w", ctx.Err())
		case err := <-browserDone:
			if err != nil {
				return nil, fmt.Errorf("browser closed before login completed (%v)", err)
			}
			return nil, errors.New("browser closed before login completed")
		case <-ticker.C:
			cookies, err := fetchCDPCookies(ws, reqID)
			reqID++
			if err != nil {
				continue
			}

			header := buildAuthCookieHeader(cookies)
			if header == "" {
				continue
			}

			// Verify the session is truly authenticated by calling GET /api/init.
			client, err := textnow.NewClient(textnow.Options{Cookie: header})
			if err != nil {
				continue
			}
			verifyCtx, verifyCancel := context.WithTimeout(ctx, 8*time.Second)
			username, err := client.ResolveUsername(verifyCtx)
			verifyCancel()
			if err != nil || username == "" {
				continue
			}

			// Save cookie file with owner-only permissions.
			if err := os.WriteFile(outputPath, []byte(header+"\n"), 0o600); err != nil {
				return nil, fmt.Errorf("save cookie file %s: %w", outputPath, err)
			}

			// Ask the browser to close gracefully.
			_ = ws.WriteText([]byte(fmt.Sprintf(`{"id":%d,"method":"Browser.close"}`, reqID)))

			absOut, _ := filepath.Abs(outputPath)
			if absOut == "" {
				absOut = outputPath
			}
			return &LoginResult{
				Username:   username,
				Cookie:     header,
				OutputPath: absOut,
			}, nil
		}
	}
}

func waitForCDP(ctx context.Context, port int, browserDone <-chan error) (string, error) {
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/json/version", port)
	hc := &http.Client{Timeout: 2 * time.Second}

	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-browserDone:
			return "", errors.New("browser exited before remote debugging started")
		case <-deadline.C:
			return "", errors.New("timed out waiting for browser remote debugging endpoint")
		case <-ticker.C:
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			resp, err := hc.Do(req)
			if err != nil {
				continue
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				continue
			}
			var info struct {
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			if json.Unmarshal(body, &info) == nil && info.WebSocketDebuggerURL != "" {
				return info.WebSocketDebuggerURL, nil
			}
		}
	}
}

func fetchCDPCookies(ws *wsConn, id int) ([]cdpCookie, error) {
	req := fmt.Sprintf(`{"id":%d,"method":"Storage.getCookies"}`, id)
	if err := ws.WriteText([]byte(req)); err != nil {
		return nil, err
	}
	for {
		raw, err := ws.ReadText()
		if err != nil {
			return nil, err
		}
		var msg struct {
			ID     int `json:"id"`
			Result struct {
				Cookies []cdpCookie `json:"cookies"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg.ID == id {
			return msg.Result.Cookies, nil
		}
	}
}

// buildAuthCookieHeader extracts connect.sid (required), XSRF-TOKEN, and _csrf
// for textnow.com and formats them as a Cookie header string.
func buildAuthCookieHeader(cookies []cdpCookie) string {
	wanted := map[string]string{}
	for _, c := range cookies {
		if !strings.Contains(strings.ToLower(c.Domain), "textnow.com") {
			continue
		}
		switch c.Name {
		case "connect.sid", "XSRF-TOKEN", "_csrf":
			if c.Value != "" {
				wanted[c.Name] = c.Value
			}
		}
	}
	if wanted["connect.sid"] == "" {
		return ""
	}
	var parts []string
	for _, name := range []string{"connect.sid", "XSRF-TOKEN", "_csrf"} {
		if val, ok := wanted[name]; ok {
			parts = append(parts, name+"="+val)
		}
	}
	return strings.Join(parts, "; ")
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func findBrowser(explicit string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		if _, err := os.Stat(explicit); err == nil {
			return explicit, nil
		}
		if p, err := exec.LookPath(explicit); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("browser not found at %q", explicit)
	}

	var candidates []string
	switch runtime.GOOS {
	case "windows":
		pf := os.Getenv("ProgramFiles")
		pf86 := os.Getenv("ProgramFiles(x86)")
		local := os.Getenv("LocalAppData")
		candidates = []string{
			filepath.Join(pf, "Google", "Chrome", "Application", "chrome.exe"),
			filepath.Join(pf86, "Google", "Chrome", "Application", "chrome.exe"),
			filepath.Join(local, "Google", "Chrome", "Application", "chrome.exe"),
			filepath.Join(pf, "Microsoft", "Edge", "Application", "msedge.exe"),
			filepath.Join(pf86, "Microsoft", "Edge", "Application", "msedge.exe"),
			filepath.Join(pf, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
			filepath.Join(local, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
		}
	case "darwin":
		candidates = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}
	default:
		for _, bin := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge", "brave-browser"} {
			if p, err := exec.LookPath(bin); err == nil {
				return p, nil
			}
		}
	}

	for _, p := range candidates {
		if p != "" {
			if _, err := os.Stat(p); err == nil {
				return p, nil
			}
		}
	}
	return "", errors.New("no Chrome, Edge, Brave, or Chromium browser found; pass -browser <path> or set TEXTNOW_BROWSER")
}
