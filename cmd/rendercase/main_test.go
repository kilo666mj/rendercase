package main

import (
	"net/http"
	"testing"
)

func TestHTTPServerHasNoWriteTimeout(t *testing.T) {
	srv := newHTTPServer("127.0.0.1:0", http.NotFoundHandler())
	if srv.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %s; live doc event streams need it unset", srv.WriteTimeout)
	}
	if srv.ReadHeaderTimeout == 0 || srv.IdleTimeout == 0 {
		t.Fatal("header and idle timeouts must stay set")
	}
}
