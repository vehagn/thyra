package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"path/filepath"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"

	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// signImage signs the image ref names with the workspace's image signing key, made when
// there is none, and has the workspace's zot check it when ref lives there.
func signImage(ctx context.Context, w *workspace.Workspace, ref string) error {
	key, made, err := keys.EnsureImageSigningKey(w.File(workspace.ImageSigningDir))
	if err != nil {
		return err
	}

	if made {
		item(workspace.DirName+"/"+workspace.ImageSigningDir+"/", "the key for signing your installers, and "+keys.ImageSigningPub+", which verifies them. Make sure to back it up")
	}

	if inZot(w, ref) {
		if err := trustInZot(ctx, w, &key.PublicKey); err != nil {
			warnf("zot's web UI can't verify the signatures yet: %v", err)
		}
	}

	return imager.Sign(ctx, ref, key, registryOptions(w, ref)...)
}

// signedHere reports whether the image ref names is signed with the workspace's key.
func signedHere(ctx context.Context, w *workspace.Workspace, ref string, opts ...crane.Option) (bool, error) {
	if !w.Has(workspace.ImageSigningDir, keys.ImageSigningKey) {
		return false, nil
	}

	key, _, err := keys.EnsureImageSigningKey(w.File(workspace.ImageSigningDir))
	if err != nil {
		return false, err
	}

	return imager.Signed(ctx, ref, &key.PublicKey, opts...)
}

// trustInZot gives the workspace's zot the key to check signatures with. zot keeps it in
// its storage, by its digest: giving it again changes nothing.
func trustInZot(ctx context.Context, w *workspace.Workspace, pub *ecdsa.PublicKey) error {
	pem, err := keys.PublicKeyPEM(pub)
	if err != nil {
		return err
	}

	pw, err := w.ReadSecret(filepath.Join(workspace.ZotDir, "admin-password"))
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+w.Context.Spec.Zot.Address+zot.CosignKeysPath, bytes.NewReader(pem))
	if err != nil {
		return err
	}

	req.SetBasicAuth(zot.AdminUser, pw)
	req.Header.Set("Content-Type", "application/octet-stream")

	c := &http.Client{Timeout: 10 * time.Second, Transport: zotTransport(w)}

	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		// A zot from before thyra had it check signatures.
		return fmt.Errorf("zot is running with older settings. Run %s and then %s to fix it", code("thyra zot up"), code("thyra talos sign"))
	default:
		return fmt.Errorf("zot answered %s", resp.Status)
	}
}

// cmdSign is thyra talos sign: sign the installers the registry has already.
func cmdSign(args []string) error {
	fs := flag.NewFlagSet("talos sign", flag.ContinueOnError)
	dir := fs.String("dir", clusterDir(), "the folder with cluster.yaml")
	pushTo := fs.String("push-to", env("TALOS_REGISTRY", ""), "the installers' repository, when you reach it at another name than the machines do (TALOS_REGISTRY; default spec.talos.installer)")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	inv, err := render.LoadInventory(*dir)
	if err != nil {
		return err
	}

	base := *pushTo
	if base == "" {
		base = inv.Spec.Talos.Installer
	}

	if base == "" {
		return errors.New("there's nothing to sign, since the machines install from the Image Factory, which signs its own installers. " +
			"We only sign the installers we've built ourselves (spec.talos.installer)")
	}

	targets, err := installerTargets(inv)
	if err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	section("Signatures")

	missing := 0

	for _, t := range targets {
		ref := render.InstallerRepository(base, t.id) + ":" + inv.Spec.Talos.Version

		ok, err := imager.Exists(ctx, ref, registryOptions(w, base)...)
		if err != nil {
			return fmt.Errorf("can't reach %s: %w", registryHost(base), err)
		}

		if !ok {
			missing++

			warnf("%s doesn't exist. %s", ref, installerFix(ref))

			continue
		}

		if err := signImage(ctx, w, ref); err != nil {
			return fmt.Errorf("couldn't sign %s: %w", ref, err)
		}

		okf("Signed %s", ui.style(styleBold, ref))
	}

	if missing > 0 {
		return fmt.Errorf("%d %s not signed", missing, plural(missing, "installer", "installers"))
	}

	return nil
}
