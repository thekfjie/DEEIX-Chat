// Run from backend: go run ../scripts/probe-http-protocol.go https://relay.example/v1/models
// This sends an unauthenticated GET, follows no redirects, and prints no response body.
package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: probe-http-protocol URL")
		os.Exit(2)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	transport.ForceAttemptHTTP2 = true
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer response.Body.Close()
	alpn := ""
	if response.TLS != nil {
		alpn = response.TLS.NegotiatedProtocol
	}
	fmt.Printf("GODEBUG=%q status=%d protocol=%s ALPN=%q\n", os.Getenv("GODEBUG"), response.StatusCode, response.Proto, alpn)
}
