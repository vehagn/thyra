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
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

const usage = `thyra: Talos machine configs from a git repository, handed to the machines that
boot and ask for them, and the CLI around it.

Start a cluster, in a new or existing git repository:
  thyra init [folder] [flags]           .thyra/, cluster.yaml and the Talos documents, the
                                        secrets; edit them for your hardware, then
  thyra bootstrap [folder] [flags]      commit, boot media, enrol, install, etcd: the whole
                                        way to a running cluster (--help for the flags)

In a cluster repository (a folder with .thyra/) the commands below need no flags: the
repository, folder, secrets and Thyra's URL come from .thyra/context.yaml.

Talos and boot media:
  thyra talos schematic [--id] [--register]
                                        the Cluster's Image Factory schematic, its ID, or
                                        register it so the Factory serves its installer
  thyra talos keys                      make the Secure Boot signing keys (once)
  thyra talos installer [--push-to <repository>]
                                        build our own installer (signed with Secure Boot)
                                        and push it
  thyra node token <name>               a machine's enrolment token: prints its sha256
  thyra node iso <name> [--out file]    a machine's boot ISO, with its token
  thyra node flash <name or file> <disk>
                                        write it to a boot medium (USB stick, SD card,
                                        eMMC in an adapter) and read it back
  thyra render <machine>... [--all]     render and validate machine configs
  thyra cluster env                     the Cluster's variables, as shell assignments

Thyra itself:
  thyra serve [flags]                   run the server
  thyra ca [name or IP...]              a private CA (once) and Thyra's certificate
  thyra password                        set the web login's password (user admin)
  thyra machines [--output json]        list machines the server has seen
  thyra unlock [--ttl 2h]               lend the secrets bundle to a running Thyra: it then
                                        syncs and enrols machines from git by itself
  thyra lock                            take the bundle back before the ttl
  thyra handover --url <other Thyra> [--connect host:port]
                                        move this state folder to another Thyra (the one
                                        in the cluster); syncs from here stop
  thyra approve <uuid> --config <file> --token-sha256 <hex> [--ttl 2h]
  thyra revoke <uuid> | forget <uuid>   by hand: hand out, drop or forget one config

Following the repository (signed commits only):
  thyra plan [--output json] [--diff]   what the signed head of the branch would change
  thyra status [--output json]          the rollout: phase, node, step and gates
  thyra sync [--output json]            apply the signed head, one machine at a time
  thyra etcd bootstrap [--allow-unreachable]
                                        start etcd on the first control plane, once
  thyra etcd snapshot [--out <file>]    save an etcd snapshot
  thyra talosconfig [--ttl 12h] [--role os:admin] [--out file]
  thyra kubeconfig [--ttl 12h] [--out file]
                                        your own access to the machines: a certificate
                                        that lasts ttl, for talosctl or kubectl
  thyra hash-password                   read a password on stdin, print its bcrypt hash
  thyra version [--talos]               Thyra's version, and the Talos version it knows

Outside a cluster repository: --repo, --branch, --path, --allowed-signers, --state-dir
and --secrets (THYRA_REPO, THYRA_BRANCH, THYRA_PATH, THYRA_ALLOWED_SIGNERS,
THYRA_STATE_DIR, THYRA_SECRETS), --dir for the folder with cluster.yaml (THYRA_DIR), and
THYRA_URL, THYRA_ADMIN_TOKEN and THYRA_CA_CERT for a running Thyra. Commands that take
the secrets borrow them while they run: they mint short-lived certificates and keep
nothing. allowed_signers defaults to ~/.config/thyra/allowed_signers, outside every
repository, so that no commit can change whom Thyra trusts.
`

func dispatch(args []string) error {
	if len(args) == 0 {
		printUsage(os.Stdout)

		return nil
	}

	if strings.HasPrefix(args[0], "-") && args[0] != "-h" && args[0] != "--help" && args[0] != "--version" {
		return fmt.Errorf("%s: name a command first, e.g. thyra serve %s (thyra help lists them)", args[0], strings.Join(args, " "))
	}

	cmd, rest := args[0], args[1:]

	// A group of commands, bare or asking for help, and thyra help <command>.
	switch {
	case cmd == "help" && len(rest) > 0:
		printCommandHelp(os.Stdout, strings.Join(rest, " "))

		return nil
	case slices.Contains([]string{"talos", "node", "etcd", "cluster"}, cmd) &&
		(len(rest) == 0 || slices.Contains([]string{"help", "-h", "--help"}, rest[0])):
		printCommandHelp(os.Stdout, cmd)

		return nil
	}

	if cmd != "help" && cmd != "hash-password" && cmd != "version" {
		if err := applyWorkspace(); err != nil {
			return err
		}
	}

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
	case "version", "--version":
		return cmdVersion(rest)
	case "init":
		return cmdInit(rest)
	case "bootstrap":
		return cmdBootstrap(rest)
	case "talos":
		return cmdTalos(rest)
	case "node":
		return cmdNode(rest)
	case "ca":
		return cmdCA(rest)
	case "password":
		return cmdPassword(rest)
	case "handover":
		return cmdHandover(rest)
	case "talosconfig":
		return cmdTalosConfig(rest)
	case "kubeconfig":
		return cmdKubeConfig(rest)
	case "hash-password":
		return hashPassword(os.Stdin, os.Stdout)
	case "help", "-h", "--help":
		printUsage(os.Stdout)

		return nil
	default:
		printUsage(os.Stderr)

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
			return nil, errors.New("set THYRA_URL or --url (in a cluster repository .thyra/ has it: cd into one, or thyra init)")
		}

		if *t == "" {
			return nil, errors.New("set THYRA_ADMIN_TOKEN or --token (in a cluster repository .thyra/ has it: cd into one, or thyra init)")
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

	if !customUsage[fs] {
		fs.Usage = flagHelp(fs, "")
	}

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

// version is Thyra's release, set at build time: -ldflags "-X main.version=v0.1.0".
var version = "dev"

// cmdVersion prints Thyra's version and the Talos version it was built against (and
// thyra init uses by default); --talos prints only the latter, for scripts.
func cmdVersion(args []string) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	talos := fs.Bool("talos", false, "print only the Talos version")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	if *talos {
		fmt.Println(defaultTalosVersion())

		return nil
	}

	fmt.Printf("thyra %s (Talos %s)\n", version, defaultTalosVersion())

	return nil
}
