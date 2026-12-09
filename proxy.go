package main

import "net/http"

// proxied is one of the three reads that go to the real upstream (see
// upstream.go): it needs an Authorization header like every other route,
// though with the fake's own credentials the header isn't what's sent.
func (srv *fakeServer) proxied(route string) http.HandlerFunc {
	return requireAuth(srv.up.handler(route))
}
