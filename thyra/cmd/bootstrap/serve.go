package bootstrap

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// startThyra has the machines' requests answered from here on, until stopThyra.
func (b *bootstrapper) startThyra() error {
	log, err := b.openLog()
	if err != nil {
		return err
	}

	stop, err := b.serve(&enrol.Server{Store: b.store, Log: slog.New(slog.NewJSONHandler(log, nil))})
	if err != nil {
		log.Close()

		return portInUse(err)
	}

	b.stopThyra = func() {
		stop()
		log.Close()
	}

	ui.OK("Thyra is running at %s until %s is done", ui.Style(ui.Bold, b.w.Context.Spec.Thyra.URL), b.cmd)
	ui.Hint("Its log is in %s", log.Name())

	return nil
}

// canInstall checks what new machines need from this computer, while nothing has been written or
// wiped yet: that they can reach Thyra, and the registry with the installer. A machine that is wiped
// without them has nowhere to go.
func (b *bootstrapper) canInstall(ctx context.Context) error {
	if err := images.CheckArch(ctx, &b.inv.Spec.WithArch(b.o.Arch).OS); err != nil {
		return err
	}

	if err := b.reached(ctx); err != nil {
		if ctx.Err() != nil || !b.p.Interactive() {
			return err
		}

		// Some networks only let others in at that address.
		ui.Warn("%s", ui.Capitalise(err.Error()))
		b.p.ForgetTyped()

		ok, askErr := b.p.YesNo("Continue anyway? (Only if you know that the machines can reach it)", false)
		if askErr != nil || !ok {
			return errors.Join(askErr, errors.New("stopped before anything was installed or wiped"))
		}
	}

	if err := b.registryCache(ctx); err != nil || b.o.UnreachableInstaller {
		return err
	}

	return images.CheckRegistry(ctx, b.w, b.inv)
}

// reachThyra runs Thyra for a moment, and asks it something at the address that the machines have.
func (b *bootstrapper) reachThyra(ctx context.Context) error {
	base := cmp.Or(b.inv.Spec.Enrolment.URL, b.w.Context.Spec.Thyra.URL)

	u, err := url.Parse(base)
	if err != nil {
		return err
	}

	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}

	ca, err := os.ReadFile(b.w.File(workspace.CADir, keys.CACert))
	if err != nil {
		return err
	}

	pool.AppendCertsFromPEM(ca)

	stop, err := b.serve(&enrol.Server{Store: enrol.NewStore(1), Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		return portInUse(err)
	}
	defer stop()

	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, DisableKeepAlives: true,
	}}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
	if err != nil {
		return err
	}

	resp, err := c.Do(req)
	if err == nil {
		return resp.Body.Close()
	}

	fix := "Make sure that the address leads to this computer"
	if moved := registry.Moved(b.w, u.Hostname()); moved != "" {
		fix = moved
	} else if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		fix = "You can make another certificate with thyra ca " + u.Hostname()
	}

	return fmt.Errorf("the machines can't reach Thyra at %s (%s). %s", base, host.DialError(err), fix)
}

// portInUse says what may have Thyra's port, if that's why it doesn't start.
func portInUse(err error) error {
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("%w. Is another thyra bootstrap or thyra node add running?", err)
	}

	return err
}

// listenAddress is where Thyra listens: at the port of its URL, unless the workspace says
// otherwise.
func listenAddress(w *workspace.Workspace) string {
	if l := w.Context.Spec.Thyra.Listen; l != "" {
		return l
	}

	u, err := url.Parse(w.Context.Spec.Thyra.URL)
	if err != nil {
		return ":8443"
	}

	return ":" + cmp.Or(u.Port(), "8443")
}

// openLog opens the log of what a run does in the background.
func (b *bootstrapper) openLog() (*os.File, error) {
	file := b.w.File(workspace.StateDir, "thyra.log")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}

	return os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
}
