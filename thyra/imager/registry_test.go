package imager

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
)

// A login only goes to a registry whose certificate we can verify, or to one that is marked as
// plain HTTP.
func TestLoginNeedsTLS(t *testing.T) {
	const ref = "192.168.0.5:5000/talos/installer"

	images := registry.New(registry.Logger(log.New(io.Discard, "", 0)))

	for name, c := range map[string]struct {
		serve func(http.Handler) *httptest.Server
		extra []crane.Option
		want  string
	}{
		"a certificate that nobody trusts": {httptest.NewTLSServer, nil, "we can't verify the certificate of 192.168.0.5:5000"},
		"plain HTTP":                       {httptest.NewServer, nil, "192.168.0.5:5000 doesn't use TLS"},
		"marked as plain HTTP":             {httptest.NewServer, []crane.Option{PlainHTTP}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var login atomic.Value // CanPush's last request may still be going on when it returns

			srv := c.serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if a := r.Header.Get("Authorization"); a != "" {
					login.Store(a)
					images.ServeHTTP(w, r)

					return
				}

				w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			srv.Config.ErrorLog = log.New(io.Discard, "", 0)

			defer srv.Close()

			cfg := t.TempDir()
			auth := base64.StdEncoding.EncodeToString([]byte("dev:secret"))

			if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(`{"auths":{"192.168.0.5:5000":{"auth":"`+auth+`"}}}`), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("DOCKER_CONFIG", cfg)

			// The address is the server's, for these requests.
			there := http.DefaultTransport.(*http.Transport).Clone()
			there.Proxy = nil
			there.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			}

			extra := append(c.extra, crane.WithTransport(there))
			_, existsErr := Exists(t.Context(), ref+":v1", extra...)
			pushErr := CanPush(t.Context(), ref, extra...)

			for what, err := range map[string]error{"exists": existsErr, "can push": pushErr} {
				if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
					t.Errorf("%s: %v, want %q", what, err, c.want)
				}
			}

			if got := login.Load(); (got != nil) != (c.want == "") {
				t.Errorf("the registry got the login %v", got)
			}
		})
	}
}

// A registry on this computer needs no TLS.
func TestLoopbackRegistry(t *testing.T) {
	srv := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer srv.Close()

	repo := strings.TrimPrefix(srv.URL, "http://") + "/talos/installer"
	pushRandom(t, repo+":v1")

	if ok, err := Exists(t.Context(), repo+":v1"); !ok || err != nil {
		t.Errorf("exists: %t, %v", ok, err)
	}

	if err := CanPush(t.Context(), repo); err != nil {
		t.Errorf("can push: %v", err)
	}
}

// A registry at a private address that doesn't answer has one reason, and that isn't plain HTTP.
func TestNoAnswerHasOneReason(t *testing.T) {
	away := http.DefaultTransport.(*http.Transport).Clone()
	away.Proxy = nil
	away.DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}
	}

	_, err := Exists(t.Context(), "192.168.0.5:5000/talos/installer:v1", crane.WithTransport(away))
	if err == nil {
		t.Fatal("a registry that doesn't answer has the image")
	}

	if !errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, errPlainHTTP) || strings.Contains(err.Error(), "HTTP") {
		t.Errorf("the reason is %v", err)
	}
}
