package click

import (
	"testing"
	"time"
)

func BenchmarkNewClick(b *testing.B) {
	at := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)
	salt := []byte("benchmark-visitor-salt-32-bytes!")

	cases := []struct {
		name string
		in   Input
	}{
		{
			name: "ChromeDesktop",
			in: Input{
				LinkID:    42,
				At:        at,
				Referer:   "https://www.google.com/search?q=ori+shortlink",
				UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
				ClientIP:  "203.0.113.42",
				Country:   "US",
				Trigger:   TriggerClick,
				Salt:      salt,
			},
		},
		{
			name: "SafariIOS",
			in: Input{
				LinkID:    42,
				At:        at,
				Referer:   "https://news.ycombinator.com/item?id=12345",
				UserAgent: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1",
				ClientIP:  "2001:db8::42",
				Country:   "cn",
				Trigger:   TriggerQR,
				Salt:      salt,
			},
		},
		{
			name: "WeChatInApp",
			in: Input{
				LinkID:    42,
				At:        at,
				Referer:   "",
				UserAgent: "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Mobile Safari/537.36 MicroMessenger/8.0.50",
				ClientIP:  "198.51.100.7",
				Country:   "CN",
				Trigger:   TriggerClick,
				Salt:      salt,
			},
		},
		{
			name: "Bot",
			in: Input{
				LinkID:    42,
				At:        at,
				Referer:   "",
				UserAgent: "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
				ClientIP:  "66.249.66.1",
				Country:   "US",
				Trigger:   TriggerClick,
				Salt:      salt,
			},
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				c := NewClick(tc.in)
				if c.LinkID != 42 {
					b.Fatal("unexpected link id")
				}
			}
		})
	}
}

func BenchmarkVisitorHash(b *testing.B) {
	at := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)
	salt := []byte("benchmark-visitor-salt-32-bytes!")
	ua := UserAgentSummary{Device: DeviceDesktop, OS: OSWindows, Browser: BrowserChrome}
	b.ReportAllocs()
	for b.Loop() {
		h := visitorHash(salt, at, "203.0.113.42", ua)
		if len(h) != VisitorHashBytes {
			b.Fatal("bad hash length")
		}
	}
}
