package setup

import (
	"fmt"
	"net/url"
	"os"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// secrets makes what's missing in .thyra/. What's there already stays.
type secrets struct {
	p    *ui.Prompter
	w    *workspace.Workspace
	spec *v1alpha1.ClusterSpec
	// keyType is that of a new private CA. Empty is the default.
	keyType keys.KeyType
	// pqc makes the CA of the Talos API post-quantum, for a new cluster.
	pqc bool

	said bool
}

func (s *secrets) ensure() error {
	for _, part := range []func() error{s.bundle, s.repoToken, s.ca, s.secureBoot, s.modules} {
		if err := part(); err != nil {
			return err
		}
	}

	return nil
}

// made lists something new.
func (s *secrets) made(file, what string) {
	if !s.said {
		s.said = true

		ui.Section("Secrets in .thyra/")
		ui.Hint("Make sure to back these up with thyra backup, since git ignores them")
	}

	ui.Item(file, what)
}

// bundle has the cluster's keys.
func (s *secrets) bundle() error {
	file, version := s.w.File(workspace.SecretsBundle), s.spec.OS.Version

	if s.w.Has(workspace.SecretsBundle) {
		switch has := keys.BundleIsPQC(file); {
		case s.pqc && !has:
			ui.Warn("Ignored --pqc, since .thyra/cluster-secrets.yaml is already there, and the machines trust its CA")
		case has && !keys.PQCSupported(version):
			return fmt.Errorf("the Talos secrets in .thyra/ are post-quantum, which Talos %s doesn't support. Set spec.os.version in %s to 1.15 or later, or get new ones with thyra reset --keep-keys none",
				version, clusterdir.ClusterFile(s.w))
		}

		return nil
	}

	data, err := keys.ClusterBundle(version, s.pqc)
	if err != nil {
		return err
	}

	if err := workspace.WritePrivate(file, data); err != nil {
		return err
	}

	what := "the cluster's keys"
	if s.pqc {
		what += ", post-quantum (ML-DSA-65) for the Talos API"
	}

	s.made(workspace.SecretsBundle, what)

	return nil
}

// repoToken comes from the environment once, and is then kept: in a flag, it would show in the process list.
func (s *secrets) repoToken() error {
	v := os.Getenv("THYRA_REPO_TOKEN")
	if v == "" || s.w.Has(workspace.RepoToken) {
		return nil
	}

	if err := workspace.WritePrivate(s.w.File(workspace.RepoToken), []byte(v+"\n")); err != nil {
		return err
	}

	s.made(workspace.RepoToken, "from THYRA_REPO_TOKEN")

	return nil
}

// ca is the private CA, and Thyra's certificate from it.
func (s *secrets) ca() error {
	dir, thyraURL := s.w.File(workspace.CADir), s.w.Context.Spec.Thyra.URL

	if have := keys.CAKeyType(dir); have != "" && s.keyType != "" && have != s.keyType {
		ui.Warn("Ignored --key-type, since the CA in .thyra/ca already has an %s key, and the boot media trust it", have)
	}

	if s.w.Has(workspace.CADir, keys.ServerCert) && keys.CheckServerCert(s.w.File(workspace.CADir, keys.ServerCert), thyraURL) == nil {
		return nil
	}

	if err := keys.PrivateCA(dir, s.keyType, defaultCertNames(thyraURL)...); err != nil {
		return err
	}

	host := ""
	if u, err := url.Parse(thyraURL); err == nil {
		host = u.Hostname()
	}

	s.made("ca/", "a private CA, which the boot media trust, and Thyra's certificate for "+host)

	return nil
}

// secureBoot has the keys that sign what the machines boot.
func (s *secrets) secureBoot() error {
	if !s.spec.OS.SecureBoot || s.w.Has(workspace.SecureBootDir, keys.UKISigningKey) {
		return nil
	}

	if err := keys.SecureBootKeys(s.w.File(workspace.SecureBootDir), "Talos Secure Boot"); err != nil {
		return err
	}

	s.made("secureboot/", "Secure Boot signing keys. Machines that enrol them only boot what they've signed")

	return nil
}

// modules are the keys that the cluster's modules need.
func (s *secrets) modules() error {
	for _, m := range Installed(s.w) {
		if m.Secrets == nil {
			continue
		}

		if err := m.Secrets(ModuleUI(s.p, &Options{}), s.w, s.made); err != nil {
			return fmt.Errorf("%s: %w", m.Title, err)
		}
	}

	return nil
}
