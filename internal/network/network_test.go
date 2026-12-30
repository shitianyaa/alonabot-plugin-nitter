package network

import (
	"errors"
	"strings"
	"testing"
)

func TestSanitizerRedactsInstancesAndCredentials(t *testing.T) {
	s := NewSanitizer(
		[]string{"https://secret.nitter.lan:8443/my-token", "http://nitter:8080"},
		"http://user:pass@127.0.0.1:7890",
	)
	if got := s.InstanceLabel("https://secret.nitter.lan:8443/my-token"); got != "instance#1" {
		t.Fatalf("unexpected label: %q", got)
	}
	msg := s.Error(errors.New("GET https://secret.nitter.lan:8443/my-token/nasa/rss via http://user:pass@127.0.0.1:7890 failed"))
	for _, secret := range []string{"secret.nitter.lan", "my-token", "user:pass", "127.0.0.1:7890"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("secret %q leaked in %q", secret, msg)
		}
	}
}

func TestValidateHTTPURL(t *testing.T) {
	if _, err := ValidateHTTPURL("http://127.0.0.1:8080/key", false); err == nil {
		t.Fatalf("expected private URL to be rejected when allowPrivate=false")
	}
	if _, err := ValidateHTTPURL("http://127.0.0.1:8080/key", true); err != nil {
		t.Fatalf("expected private URL allowed for trusted instance: %v", err)
	}
}
