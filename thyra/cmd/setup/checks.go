package setup

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/siderolabs/talos/pkg/machinery/cel"
	"github.com/siderolabs/talos/pkg/machinery/cel/celenv"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// The checks of what you type: each says what is wrong in words fit to ask again with.

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func checkThyraURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return errors.New("Type it as https://<address or name>:<port>, e.g. https://192.0.2.2:8443")
	}

	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return errors.New("Leave out everything after the port. We add what the machines ask for ourselves")
	}

	return nil
}

func checkClusterName(s string) error {
	if !namePattern.MatchString(s) {
		return fmt.Errorf("%q can't be the name. Use lower-case letters, digits, and -, up to 63 of them", s)
	}

	return nil
}

func checkZotAddress(s string) error {
	if s == "here" {
		return nil
	}

	if _, err := zot.Address(s); err != nil {
		return fmt.Errorf(`Type "here", or host[:port], e.g. nas.example.com:5000 (%w)`, err)
	}

	return nil
}

func checkRepository(s string) error {
	if s == "" {
		return errors.New("We need a repository to push the installer to, e.g. ghcr.io/<you>/talos-installer")
	}

	if scheme, _, ok := strings.Cut(s, "://"); ok {
		return fmt.Errorf("Leave out %s://, e.g. ghcr.io/<you>/talos-installer", scheme)
	}

	if strings.ContainsAny(s, "@") || strings.Contains(s[strings.LastIndex(s, "/")+1:], ":") {
		return errors.New("Leave out the tag or digest. The version of the OS becomes the tag")
	}

	if _, err := name.NewRepository(s, name.StrictValidation); err != nil {
		return fmt.Errorf("%q isn't a repository (%w)", s, err)
	}

	return nil
}

var (
	hostPattern    = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)*[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	versionPattern = regexp.MustCompile(`^v?\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)
)

func checkNTP(s string) error {
	servers := ui.SplitList(s)
	if len(servers) == 0 {
		return errors.New("Name at least one NTP server, e.g. time.cloudflare.com or 192.0.2.1")
	}

	for _, server := range servers {
		if net.ParseIP(server) == nil && !hostPattern.MatchString(server) {
			return fmt.Errorf("%q is neither a host name nor an IP address", server)
		}
	}

	return nil
}

func checkDiskSelector(s string) error {
	if strings.TrimSpace(s) == "" {
		return errors.New(`Type a selector, e.g. disk.transport == "nvme"`)
	}

	if _, err := cel.ParseBooleanExpression(s, celenv.DiskLocator()); err != nil {
		return fmt.Errorf("Talos doesn't take %q (%s). It knows disk.transport, disk.size, disk.model, disk.serial, disk.rotational, and more", s, celError(err))
	}

	return nil
}

// withV writes a version the way releases are tagged: with a v.
func withV(s string) string {
	return "v" + strings.TrimPrefix(strings.TrimSpace(s), "v")
}

func checkVersion(s string) error {
	if !versionPattern.MatchString(s) {
		return fmt.Errorf("%q isn't a release, such as v1.15.0 or v1.15.0-rc.0", s)
	}

	return nil
}

// oldestTalos is the first version with all the documents that thyra init writes.
const oldestTalos = "v1.14.0"

func checkTalosVersion(s string) error {
	if err := checkVersion(s); err != nil {
		return err
	}

	if distro.Older(s, oldestTalos+"-alpha.0") {
		return fmt.Errorf("Thyra needs Talos %s or newer, and %s is older", oldestTalos, s)
	}

	return nil
}

// checkPath checks the folder in the repository for the cluster's config.
func checkPath(s string) error { return checkFolder(s, workspace.DefaultPath) }

// checkFolder checks a folder for the cluster's files. The example is for the error.
func checkFolder(s, example string) error {
	first, _, _ := strings.Cut(path.Clean(filepath.ToSlash(s)), "/")

	if !filepath.IsLocal(s) || first == workspace.DirName || first == ".git" {
		return fmt.Errorf("%q can't hold the cluster's config. Use a folder in the repository, e.g. %s", s, example)
	}

	return nil
}

// celError is the gist of a CEL error: its first line, without the position and what
// the parser expected.
func celError(err error) string {
	line, _, _ := strings.Cut(err.Error(), "\n")
	line = strings.TrimPrefix(line, "ERROR: ")

	if _, rest, ok := strings.Cut(line, "<input>:"); ok {
		if i := strings.Index(rest, ": "); i >= 0 {
			line = rest[i+2:]
		}
	}

	line, _, _ = strings.Cut(line, " expecting ")

	return line
}

func checkDistribution(s string) error {
	_, err := distro.Get(s)

	return err
}

func checkAddresses(s string) error {
	if s != v1alpha1.AddressesDHCP && s != v1alpha1.AddressesStatic {
		return fmt.Errorf("%q has to be either %s or %s", s, v1alpha1.AddressesDHCP, v1alpha1.AddressesStatic)
	}

	return nil
}

func checkKeyType(s string) error {
	_, err := keys.ParseKeyType(s)

	return err
}
