package auth

import "testing"

func TestBuildAuthCookieHeader(t *testing.T) {
	cookies := []cdpCookie{
		{Name: "connect.sid", Value: "s%3Aabc", Domain: "www.textnow.com"},
		{Name: "XSRF-TOKEN", Value: "tok123", Domain: "www.textnow.com"},
		{Name: "_csrf", Value: "csrf456", Domain: ".textnow.com"},
		{Name: "_ga", Value: "ignoreme", Domain: ".textnow.com"},
		{Name: "connect.sid", Value: "other", Domain: "example.com"},
	}

	got := buildAuthCookieHeader(cookies)
	want := "connect.sid=s%3Aabc; XSRF-TOKEN=tok123; _csrf=csrf456"
	if got != want {
		t.Fatalf("buildAuthCookieHeader = %q, want %q", got, want)
	}

	// Missing connect.sid -> empty
	if empty := buildAuthCookieHeader([]cdpCookie{{Name: "XSRF-TOKEN", Value: "x", Domain: "www.textnow.com"}}); empty != "" {
		t.Fatalf("expected empty when connect.sid missing, got %q", empty)
	}
}
