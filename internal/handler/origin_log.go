package handler

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"syscall"

	"github.com/highemerly/media-delivery/internal/converter"
	"github.com/highemerly/media-delivery/internal/fetcher"
	"github.com/highemerly/media-delivery/internal/variant"
)

const cachedDNS = "cached_dns_not_found"

// A net/http error can contain the original URL, a redirect target and
// arbitrary response text. Only emit categories derived from error types.
func networkReason(err error) string {
	switch {
	case errors.Is(err, fetcher.ErrCachedDNSNotFound):
		return cachedDNS
	case isTimeoutError(err):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "unreachable"
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return "eof"
	}
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		if dns.IsNotFound {
			return "dns_not_found"
		}
		return "dns"
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return "tls_hostname"
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return "tls_certificate"
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return "tls_record"
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return "network"
	}
	return "other"
}

func logConversionFailure(err error, v variant.Variant, size int) {
	reason := "conversion"
	var input slog.Attr
	switch {
	case errors.Is(err, converter.ErrUnsupportedInput):
		reason = "unsupported_input"
		if unsupported, ok := errors.AsType[*converter.UnsupportedInputError](err); ok {
			input = slog.String("input_type", unsupported.InputType())
		}
	case errors.Is(err, converter.ErrTooManyPixels):
		reason = "pixel_limit"
	case errors.Is(err, context.DeadlineExceeded):
		reason = "timeout"
	case errors.Is(err, context.Canceled):
		reason = "canceled"
	}
	slog.Error("conversion failed", "variant", v, "reason", reason, "size", size, input)
}
