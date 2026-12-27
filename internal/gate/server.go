package gate

import (
	"log"
	"net/http"
	"time"
)

// NewHTTPServer serves h on the tailnet address. Go's server would answer
// "OPTIONS *" itself, before any handler; here it reaches the gate, which
// refuses it like the rest.
func NewHTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:                      h,
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            10 * time.Second,
		IdleTimeout:                  2 * time.Minute,
		MaxHeaderBytes:               64 << 10,
		// The server's own messages (TLS probes, bad requests) can quote
		// the request; keep them out of the log.
		ErrorLog: log.New(Discard{}, "", 0),
	}
}
