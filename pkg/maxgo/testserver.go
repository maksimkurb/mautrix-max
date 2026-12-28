//go:build maxtest

package maxgo

import (
	"crypto/tls"
	"net/http"
	"os"
)

// Builds with the maxtest tag talk to a fake server on this machine. Never use the tag for a real bridge.
func init() {
	wsURL = os.Getenv("MAXTEST_WS_URL")
	httpClient = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
}
