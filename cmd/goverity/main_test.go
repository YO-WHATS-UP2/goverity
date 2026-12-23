package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunUsage(t *testing.T) {
	tests := []struct {
		args []string
		code int
	}{
		{nil, 2},
		{[]string{"bogus"}, 2},
		{[]string{"info"}, 2},
		{[]string{"info", "no-version"}, 2},
		{[]string{"help"}, 0},
	}
	for _, tt := range tests {
		var out, errb bytes.Buffer
		if got := run(context.Background(), tt.args, &out, &errb); got != tt.code {
			t.Errorf("run(%q) = %d, want %d (stderr: %s)", tt.args, got, tt.code, errb.String())
		}
	}
}

func TestRunInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/example.com/m/@v/v1.0.0.info" {
			io.WriteString(w, `{"Version":"v1.0.0","Origin":{"VCS":"git","Hash":"deadbeef"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"info", "-proxy", srv.URL, "example.com/m@v1.0.0"}, &out, &errb)
	if code != 0 {
		t.Fatalf("code %d, stderr %s", code, errb.String())
	}
	if !strings.Contains(out.String(), `"Hash": "deadbeef"`) {
		t.Errorf("output: %s", out.String())
	}

	out.Reset()
	errb.Reset()
	if code := run(context.Background(), []string{"info", "-proxy", srv.URL, "example.com/m@v9.0.0"}, &out, &errb); code != 1 {
		t.Errorf("missing version: code %d, want 1", code)
	}
}

func TestFirstProxy(t *testing.T) {
	tests := map[string]string{
		"":                                   "",
		"direct":                             "",
		"https://proxy.golang.org,direct":    "https://proxy.golang.org",
		"off|https://a.example|https://b.ex": "https://a.example",
	}
	for in, want := range tests {
		if got := firstProxy(in); got != want {
			t.Errorf("firstProxy(%q) = %q, want %q", in, got, want)
		}
	}
}
