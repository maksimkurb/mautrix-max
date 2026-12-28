// mautrix-max is a Matrix-MAX puppeting bridge.
package main

import (
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"

	"github.com/maksimkurb/mautrix-max/pkg/connector"
)

// Set at build time with -ldflags.
var (
	Tag       = "unknown"
	Commit    = "unknown"
	BuildTime = "unknown"
)

func main() {
	m := mxmain.BridgeMain{
		Name:        "mautrix-max",
		Description: "A Matrix-MAX puppeting bridge.",
		URL:         "https://github.com/maksimkurb/mautrix-max",
		Version:     "2.0.0",
		Connector:   &connector.Connector{},
	}
	m.InitVersion(Tag, Commit, BuildTime)
	m.Run()
}
