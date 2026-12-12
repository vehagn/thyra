package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

const usage = `thyra: hands Talos configs to approved machines, and the CLI to drive it.

Usage:
  thyra [serve] [flags]                 run the server (the default)
  thyra machines [--output json]        list machines the server has seen
  thyra approve <uuid> --config <file> --token-sha256 <hex> [--ttl 2h]
                                        hand a rendered config to one machine
  thyra revoke <uuid>                   drop a config that is still waiting
  thyra forget <uuid>                   remove a machine from the list
  thyra render <machine>... [--all]     render and validate machine configs from the
                                        cluster's folder (--dir)
  thyra cluster env | schematic [--id]  the Cluster's variables as shell assignments, or
                                        its Image Factory schematic (for scripts)
  thyra plan [--output json] [--diff]   what the signed head of the branch would change
  thyra status [--output json]          the rollout: phase, node, step and gates
  thyra sync --secrets <bundle> [--output json]
                                        apply the signed head, one machine at a time
  thyra unlock --secrets <bundle> [--ttl 2h]
                                        lend the bundle to a running Thyra: it then
                                        syncs and enrols machines from git by itself
  thyra lock                            take the bundle back before the ttl
  thyra etcd bootstrap --secrets <bundle> [--allow-unreachable]
                                        start etcd on the first control plane, once
  thyra etcd snapshot --secrets <bundle> [--out <file>]
                                        save an etcd snapshot
  thyra handover --url <other Thyra> [--connect host:port]
                                        move this state folder to another Thyra (the one
                                        in the cluster); syncs from here stop
  thyra talosconfig --secrets <bundle> [--ttl 12h] [--role os:admin] [--out file]
  thyra kubeconfig --secrets <bundle> [--ttl 12h] [--out file]
                                        mint your own access to the machines in --dir
                                        (run in the repository): a certificate that lasts
                                        ttl, for talosctl or kubectl
  thyra hash-password                   read a password on stdin, print its bcrypt hash
                                        for THYRA_ADMIN_PASSWORD_HASH (the web login)

plan, status, sync and etcd follow a repository: --repo, --branch, --path (the folder
with cluster.yaml), --allowed-signers and --state-dir (THYRA_REPO, THYRA_BRANCH,
THYRA_PATH, THYRA_ALLOWED_SIGNERS, THYRA_STATE_DIR), with --talosconfig and --kubeconfig for the gates. status asks a
running Thyra instead when given only --url. Commands that take --secrets borrow the
cluster's secrets bundle while they run: they mint short-lived certificates from it
and keep nothing.

The client commands read THYRA_URL (e.g. https://thyra.example.com:8443) and
THYRA_ADMIN_TOKEN, or take --url and --token. THYRA_CA_CERT (--ca-cert) adds a CA
to trust, for a Thyra whose certificate comes from a private CA (just thyra ca).
`

func dispatch(args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return serve(args)
	}

	cmd, rest := args[0], args[1:]

	switch cmd {
	case "serve":
		return serve(rest)
	case "machines", "ls":
		return cmdMachines(rest)
	case "approve":
		return cmdApprove(rest)
	case "revoke":
		return cmdUUID("revoke", http.MethodDelete, "/config", rest)
	case "forget":
		return cmdUUID("forget", http.MethodDelete, "", rest)
	case "render":
		return cmdRender(rest)
	case "plan":
		return cmdPlan(rest)
	case "status":
		return cmdStatus(rest)
	case "sync":
		return cmdSync(rest)
	case "unlock":
		return cmdUnlock(rest)
	case "lock":
		return cmdLock(rest)
	case "etcd":
		return cmdEtcd(rest)
	case "cluster":
		return cmdCluster(rest)
	case "bootstrap":
		return errors.New("thyra bootstrap is being rebuilt as the guided setup of a new cluster; to start etcd, run thyra etcd bootstrap")
	case "handover":
		return cmdHandover(rest)
	case "talosconfig":
		return cmdTalosConfig(rest)
	case "kubeconfig":
		return cmdKubeConfig(rest)
	case "hash-password":
		return hashPassword(os.Stdin, os.Stdout)
	case "help", "-h", "--help":
		fmt.Print(usage)

		return nil
	default:
		fmt.Fprint(os.Stderr, usage)

		return fmt.Errorf("unknown command %q", cmd)
	}
}

type client struct {
	base  string
	token string
	http  *http.Client
}

func clientFlags(fs *flag.FlagSet) func() (*client, error) {
	u := fs.String("url", os.Getenv("THYRA_URL"), "Thyra URL (THYRA_URL)")
	t := fs.String("token", os.Getenv("THYRA_ADMIN_TOKEN"), "admin token (THYRA_ADMIN_TOKEN)")
	ca := fs.String("ca-cert", os.Getenv("THYRA_CA_CERT"), "PEM file of a CA to trust besides the system's, for a test certificate (THYRA_CA_CERT)")

	return func() (*client, error) {
		if *u == "" {
			return nil, errors.New("set THYRA_URL or --url")
		}

		if *t == "" {
			return nil, errors.New("set THYRA_ADMIN_TOKEN or --token")
		}

		transport, err := clientTransport(*ca)
		if err != nil {
			return nil, err
		}

		return &client{base: strings.TrimRight(*u, "/"), token: *t, http: &http.Client{Timeout: 30 * time.Second, Transport: transport}}, nil
	}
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
		return nil, fmt.Errorf("THYRA_CA_CERT: no PEM certificate in %s", caFile)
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
		return nil, err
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

// parseArgs lets flags come before or after the positional arguments.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string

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

// setup parses a client command's flags and positional arguments, checks it got nargs
// positional arguments, and returns them with a client for the server.
func setup(fs *flag.FlagSet, args []string, nargs int, usage string) ([]string, *client, error) {
	newClient := clientFlags(fs)

	pos, err := parseArgs(fs, args)
	if err != nil {
		return nil, nil, err
	}

	if len(pos) != nargs {
		return nil, nil, errors.New("usage: thyra " + usage)
	}

	c, err := newClient()

	return pos, c, err
}

func machinePath(uuid, suffix string) string {
	return "/v1/machines/" + url.PathEscape(uuid) + suffix
}

func cmdMachines(args []string) error {
	fs := flag.NewFlagSet("machines", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "print the raw JSON (the same as --output json)")
	output := fs.String("output", "text", "text or json, as plan and status take it")

	_, c, err := setup(fs, args, 0, "machines [--output json]")
	if err != nil {
		return err
	}

	switch *output {
	case "json":
		*asJSON = true
	case "text":
	default:
		return fmt.Errorf("--output must be text or json, not %q", *output)
	}

	out, err := c.do(http.MethodGet, "/v1/machines", nil)
	if err != nil {
		return err
	}

	if *asJSON {
		_, err = os.Stdout.Write(out)

		return err
	}

	var list struct{ Machines []Machine }
	if err := json.Unmarshal(out, &list); err != nil {
		return err
	}

	printMachines(os.Stdout, list.Machines, time.Now())

	return nil
}

func printMachines(w io.Writer, machines []Machine, now time.Time) {
	if len(machines) == 0 {
		fmt.Fprintln(w, "No machines yet.")

		return
	}

	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "UUID\tSTATE\tSERIAL\tMAC\tSEEN FROM\tFIRST SEEN\tLAST SEEN\tNOTES")

	for _, m := range machines {
		var notes []string

		if m.State == StateApproved {
			notes = append(notes, "expires in "+m.ApprovedUntil.Sub(now).Round(time.Minute).String())
		}

		if m.Reenrol {
			notes = append(notes, "asked again after enrolling")
		}

		if m.TokenMismatches > 0 {
			notes = append(notes, fmt.Sprintf("%d wrong token(s)", m.TokenMismatches))
		}

		if m.TokenSHA256 == "" && m.Requests > 0 {
			notes = append(notes, "no token")
		}

		if m.NoSerial {
			notes = append(notes, "no serial number: Talos waits 90s for one before each ask (THYRA_URL_SERIAL=false leaves it out of the ISO)")
		}

		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			m.UUID, m.State, dash(m.Serial), dash(m.MAC), dash(m.RemoteAddr),
			ago(now, m.FirstSeen), ago(now, m.LastSeen), strings.Join(notes, ", "))
	}

	_ = tw.Flush()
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

func cmdApprove(args []string) error {
	fs := flag.NewFlagSet("approve", flag.ExitOnError)
	configFile := fs.String("config", "", "rendered machine config to hand over")
	tokenHash := fs.String("token-sha256", "", "hex sha256 of the machine's enrolment token")
	ttl := fs.Duration("ttl", 0, "how long the config waits to be fetched (server default if unset)")
	usage := "approve <uuid> --config <file> --token-sha256 <hex> [--ttl 2h]"

	pos, c, err := setup(fs, args, 1, usage)
	if err != nil {
		return err
	}

	if *configFile == "" || *tokenHash == "" {
		return errors.New("usage: thyra " + usage)
	}

	f, err := os.Open(*configFile)
	if err != nil {
		return err
	}
	defer f.Close()

	q := url.Values{"tokenSha256": {strings.ToLower(*tokenHash)}}
	if *ttl > 0 {
		q.Set("ttl", ttl.String())
	}

	out, err := c.do(http.MethodPut, machinePath(pos[0], "/config?"+q.Encode()), f)
	if err != nil {
		return err
	}

	var m Machine
	if err := json.Unmarshal(out, &m); err != nil {
		return err
	}

	fmt.Printf("Approved %s. The config waits until %s for the machine to fetch it.\n",
		m.UUID, m.ApprovedUntil.Local().Format("15:04"))

	return nil
}

func cmdUUID(name, method, suffix string, args []string) error {
	pos, c, err := setup(flag.NewFlagSet(name, flag.ExitOnError), args, 1, name+" <uuid>")
	if err != nil {
		return err
	}

	if _, err := c.do(method, machinePath(pos[0], suffix), nil); err != nil {
		return err
	}

	fmt.Printf("%s: done for %s\n", name, pos[0])

	return nil
}
