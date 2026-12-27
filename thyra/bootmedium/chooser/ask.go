//go:build linux

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	_ "golang.org/x/crypto/x509roots/fallback" // for a Thyra with a public certificate

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
)

func readConfig(file string) (*protocol.Config, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}

	var c protocol.Config

	return &c, json.Unmarshal(data, &c)
}

// client asks Thyra what to do with this machine.
type client struct {
	url  string
	http *http.Client
	req  protocol.Request

	every, noAnswer, noNetwork time.Duration
	// patient: you've said how long to wait, so a computer that turns us away isn't an answer.
	patient, forever bool
	// remind is how often we say that we wait, as Talos keeps writing to the screen.
	remind time.Duration
}

func newClient(conf *protocol.Config, uuid string, disks []disk) (*client, error) {
	t := &tls.Config{MinVersion: tls.VersionTLS12}

	if conf.CA != "" { // this one alone
		t.RootCAs = x509.NewCertPool()
		if !t.RootCAs.AppendCertsFromPEM([]byte(conf.CA)) {
			return nil, errors.New("couldn't read the CA of Thyra's certificate")
		}
	}

	c := &client{
		url:  strings.TrimRight(conf.URL, "/") + protocol.Path,
		http: &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: t, DisableKeepAlives: true}},
		req:  protocol.Request{UUID: strings.ToLower(strings.TrimSpace(uuid)), Token: conf.Token, Start: rand.Text()},

		every: time.Second, noAnswer: noAnswer, noNetwork: noNetwork, remind: time.Minute,
	}

	if conf.Wait != nil {
		c.patient, c.forever = true, *conf.Wait <= 0
		c.noAnswer = time.Duration(*conf.Wait) * time.Second
		c.noNetwork = max(noNetwork, c.noAnswer)
	}

	for _, d := range disks {
		c.req.Disks = append(c.req.Disks, d.Disk)
	}

	return c, nil
}

// ask asks until Thyra has decided. A Thyra that doesn't answer, or stops while we wait, has
// nothing for this machine.
func (c *client) ask(say func(string, ...any)) protocol.Answer {
	var (
		start   = time.Now()
		network time.Time // since when there is one
		said    time.Time // that we wait
		refused int
		waits   bool
	)

	for {
		answer, err := c.post(c.req)

		var dns *net.DNSError

		switch {
		case err == nil && answer.Do != protocol.Wait:
			return answer
		case err == nil:
			if !waits {
				say("Waiting for you to confirm in the terminal")
			}

			network, refused, waits = time.Time{}, 0, true
			start = time.Now()
		case errors.Is(err, errNotThyra) && !c.patient:
			say("%v, so we start the disk", err)

			return protocol.Answer{Do: protocol.Start}
		case errors.Is(err, syscall.ENETUNREACH), errors.As(err, &dns): // Talos hasn't set up the network yet
		default:
			if refused++; !errors.Is(err, syscall.ECONNREFUSED) {
				refused = 0
			}

			if network.IsZero() {
				network = time.Now()
			}
		}

		since, limit := network, c.noAnswer
		if network.IsZero() {
			since, limit = start, c.noNetwork
		}

		if !c.forever && (refused >= refusals && !c.patient || time.Since(since) > limit) {
			say("Thyra doesn't answer, so we start the disk (%v)", err)

			return protocol.Answer{Do: protocol.Start}
		}

		if err != nil && c.patient && time.Since(said) > c.remind {
			said = time.Now()
			say("Waiting for Thyra %s (%v). To start the disk now, pick it in the firmware's boot menu", c.howLong(), err)
		}

		time.Sleep(c.every)
	}
}

func (c *client) howLong() string {
	if c.forever {
		return "until it answers"
	}

	return fmt.Sprintf("for up to %d seconds", int(c.noAnswer.Seconds()))
}

// wiped tells Thyra that the disk is wiped. It asks for its config next, so nothing is lost if
// that doesn't arrive.
func (c *client) wiped() {
	r := c.req
	r.Wiped = true
	_, _ = c.post(r)
}

// errNotThyra is an answer, but none that we know.
var errNotThyra = errors.New("Thyra didn't say what to do")

func (c *client) post(r protocol.Request) (a protocol.Answer, err error) {
	body, err := json.Marshal(r)
	if err != nil {
		return a, err
	}

	res, err := c.http.Post(c.url, "application/json", bytes.NewReader(body))
	if err != nil {
		return a, err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return a, fmt.Errorf("%w (%s)", errNotThyra, res.Status)
	}

	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&a); err != nil {
		return a, fmt.Errorf("%w (%w)", errNotThyra, err)
	}

	return a, nil
}
