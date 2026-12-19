package textnow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultBaseURL   = "https://www.textnow.com/api"
	DefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	DefaultOrigin    = "https://www.textnow.com"
	DefaultReferer   = "https://www.textnow.com/messaging"
)

var phoneLikeRe = regexp.MustCompile(`^\+?[\d\-().\s]+$`)

// GuessContactType returns 2 for phone numbers/shortcodes and 1 for TextNow usernames.
func GuessContactType(to string) int {
	if phoneLikeRe.MatchString(strings.TrimSpace(to)) {
		return 2
	}
	return 1
}

// ParseCookieHeader splits a Cookie header string into a name->value map.
func ParseCookieHeader(raw string) map[string]string {
	jar := make(map[string]string)
	for _, part := range strings.Split(raw, ";") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		name := strings.TrimSpace(k)
		if name != "" {
			jar[name] = strings.TrimSpace(v)
		}
	}
	return jar
}

// Options configures a standalone TextNow Client.
type Options struct {
	Cookie     string
	Username   string
	XSRFToken  string
	UserAgent  string
	BaseURL    string
	HTTPClient *http.Client
}

// Client is a thread-safe, dependency-free TextNow web-messenger SMS API client.
type Client struct {
	baseURL   string
	userAgent string
	http      *http.Client

	mu        sync.RWMutex
	cookies   map[string]string
	username  string
	xsrfToken string
}

// NewClient creates a new standalone TextNow API client backed by a session cookie.
func NewClient(opts Options) (*Client, error) {
	if strings.TrimSpace(opts.Cookie) == "" {
		return nil, errors.New("textnow: cookie is required")
	}
	baseURL := strings.TrimRight(opts.BaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	ua := opts.UserAgent
	if ua == "" {
		ua = DefaultUserAgent
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}

	return &Client{
		baseURL:   baseURL,
		userAgent: ua,
		http:      hc,
		cookies:   ParseCookieHeader(opts.Cookie),
		username:  strings.TrimSpace(opts.Username),
		xsrfToken: strings.TrimSpace(opts.XSRFToken),
	}, nil
}

// APIError represents a non-2xx response from the TextNow API.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	snippet := e.Body
	if len(snippet) > 300 {
		snippet = snippet[:300]
	}
	return fmt.Sprintf("TextNow API %s %s failed: HTTP %d %s", e.Method, e.Path, e.StatusCode, snippet)
}

func (c *Client) cookieHeaderAndXSRF() (string, string) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	parts := make([]string, 0, len(c.cookies))
	for k, v := range c.cookies {
		parts = append(parts, k+"="+v)
	}
	xsrf := c.xsrfToken
	if xsrf == "" {
		if raw, ok := c.cookies["XSRF-TOKEN"]; ok && raw != "" {
			if decoded, err := url.QueryUnescape(raw); err == nil {
				xsrf = decoded
			} else {
				xsrf = raw
			}
		}
	}
	return strings.Join(parts, "; "), xsrf
}

func (c *Client) applySetCookies(setCookies []*http.Cookie) {
	if len(setCookies) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sc := range setCookies {
		if sc.Name != "" {
			if _, exists := c.cookies[sc.Name]; exists {
				c.cookies[sc.Name] = sc.Value
			}
		}
	}
}

func (c *Client) doRequest(ctx context.Context, method, path string, query url.Values, formBody string) ([]byte, error) {
	fullURL := c.baseURL + path
	if len(query) > 0 {
		sep := "?"
		if strings.Contains(fullURL, "?") {
			sep = "&"
		}
		fullURL += sep + query.Encode()
	}

	var bodyReader io.Reader
	if formBody != "" {
		bodyReader = strings.NewReader(formBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return nil, err
	}

	cookieHeader, xsrf := c.cookieHeaderAndXSRF()
	req.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Origin", DefaultOrigin)
	req.Header.Set("Referer", DefaultReferer)
	req.Header.Set("Cookie", cookieHeader)
	if xsrf != "" {
		req.Header.Set("X-XSRF-TOKEN", xsrf)
	}
	if formBody != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	c.applySetCookies(resp.Cookies())

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
			Body:       string(bodyBytes),
		}
	}
	return bodyBytes, nil
}

// ResolveUsername returns the cached username or fetches it via GET /api/init.
func (c *Client) ResolveUsername(ctx context.Context) (string, error) {
	c.mu.RLock()
	cached := c.username
	c.mu.RUnlock()
	if cached != "" {
		return cached, nil
	}

	raw, err := c.doRequest(ctx, http.MethodGet, "/init", nil, "")
	if err != nil {
		return "", err
	}
	var initResp struct {
		Username string `json:"username"`
	}
	if err := json.Unmarshal(raw, &initResp); err != nil {
		return "", fmt.Errorf("textnow: parse /init response: %w", err)
	}
	if initResp.Username == "" {
		snippet := string(raw)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return "", fmt.Errorf("textnow: not authenticated (/init returned no username): %s", snippet)
	}

	c.mu.Lock()
	c.username = initResp.Username
	c.mu.Unlock()
	return initResp.Username, nil
}

// GetSession calls GET /api/users/{username}/session.
func (c *Client) GetSession(ctx context.Context) (json.RawMessage, error) {
	user, err := c.ResolveUsername(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := c.doRequest(ctx, http.MethodGet, "/users/"+url.PathEscape(user)+"/session", nil, "")
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// ContactsOptions controls GET /api/v3/contacts.
type ContactsOptions struct {
	PageSize      int
	GlobalIDStart string
}

// GetContacts calls GET /api/v3/contacts.
func (c *Client) GetContacts(ctx context.Context, opts ContactsOptions) (json.RawMessage, error) {
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}
	q := url.Values{}
	q.Set("page_size", strconv.Itoa(pageSize))
	if opts.GlobalIDStart != "" {
		q.Set("global_id_start", opts.GlobalIDStart)
	}
	raw, err := c.doRequest(ctx, http.MethodGet, "/v3/contacts", q, "")
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// GetGroups calls GET /api/users/{username}/groups.
func (c *Client) GetGroups(ctx context.Context) (json.RawMessage, error) {
	user, err := c.ResolveUsername(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := c.doRequest(ctx, http.MethodGet, "/users/"+url.PathEscape(user)+"/groups", nil, "")
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// HistoryOptions controls GET /api/users/{username}/messages (direction=past).
type HistoryOptions struct {
	Contact         string
	StartMessageID  int64
	PageSize        int
	IncludeArchived *bool
}

// GetHistory fetches message history for a single conversation.
func (c *Client) GetHistory(ctx context.Context, opts HistoryOptions) (json.RawMessage, error) {
	if strings.TrimSpace(opts.Contact) == "" {
		return nil, errors.New("textnow: contact is required")
	}
	user, err := c.ResolveUsername(ctx)
	if err != nil {
		return nil, err
	}
	startID := opts.StartMessageID
	if startID <= 0 {
		startID = 99999999999999
	}
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = 30
	}
	includeArchived := true
	if opts.IncludeArchived != nil {
		includeArchived = *opts.IncludeArchived
	}

	q := url.Values{}
	q.Set("contact_value", opts.Contact)
	q.Set("start_message_id", strconv.FormatInt(startID, 10))
	q.Set("direction", "past")
	q.Set("page_size", strconv.Itoa(pageSize))
	if includeArchived {
		q.Set("get_archived", "1")
	}

	raw, err := c.doRequest(ctx, http.MethodGet, "/users/"+url.PathEscape(user)+"/messages", q, "")
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// PollOptions controls GET /api/users/{username}/messages (direction=future).
type PollOptions struct {
	SinceMessageID int64
	PageSize       int
}

// PollNewMessages fetches raw future messages newer than SinceMessageID.
func (c *Client) PollNewMessages(ctx context.Context, opts PollOptions) (json.RawMessage, error) {
	user, err := c.ResolveUsername(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("start_message_id", strconv.FormatInt(opts.SinceMessageID, 10))
	q.Set("direction", "future")
	q.Set("page_size", strconv.Itoa(opts.PageSize))

	raw, err := c.doRequest(ctx, http.MethodGet, "/users/"+url.PathEscape(user)+"/messages", q, "")
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// ReceiveResult is the normalized response from Receive.
type ReceiveResult struct {
	Messages   []json.RawMessage `json:"messages"`
	NextCursor int64             `json:"nextCursor"`
	Status     json.RawMessage   `json:"status,omitempty"`
}

// Receive polls new messages and computes the updated nextCursor.
func (c *Client) Receive(ctx context.Context, sinceMessageID int64) (*ReceiveResult, error) {
	raw, err := c.PollNewMessages(ctx, PollOptions{SinceMessageID: sinceMessageID, PageSize: 0})
	if err != nil {
		return nil, err
	}

	var envelope struct {
		Messages []json.RawMessage `json:"messages"`
		Status   json.RawMessage   `json:"status"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("textnow: parse inbox response: %w", err)
	}

	nextCursor := sinceMessageID
	for _, msgRaw := range envelope.Messages {
		var m struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal(msgRaw, &m); err == nil && m.ID > nextCursor {
			nextCursor = m.ID
		}
	}
	if len(envelope.Status) > 0 {
		var st struct {
			LatestMessageID int64 `json:"latest_message_id"`
		}
		if err := json.Unmarshal(envelope.Status, &st); err == nil && st.LatestMessageID > nextCursor {
			nextCursor = st.LatestMessageID
		}
	}

	msgs := envelope.Messages
	if msgs == nil {
		msgs = []json.RawMessage{}
	}
	return &ReceiveResult{
		Messages:   msgs,
		NextCursor: nextCursor,
		Status:     envelope.Status,
	}, nil
}

// SendTextRequest holds parameters for sending an outbound SMS.
type SendTextRequest struct {
	To          string `json:"to"`
	Message     string `json:"message"`
	FromName    string `json:"fromName,omitempty"`
	ContactType *int   `json:"contactType,omitempty"`
}

// SendText sends an outbound SMS via POST /api/users/{username}/messages.
func (c *Client) SendText(ctx context.Context, req SendTextRequest) (json.RawMessage, error) {
	if strings.TrimSpace(req.To) == "" {
		return nil, errors.New("textnow: `to` is required")
	}
	if req.Message == "" {
		return nil, errors.New("textnow: `message` is required")
	}
	user, err := c.ResolveUsername(ctx)
	if err != nil {
		return nil, err
	}

	contactType := GuessContactType(req.To)
	if req.ContactType != nil {
		contactType = *req.ContactType
	}

	payload := map[string]any{
		"from_name":         req.FromName,
		"has_video":         false,
		"reactions":         []any{},
		"reactionData":      nil,
		"contact_value":     req.To,
		"contact_type":      contactType,
		"message":           req.Message,
		"read":              1,
		"message_direction": 2,
		"message_type":      1,
		"new":               true,
		"date":              time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	}
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	formBody := "json=" + url.QueryEscape(string(jsonBytes))
	raw, err := c.doRequest(ctx, http.MethodPost, "/users/"+url.PathEscape(user)+"/messages", nil, formBody)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// MarkRead marks a conversation as read up to latestMessageID.
func (c *Client) MarkRead(ctx context.Context, contact string, latestMessageID int64) (json.RawMessage, error) {
	if strings.TrimSpace(contact) == "" {
		return nil, errors.New("textnow: `contact` is required")
	}
	user, err := c.ResolveUsername(ctx)
	if err != nil {
		return nil, err
	}

	q := url.Values{}
	q.Set("latest_message_id", strconv.FormatInt(latestMessageID, 10))
	q.Set("http_method", "PATCH")

	formBody := "json=" + url.QueryEscape(`{"read":true}`)
	path := "/users/" + url.PathEscape(user) + "/conversations/" + url.PathEscape(contact)
	raw, err := c.doRequest(ctx, http.MethodPost, path, q, formBody)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}
