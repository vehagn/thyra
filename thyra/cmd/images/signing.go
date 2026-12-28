package images

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// signImage signs the image ref names with the workspace's image signing key, made when
// there is none, and has the workspace's zot check it when ref lives there.
func signImage(ctx context.Context, w *workspace.Workspace, ref string) (string, error) {
	key, made, err := keys.EnsureImageSigningKey(w.File(workspace.ImageSigningDir))
	if err != nil {
		return "", err
	}

	if made {
		ui.Item(workspace.DirName+"/"+workspace.ImageSigningDir+"/", "the key for signing your installers, and "+keys.ImageSigningPub+", which verifies them. Make sure to back it up")
	}

	if registry.InZot(w, ref) {
		if err := trustInZot(ctx, w, &key.PublicKey); err != nil {
			ui.Warn("zot's web UI can't verify the signatures yet: %v", err)
		}
	}

	return imager.Sign(ctx, ref, key, registry.Options(w, ref)...)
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

	c := &http.Client{Timeout: 10 * time.Second, Transport: registry.ZotTransport(w)}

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
		return fmt.Errorf("zot is running with older settings. Run %s and then %s to fix it", ui.Code("thyra zot up"), ui.Code("thyra talos sign"))
	default:
		return fmt.Errorf("zot answered %s", resp.Status)
	}
}

// CmdSign is thyra talos sign: sign the installers the registry has already.
func CmdSign(fs *flag.FlagSet) cli.RunIn {
	pushTo := fs.String("push-to", os.Getenv("TALOS_REGISTRY"), "the installers' repository, when you reach it at another name than the machines do (TALOS_REGISTRY; default spec.talos.installer)")

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		inv, err := render.LoadInventory(w.ClusterDir())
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

		targets, err := InstallerTargets(inv)
		if err != nil {
			return err
		}

		ui.Section("Signatures")

		missing, signed := 0, 0

		for _, t := range targets {
			ref := render.InstallerRepository(base, t.id) + ":" + inv.Spec.Talos.Version

			ok, err := imager.Exists(ctx, ref, registry.Options(w, base)...)
			if err != nil {
				return fmt.Errorf("can't reach %s: %w", registry.Host(base), err)
			}

			if !ok {
				missing++

				ui.Warn("%s doesn't exist. %s", ref, InstallerFix(w, ref))

				continue
			}

			digest, err := signImage(ctx, w, ref)
			if err != nil {
				return fmt.Errorf("couldn't sign %s: %w", ref, err)
			}

			ui.OK("Signed %s", ui.Style(ui.Bold, ref))
			ui.Hint("%s", digest)

			signed++
		}

		if signed > 0 {
			ui.Info("We signed what the registry has now, but can't tell if that's what you built")
		}

		if missing > 0 {
			return fmt.Errorf("%d %s not signed", missing, ui.Plural(missing, "installer", "installers"))
		}

		return nil
	}
}
