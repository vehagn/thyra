package main

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/vehagn/thyra/thyra/zot"
)

// The wizard's checks: each says what is wrong in words fit to ask again with.

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func checkThyraURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("%q: want https://<address or name>:<port>, e.g. https://192.0.2.2:8443", s)
	}

	return nil
}

func checkClusterName(s string) error {
	if !namePattern.MatchString(s) {
		return fmt.Errorf("%q: a name is lower case letters, digits and -, up to 63, e.g. home", s)
	}

	return nil
}

func checkZotAddress(s string) error {
	if s == "here" {
		return nil
	}

	if _, err := zot.Address(s); err != nil {
		return fmt.Errorf("%q: want here, or host[:port], e.g. nas.example.com:5000 (%v)", s, err)
	}

	return nil
}

func checkRepository(s string) error {
	if s == "" {
		return errors.New("a repository is needed for the signed installer, e.g. ghcr.io/<you>/talos-installer")
	}

	if strings.Contains(s, "://") {
		return fmt.Errorf("%q: without a scheme, e.g. ghcr.io/<you>/talos-installer", s)
	}

	if strings.ContainsAny(s, "@") || strings.Contains(s[strings.LastIndex(s, "/")+1:], ":") {
		return fmt.Errorf("%q: without a tag or digest: the Talos version is the tag", s)
	}

	if _, err := name.NewRepository(s, name.StrictValidation); err != nil {
		return fmt.Errorf("%q: not a repository (%v)", s, err)
	}

	return nil
}

func checkEmail(s string) error {
	at := strings.LastIndex(s, "@")
	if at < 1 || at == len(s)-1 || strings.ContainsAny(s, " <>") || !strings.Contains(s[at:], ".") {
		return fmt.Errorf("%q: want an email address, e.g. you@example.com", s)
	}

	return nil
}
