package textnow

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGuessContactType(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"+15551234567", 2},
		{"(555) 123-4567", 2},
		{"80607", 2},
		{"exampleuser", 1},
		{"user_123", 1},
	}
	for _, tc := range cases {
		if got := GuessContactType(tc.in); got != tc.want {
			t.Errorf("GuessContactType(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestParseCookieHeader(t *testing.T) {
	jar := ParseCookieHeader("connect.sid=abc=123; XSRF-TOKEN=tok%2Fval; _csrf=xyz")
	if jar["connect.sid"] != "abc=123" {
		t.Fatalf("connect.sid = %q", jar["connect.sid"])
	}
	if jar["XSRF-TOKEN"] != "tok%2Fval" {
		t.Fatalf("XSRF-TOKEN = %q", jar["XSRF-TOKEN"])
	}
	if jar["_csrf"] != "xyz" {
		t.Fatalf("_csrf = %q", jar["_csrf"])
	}
}

func TestClientSendAndReceive(t *testing.T) {
	var capturedXSRF string
	var capturedBody string

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedXSRF = r.Header.Get("X-XSRF-TOKEN")
			var respBody string
			status := http.StatusOK
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/init":
				respBody = `{"username":"exampleuser"}`
			case r.Method == http.MethodPost && r.URL.Path == "/api/users/exampleuser/messages":
				b, _ := io.ReadAll(r.Body)
				capturedBody = string(b)
				respBody = `{"id":12345678999}`
			case r.Method == http.MethodGet && r.URL.Path == "/api/users/exampleuser/messages":
				respBody = `{"messages":[{"id":100},{"id":250}],"status":{"latest_message_id":300}}`
			default:
				status = http.StatusNotFound
				respBody = `not found`
			}
			return &http.Response{
				StatusCode: status,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(respBody)),
			}, nil
		}),
	}

	client, err := NewClient(Options{
		Cookie:     "connect.sid=test; XSRF-TOKEN=abc%2B123; _csrf=def",
		BaseURL:    "https://www.textnow.com/api",
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	raw, err := client.SendText(ctx, SendTextRequest{
		To:       "+15551234567",
		Message:  "hello from go",
		FromName: "Tester",
	})
	if err != nil {
		t.Fatalf("SendText: %v", err)
	}
	if capturedXSRF != "abc+123" {
		t.Errorf("X-XSRF-TOKEN = %q, want %q", capturedXSRF, "abc+123")
	}
	if !strings.HasPrefix(capturedBody, "json=") {
		t.Fatalf("expected form-encoded json=..., got %q", capturedBody)
	}
	decodedJSON, err := url.QueryUnescape(strings.TrimPrefix(capturedBody, "json="))
	if err != nil {
		t.Fatalf("QueryUnescape: %v", err)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(decodedJSON), &sent); err != nil {
		t.Fatalf("Unmarshal sent payload: %v", err)
	}
	if sent["contact_value"] != "+15551234567" || sent["message"] != "hello from go" {
		t.Errorf("unexpected sent payload: %v", sent)
	}
	if string(raw) != `{"id":12345678999}` {
		t.Errorf("SendText raw = %s", raw)
	}

	recv, err := client.Receive(ctx, 50)
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if len(recv.Messages) != 2 || recv.NextCursor != 300 {
		t.Errorf("Receive = %+v", recv)
	}
}
