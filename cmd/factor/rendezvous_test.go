package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRendezvousServesThePage(t *testing.T) {
	site := t.TempDir()
	if err := os.WriteFile(filepath.Join(site, "index.html"), []byte("the page"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := ln.Addr().String()
	_ = ln.Close()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- runRendezvous(ctx, []string{"--listen", at, "--data", filepath.Join(t.TempDir(), "store"), "--init",
			"--stun", "127.0.0.1:0", "--page-dir", site, "--page", "https://go.example.com/x"})
	}()
	get := func(path string) string {
		for range 200 {
			if resp, err := http.Get("http://" + at + path); err == nil {
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				return fmt.Sprint(resp.StatusCode, " ", string(body))
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("it never answered")
		return ""
	}
	if got := get("/"); got != "200 the page" {
		t.Errorf("the page: %s", got)
	}
	if got := get("/healthz"); !strings.Contains(got, `"ok":true`) {
		t.Errorf("health: %s", got)
	}
	if got := get("/v1/agent"); strings.HasPrefix(got, "404") {
		t.Errorf("the agents' socket: %s", got)
	}
	stop()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestRendezvousFlags(t *testing.T) {
	store := filepath.Join(t.TempDir(), "store")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--page", "go.example.com"}, "give the page's address"},
		{[]string{"--page-dir", t.TempDir()}, "holds no page"},
		{[]string{"--stun", "nowhere"}, "--stun"},
	} {
		err := runRendezvous(t.Context(), append([]string{"--listen", "127.0.0.1:0", "--data", store, "--init"}, c.args...))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v", c.args, err)
		}
	}
	if err := runRendezvous(t.Context(), []string{"-h"}); err != nil {
		t.Errorf("-h: %v", err)
	}
}
