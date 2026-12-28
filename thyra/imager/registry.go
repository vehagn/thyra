package imager

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// PlainHTTP is an option for a registry without TLS. We check the certificate of every other
// one, except on this computer.
func PlainHTTP(o *crane.Options) {
	o.Name = append(o.Name, name.Insecure)
}

// registryOptions are the options to reach a registry with. Go-containerregistry falls back to
// plain HTTP for private addresses, and would then send the login in clear text.
func registryOptions(ctx context.Context, extra []crane.Option) []crane.Option {
	opts := append([]crane.Option{crane.WithContext(ctx)}, extra...)

	return append(opts, func(o *crane.Options) {
		if r, err := name.NewRegistry("registry.example.com", o.Name...); err == nil && r.Scheme() == "http" {
			return
		}

		t := o.Transport
		if t == nil {
			t = remote.DefaultTransport
		}

		crane.WithTransport(onlyTLS{t})(o)
	})
}

var errPlainHTTP = errors.New("it speaks plain HTTP")

// onlyTLS refuses plain HTTP to other computers.
type onlyTLS struct{ http.RoundTripper }

func (t onlyTLS) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" && !loopback(req.URL.Hostname()) {
		if req.Body != nil {
			req.Body.Close()
		}

		return nil, errPlainHTTP
	}

	return t.RoundTripper.RoundTrip(req)
}

func loopback(host string) bool {
	ip := net.ParseIP(host)

	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// explain says what to do about a registry that we can't reach securely.
func explain(ref string, err error) error {
	if err == nil {
		return nil
	}

	host, _, _ := strings.Cut(ref, "/")

	// For a private address, the error also has the plain HTTP that we refused to fall back to,
	// after the reason that matters.
	if u, ok := errors.AsType[*url.Error](err); ok && errors.Is(err, errPlainHTTP) && !errors.Is(u, errPlainHTTP) {
		err = u
	}

	switch text := err.Error(); {
	case strings.Contains(text, "server gave HTTP response to HTTPS client"):
		return fmt.Errorf("%s doesn't use TLS. If that's how it should be, add a RegistryMirrorConfig that says so (see \"A registry without TLS\" in docs/secure-boot.md): %w", host, err)
	case strings.Contains(text, "x509: "):
		return fmt.Errorf("we can't verify the certificate of %s. If it has a CA of its own, make this computer trust that first: %w", host, err)
	default:
		return err
	}
}
