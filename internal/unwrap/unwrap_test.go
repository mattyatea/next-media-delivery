package unwrap

import (
	"errors"
	"net/url"
	"testing"
)

func wrap(base, inner string, flags string) string {
	s := base + "?url=" + url.QueryEscape(inner)
	if flags != "" {
		s += "&" + flags
	}
	return s
}

func TestUnwrap(t *testing.T) {
	w := New([]string{"proxy.example"}, []string{"fd-sns.com", "Tenant.Example."}, 3)
	orig := "https://img.remote.example/a.jpg?x=1"

	tests := []struct {
		name      string
		outerURL  string
		outerFlag string
		wantURL   string
		wantFlags map[string]bool
		wantDepth int
	}{
		{
			name:      "not a proxy URL",
			outerURL:  orig,
			outerFlag: "avatar=1",
			wantURL:   orig,
			wantFlags: map[string]bool{"avatar": true},
		},
		{
			name:      "tenant /proxy/ (subdomain of fd-sns.com) wrapped for static",
			outerURL:  wrap("https://pokeski.fd-sns.com/proxy/avatar.webp", orig, "avatar=1"),
			outerFlag: "static=1",
			wantURL:   orig,
			wantFlags: map[string]bool{"avatar": true, "static": true},
			wantDepth: 1,
		},
		{
			name:      "custom-domain tenant, case and trailing dot ignored",
			outerURL:  wrap("https://TENANT.example./proxy/emoji.webp", orig, "emoji=1"),
			wantURL:   orig,
			wantFlags: map[string]bool{"emoji": true},
			wantDepth: 1,
		},
		{
			name:      "the shared proxy itself, any path",
			outerURL:  wrap("https://proxy.example/", orig, "preview=1"),
			outerFlag: "static=1",
			wantURL:   orig,
			wantFlags: map[string]bool{"preview": true, "static": true},
			wantDepth: 1,
		},
		{
			name:      "two levels",
			outerURL:  wrap("https://proxy.example/static.webp", wrap("https://pokeski.fd-sns.com/proxy/avatar.webp", orig, "avatar=1"), "static=1"),
			wantURL:   orig,
			wantFlags: map[string]bool{"avatar": true, "static": true},
			wantDepth: 2,
		},
		{
			name:      "tenant URL outside /proxy/ is fetched as is",
			outerURL:  "https://pokeski.fd-sns.com/files/abc",
			outerFlag: "static=1",
			wantURL:   "https://pokeski.fd-sns.com/files/abc",
			wantFlags: map[string]bool{"static": true},
		},
		{
			name:     "another Misskey's /proxy/ is fetched as is",
			outerURL: wrap("https://misskey.io/proxy/avatar.webp", orig, "avatar=1"),
			wantURL:  wrap("https://misskey.io/proxy/avatar.webp", orig, "avatar=1"),
		},
		{
			name:     "a look-alike host is not ours",
			outerURL: wrap("https://evilfd-sns.com/proxy/a.webp", orig, ""),
			wantURL:  wrap("https://evilfd-sns.com/proxy/a.webp", orig, ""),
		},
		{
			name:     "proxy URL without url= is left alone",
			outerURL: "https://pokeski.fd-sns.com/proxy/avatar.webp?avatar=1",
			wantURL:  "https://pokeski.fd-sns.com/proxy/avatar.webp?avatar=1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := url.Values{"url": {tt.outerURL}, "fallback": {"1"}}
			if tt.outerFlag != "" {
				extra, _ := url.ParseQuery(tt.outerFlag)
				for k, v := range extra {
					q[k] = v
				}
			}
			out, depth, err := w.Unwrap(q)
			if err != nil {
				t.Fatal(err)
			}
			if got := out.Get("url"); got != tt.wantURL {
				t.Errorf("url = %q, want %q", got, tt.wantURL)
			}
			if depth != tt.wantDepth {
				t.Errorf("depth = %d, want %d", depth, tt.wantDepth)
			}
			for _, f := range variantFlags {
				_, has := out[f]
				if has != tt.wantFlags[f] {
					t.Errorf("flag %s present = %v, want %v (query %v)", f, has, tt.wantFlags[f], out)
				}
			}
			if out.Get("fallback") != "1" {
				t.Error("outer parameters must be kept")
			}
			if depth > 0 && q.Get("url") != tt.outerURL {
				t.Error("the input must not be modified")
			}
		})
	}
}

func TestUnwrapTooDeep(t *testing.T) {
	w := New([]string{"proxy.example"}, nil, 2)
	u := "https://img.remote.example/a.jpg"
	for i := 0; i < 3; i++ {
		u = wrap("https://proxy.example/", u, "")
	}
	_, _, err := w.Unwrap(url.Values{"url": {u}})
	if !errors.Is(err, ErrTooDeep) {
		t.Fatalf("err = %v, want ErrTooDeep", err)
	}

	// Exactly at the limit is fine.
	u = wrap("https://proxy.example/", wrap("https://proxy.example/", "https://img.remote.example/a.jpg", ""), "")
	out, depth, err := w.Unwrap(url.Values{"url": {u}})
	if err != nil || depth != 2 || out.Get("url") != "https://img.remote.example/a.jpg" {
		t.Fatalf("at the limit: url=%q depth=%d err=%v", out.Get("url"), depth, err)
	}
}

func TestNilUnwrapper(t *testing.T) {
	var w *Unwrapper
	q := url.Values{"url": {"https://proxy.example/?url=x"}}
	out, depth, err := w.Unwrap(q)
	if err != nil || depth != 0 || out.Get("url") != q.Get("url") {
		t.Fatalf("nil Unwrapper changed the query: %v %d %v", out, depth, err)
	}
}
