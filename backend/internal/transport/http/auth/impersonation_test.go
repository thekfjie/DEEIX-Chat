package auth

import (
	"net/url"
	"testing"
)

func TestImpersonationTokenIsInFragment(t *testing.T) {
	path := buildImpersonationFrontendPath("secret-token", "/chat?x=1")
	u, err := url.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if u.RawQuery != "" || u.Path != "/auth/impersonate" {
		t.Fatalf("token must not enter server access logs: %s", path)
	}
	values, err := url.ParseQuery(u.Fragment)
	if err != nil || values.Get("token") != "secret-token" || values.Get("next") != "/chat?x=1" {
		t.Fatalf("fragment=%v err=%v", values, err)
	}
}
