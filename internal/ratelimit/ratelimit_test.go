package ratelimit

import (
	"testing"
	"time"
)

func TestParseRules(t *testing.T) {
	rules, err := ParseRules(" misskey.io=60s, *.Example.COM.=2m ,plain.example=30,")
	if err != nil {
		t.Fatal(err)
	}
	want := []Rule{
		{"misskey.io", 60 * time.Second},
		{"*.example.com", 2 * time.Minute},
		{"plain.example", 30 * time.Second},
	}
	if len(rules) != len(want) {
		t.Fatalf("rules = %+v, want %+v", rules, want)
	}
	for i := range want {
		if rules[i] != want[i] {
			t.Errorf("rules[%d] = %+v, want %+v", i, rules[i], want[i])
		}
	}

	for _, bad := range []string{"misskey.io", "=60s", "*=60s", "a.*.b=60s", "x=0", "x=-5s", "x=soon"} {
		if _, err := ParseRules(bad); err == nil {
			t.Errorf("ParseRules(%q): want an error", bad)
		}
	}
	if rules, err := ParseRules(""); err != nil || len(rules) != 0 {
		t.Errorf("ParseRules(\"\") = %v, %v; want no rules", rules, err)
	}
}

func TestLookup(t *testing.T) {
	rules, err := ParseRules("misskey.io=60s,*.misskeyusercontent.com=45s,media.misskeyusercontent.com=30s,example.net=10m,*.example.net=5m")
	if err != nil {
		t.Fatal(err)
	}
	p := Policy{Default: 2 * time.Minute, Rules: rules}
	tests := []struct {
		hosts []string
		want  time.Duration
	}{
		{[]string{"misskey.io"}, 60 * time.Second},
		{[]string{"MISSKEY.IO."}, 60 * time.Second},
		{[]string{"cdn.misskey.io"}, 60 * time.Second},        // plain pattern covers subdomains
		{[]string{"notmisskey.io"}, 2 * time.Minute},          // not a subdomain
		{[]string{"misskeyusercontent.com"}, 2 * time.Minute}, // "*." does not match the bare domain
		{[]string{"s3.misskeyusercontent.com"}, 45 * time.Second},
		{[]string{"media.misskeyusercontent.com"}, 30 * time.Second}, // longer pattern wins
		{[]string{"example.net"}, 10 * time.Minute},                  // exact beats the wildcard
		{[]string{"a.example.net"}, 10 * time.Minute},                // same suffix: first rule kept
		{[]string{"other.example"}, 2 * time.Minute},
		{[]string{"", "misskey.io"}, 60 * time.Second}, // falls through to the next host
		{[]string{"redirected.example", "misskey.io"}, 60 * time.Second},
		{[]string{"media.misskeyusercontent.com", "misskey.io"}, 30 * time.Second}, // first host with a rule
	}
	for _, tt := range tests {
		if got := p.Lookup(tt.hosts...); got != tt.want {
			t.Errorf("Lookup(%q) = %s, want %s", tt.hosts, got, tt.want)
		}
	}
}

func TestTTL(t *testing.T) {
	rules, _ := ParseRules("misskey.io=60s")
	p := Policy{Default: 2 * time.Minute, Rules: rules}
	tests := []struct {
		name  string
		ra    time.Duration
		hasRA bool
		host  string
		want  time.Duration
	}{
		{"no Retry-After, rule", 0, false, "misskey.io", 60 * time.Second},
		{"no Retry-After, default", 0, false, "other.example", 2 * time.Minute},
		{"shorter Retry-After is honoured", 20 * time.Second, true, "misskey.io", 20 * time.Second},
		{"longer Retry-After is capped by the rule", time.Hour, true, "misskey.io", 60 * time.Second},
		{"longer Retry-After is capped by the default", time.Hour, true, "other.example", 2 * time.Minute},
		{"Retry-After 0 is raised to the minimum", 0, true, "misskey.io", MinRetry},
	}
	for _, tt := range tests {
		if got := p.TTL(tt.ra, tt.hasRA, tt.host); got != tt.want {
			t.Errorf("%s: TTL = %s, want %s", tt.name, got, tt.want)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"30", 30 * time.Second, true},
		{" 0 ", 0, true},
		{"-1", 0, false},
		{"", 0, false},
		{"soon", 0, false},
		{"Mon, 07 Dec 2026 12:01:30 GMT", 90 * time.Second, true},
		{"Mon, 07 Dec 2026 11:00:00 GMT", 0, true}, // in the past
		{"99999999999999999999", 0, false},         // does not fit int64
		{"9999999999", 365 * 24 * time.Hour, true}, // capped
	}
	for _, tt := range tests {
		got, ok := ParseRetryAfter(tt.in, now)
		if got != tt.want || ok != tt.ok {
			t.Errorf("ParseRetryAfter(%q) = %s, %v; want %s, %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

func TestMaxAge(t *testing.T) {
	tests := map[time.Duration]string{
		60 * time.Second:        "max-age=60",
		59*time.Second + 1:      "max-age=60", // rounded up
		0:                       "max-age=1",
		1500 * time.Millisecond: "max-age=2",
	}
	for d, want := range tests {
		if got := MaxAge(d); got != want {
			t.Errorf("MaxAge(%s) = %q, want %q", d, got, want)
		}
	}
}
