// Package console embeds the local web console page served by the proxy.
package console

import _ "embed"

// page is the self-contained console bundle. It is embedded so a single binary
// always serves the console without a separate asset download.
//
//go:embed console.html
var page []byte

// Page returns the embedded console HTML.
func Page() []byte {
	return page
}
