package webhook

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSSRFValidatorBlocksUnsafeDestinations(t *testing.T) {
	v := NewValidator(SSRFConfig{
		AllowInsecureHTTP: false,
		AllowPrivateIPs:   false,
		LookupIP: func(_ context.Context, host string) ([]net.IPAddr, error) {
			switch host {
			case "public.example.com":
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			case "rebind.example.com":
				return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
			case "private-v6.example.com":
				return []net.IPAddr{{IP: net.ParseIP("fd00::1")}}, nil
			default:
				return nil, net.UnknownNetworkError("unknown host")
			}
		},
	})

	ctx := context.Background()
	if err := v.ValidateCallbackURL(ctx, "https://public.example.com/webhooks/payment", nil); err != nil {
		t.Fatalf("expected public HTTPS callback URL to succeed, got %v", err)
	}

	blocked := []string{
		"http://public.example.com/webhooks",           // HTTP disallowed in prod
		"https://localhost/webhooks",                   // localhost
		"https://api.internal/webhooks",                // internal domain
		"https://127.0.0.1/webhooks",                   // loopback IPv4
		"https://0.1.2.3/webhooks",                     // 0.0.0.0/8 "this network"
		"https://192.88.99.1/webhooks",                 // 6to4 relay
		"https://[::1]/webhooks",                       // loopback IPv6
		"https://[::1%25lo0]/webhooks",                 // IPv6 zone ID
		"https://10.0.0.5/webhooks",                    // RFC1918
		"https://172.16.10.1/webhooks",                 // RFC1918
		"https://192.168.1.1/webhooks",                 // RFC1918
		"https://169.254.169.254/latest/meta-data",     // Cloud metadata / link-local
		"https://[::ffff:127.0.0.1]/webhooks",          // IPv4-mapped IPv6 loopback
		"https://[::ffff:169.254.169.254]/webhooks",    // IPv4-mapped IPv6 metadata
		"https://rebind.example.com/webhooks",          // DNS resolves to metadata IP
		"https://private-v6.example.com/webhooks",      // DNS resolves to IPv6 ULA
		"https://user:pass@public.example.com/webhook", // Embedded userinfo
		"https://public.example.com/webhooks#frag",     // URL fragment
	}
	for _, u := range blocked {
		if err := v.ValidateCallbackURL(ctx, u, nil); err == nil {
			t.Errorf("ValidateCallbackURL(%q) succeeded, expected SSRF block", u)
		}
	}

	// Host allowlist enforcement
	if err := v.ValidateCallbackURL(ctx, "https://public.example.com/webhooks", []string{"hooks.other.com"}); err == nil {
		t.Fatal("expected error when host is outside client allowlist")
	}
}

func TestSSRFClientBlocksDNSRebindingAtDialTime(t *testing.T) {
	var lookups atomic.Int32
	v := NewValidator(SSRFConfig{
		AllowInsecureHTTP: false,
		AllowPrivateIPs:   false,
		LookupIP: func(_ context.Context, host string) ([]net.IPAddr, error) {
			if lookups.Add(1) == 1 {
				// First resolution during ValidateCallbackURL returns a public IP.
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			}
			// Second resolution at DialContext time rebinds to internal metadata IP.
			return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
		},
	})

	if err := v.ValidateCallbackURL(context.Background(), "https://rebinding-host.example/cb", nil); err != nil {
		t.Fatalf("initial validation should pass: %v", err)
	}

	client := v.NewHTTPClient(2 * time.Second)
	_, err := client.Post("https://rebinding-host.example/cb", "application/json", nil)
	if !errors.Is(err, ErrUnsafeCallbackURL) {
		t.Fatalf("expected ErrUnsafeCallbackURL blocking DNS rebinding at dial, got %v", err)
	}
}

func TestSSRFClientDisablesRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	v := NewValidator(SSRFConfig{
		AllowInsecureHTTP: true,
		AllowPrivateIPs:   true,
	})
	client := v.NewHTTPClient(2 * time.Second)

	resp, err := client.Post(redirector.URL, "application/json", nil)
	if err != nil {
		t.Fatalf("Post() error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("StatusCode = %d, want 302 (redirects must not be followed)", resp.StatusCode)
	}
}
