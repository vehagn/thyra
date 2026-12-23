package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// client talks to the Thyra that runs on this machine: thyra bootstrap's own, or a thyra serve.
type client struct {
	base  string
	token string
	http  *http.Client
}

// clientTransport is the default transport, also trusting the CA in caFile when it is set:
// a Thyra whose certificate comes from a private CA, without touching the system's trust store.
func clientTransport(caFile string) (*http.Transport, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caFile == "" {
		return transport, nil
	}

	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("THYRA_CA_CERT: %w", err)
	}

	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}

	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("there's no PEM certificate in %s (THYRA_CA_CERT)", caFile)
	}

	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}

	return transport, nil
}

func (c *client) do(method, path string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Thyra doesn't answer at %s (%s). It's only running during thyra bootstrap and thyra node add, or if you start it with thyra serve", c.base, dialError(err))
	}
	defer resp.Body.Close()

	out, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}

	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(out)))
	}

	return out, nil
}

// dialError is why a server didn't answer, without the URL that was asked.
func dialError(err error) string {
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}

	if o, ok := errors.AsType[*net.OpError](err); ok {
		err = o.Err
	}

	if s, ok := errors.AsType[*os.SyscallError](err); ok {
		err = s.Err
	}

	return err.Error()
}

// parseArgs lets flags come before or after the positional arguments.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string

	if describeMode {
		described = fs

		return nil, errDescribed
	}

	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}

		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}

		pos = append(pos, args[0])
		args = args[1:]
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}

	return s
}

func ago(now, t time.Time) string {
	if t.IsZero() {
		return "-"
	}

	d := now.Sub(t)

	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return t.Format("2006-01-02")
	}
}

// version is Thyra's release, set at build time: -ldflags "-X main.version=v0.1.0". A
// build between releases has the last release and how far past it, as git describe says,
// or dev.
var version = "dev"

// cmdVersion prints Thyra's version and the Talos version it was built against (and
// thyra init uses by default); --talos prints only the latter, for scripts.
func cmdVersion(args []string) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	talos := fs.Bool("talos", false, "print only the Talos version")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	if *talos {
		fmt.Println(defaultTalosVersion())

		return nil
	}

	details := "Talos " + defaultTalosVersion()
	if b := build(); b != "" {
		details += ", " + b
	}

	fmt.Printf("thyra %s (%s)\n", version, details)

	return nil
}
