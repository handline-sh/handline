package files

import (
	"log"
	"net/http"
	"time"
)

// NewHTTPServer bounds how long a client may take and how much header it
// may send. Raw files are at most 20 MB; the write timeout leaves room for
// that over a slow mobile link.
func NewHTTPServer(h http.Handler, logger *log.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          logger,
	}
}
