//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// lab is what `just lab up` recorded in build/lab/lab.env.
type lab struct {
	dir        string
	nodes      int
	talosDir   string
	secrets    string
	enrolToken string
	configURL  string
	thyraURL   string
	adminToken string
	thyraBin   string
	// upgradeSchematic is the schematic the upgrade scenario moves to; empty in a lab from
	// before it existed.
	upgradeSchematic string
}

func loadLab(t *testing.T) *lab {
	t.Helper()

	get := func(key string) string {
		v := os.Getenv(key)
		if v == "" {
			t.Skipf("%s is not set: run the scenarios with 'just lab e2e' against a lab from 'just lab up'", key)
		}

		return v
	}

	nodes, err := strconv.Atoi(get("LAB_NODES"))
	if err != nil {
		t.Fatalf("LAB_NODES: %v", err)
	}

	return &lab{
		dir:        get("LAB_DIR"),
		nodes:      nodes,
		talosDir:   get("LAB_TALOS_DIR"),
		secrets:    get("LAB_SECRETS"),
		enrolToken: get("LAB_ENROL_TOKEN"),
		configURL:  get("LAB_CONFIG_URL"),
		thyraURL:   get("THYRA_URL"),
		adminToken: get("THYRA_ADMIN_TOKEN"),
		thyraBin:   get("THYRA_BIN"),

		upgradeSchematic: os.Getenv("LAB_UPGRADE_SCHEMATIC_ID"),
	}
}

func (l *lab) configsDir() string  { return filepath.Join(l.dir, "configs") }
func (l *lab) talosconfig() string { return filepath.Join(l.configsDir(), "talosconfig") }

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:])
}

// run runs a command, logs it, and returns its stdout. It fails the test on an error.
func run(t *testing.T, name string, args ...string) []byte {
	t.Helper()

	out, err := tryRun(t, name, args...)
	if err != nil {
		t.Fatalf("%s %s: %v", name, strings.Join(args, " "), err)
	}

	return out
}

func tryRun(t *testing.T, name string, args ...string) ([]byte, error) {
	t.Helper()

	var stdout, stderr bytes.Buffer

	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}

	return stdout.Bytes(), nil
}

func (l *lab) thyra(t *testing.T, args ...string) []byte {
	t.Helper()

	return run(t, l.thyraBin, args...)
}

func (l *lab) talosctl(t *testing.T, args ...string) ([]byte, error) {
	t.Helper()

	return tryRun(t, "talosctl", append([]string{"--talosconfig", l.talosconfig()}, args...)...)
}

// machine is one entry of Thyra's list of machines.
type machine struct {
	UUID            string `json:"uuid"`
	MAC             string `json:"mac"`
	RemoteAddr      string `json:"remoteAddr"`
	TokenSHA256     string `json:"tokenSha256"`
	State           string `json:"state"`
	TokenMismatches int    `json:"tokenMismatches"`
}

func (l *lab) machines(t *testing.T) []machine {
	t.Helper()

	var list struct{ Machines []machine }
	if err := json.Unmarshal(l.admin(t, http.MethodGet, "/v1/machines", nil), &list); err != nil {
		t.Fatalf("Thyra's machines: %v", err)
	}

	return list.Machines
}

// approve has Thyra hand a config to the machine that asks with the token, as thyra bootstrap does.
func (l *lab) approve(t *testing.T, uuid string, config []byte, tokenSHA256 string) {
	t.Helper()

	l.admin(t, http.MethodPut, "/v1/machines/"+uuid+"/config?tokenSha256="+tokenSHA256, config)
}

// admin asks Thyra something as thyra bootstrap does, with the admin token.
func (l *lab) admin(t *testing.T, method, path string, body []byte) []byte {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), method, l.thyraURL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Authorization", "Bearer "+l.adminToken)

	resp, err := l.httpClient(t).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	out, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%s %s: %s %s (%v)", method, path, resp.Status, out, err)
	}

	return out
}

// eventually calls f every interval until it returns nil, or fails the test after timeout
// with f's last error. what says what it waits for, for the log.
func eventually(t *testing.T, what string, timeout, interval time.Duration, f func() error) {
	t.Helper()
	t.Logf("Waiting up to %s for %s", timeout, what)

	start := time.Now()

	var err error

	for time.Since(start) < timeout {
		if err = f(); err == nil {
			t.Logf("  ... done after %s", time.Since(start).Round(time.Second))

			return
		}

		time.Sleep(interval)
	}

	t.Fatalf("gave up waiting for %s after %s: %v", what, timeout, err)
}

// fetchConfig asks Thyra for a config the way a booting machine does.
func (l *lab) fetchConfig(t *testing.T, uuid, token string) int {
	t.Helper()

	url := fmt.Sprintf("%s/v1/config?uuid=%s&serial=&mac=&token=%s", l.thyraURL, uuid, token)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := l.httpClient(t).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	_, _ = io.Copy(io.Discard, resp.Body)

	return resp.StatusCode
}

// httpClient talks to the lab's Thyra: over HTTPS it trusts the lab's CA (THYRA_CA_CERT),
// as the VMs do, and nothing else.
func (l *lab) httpClient(t *testing.T) *http.Client {
	t.Helper()

	ca := os.Getenv("THYRA_CA_CERT")
	if ca == "" {
		return http.DefaultClient
	}

	pem, err := os.ReadFile(ca)
	if err != nil {
		t.Fatalf("THYRA_CA_CERT: %v", err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatalf("THYRA_CA_CERT: no certificate in %s", ca)
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}

	return &http.Client{Transport: transport, Timeout: 30 * time.Second}
}

// nodeName is the lab's name for the n-th VM, counted from 0: lab-01 and up.
func nodeName(n int) string { return fmt.Sprintf("lab-%02d", n+1) }

// nodes reads the lab's enrolled machines back: name, address and UUID of each enrolled VM.
type labNode struct{ name, addr, uuid string }

func (l *lab) enrolled(t *testing.T) []labNode {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(l.dir, "nodes.json"))
	if err != nil {
		t.Skipf("no enrolled machines yet (%v): run the enrol scenario first", err)
	}

	var list []struct{ Name, Addr, UUID string }
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}

	nodes := make([]labNode, 0, len(list))
	for _, n := range list {
		nodes = append(nodes, labNode{n.Name, n.Addr, n.UUID})
	}

	return nodes
}

// resources decodes `talosctl get ... -o json`, a stream of JSON documents.
func resources(out []byte) ([]map[string]any, error) {
	var list []map[string]any

	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var r map[string]any
		if err := dec.Decode(&r); errors.Is(err, io.EOF) {
			return list, nil
		} else if err != nil {
			return nil, err
		}

		list = append(list, r)
	}
}

func spec(r map[string]any, key string) string {
	s, _ := r["spec"].(map[string]any)
	v, _ := s[key].(string)

	return v
}

func sortByAddr(ms []machine) {
	slices.SortFunc(ms, func(a, b machine) int {
		pa, _ := netip.ParseAddr(a.RemoteAddr)
		pb, _ := netip.ParseAddr(b.RemoteAddr)

		return pa.Compare(pb)
	})
}
