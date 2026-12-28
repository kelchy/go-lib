package client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/url"
	"syscall"
)

// diagnosticError retains only trusted causes, never the original error or its
// text: URL wrappers and even their inner errors can contain private URL parts.
func diagnosticError(err error) error {
	var wrapped *url.Error
	for errors.As(err, &wrapped) {
		err = wrapped.Err
	}
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	}
	var network net.Error
	if errors.As(err, &network) && network.Timeout() {
		return errors.New("http/client: request timed out")
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errors.New("http/client: " + errno.Error())
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return errors.New("http/client: DNS lookup failed")
	}
	var certificate *tls.CertificateVerificationError
	if errors.As(err, &certificate) {
		return errors.New("http/client: TLS certificate verification failed")
	}
	var record tls.RecordHeaderError
	if errors.As(err, &record) {
		return errors.New("http/client: invalid TLS record")
	}
	var escape url.EscapeError
	if errors.As(err, &escape) {
		return errors.New("http/client: invalid URL escape")
	}
	var host url.InvalidHostError
	if errors.As(err, &host) {
		return errors.New("http/client: invalid URL host")
	}
	switch {
	case errors.Is(err, io.EOF):
		return io.EOF
	case errors.Is(err, io.ErrUnexpectedEOF):
		return io.ErrUnexpectedEOF
	default:
		return errors.New("http/client: request failed")
	}
}
