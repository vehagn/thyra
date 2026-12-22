package main

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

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
			return nil, cmp.Or(noWorkspaceHere(), errors.New("we need Thyra's address for this, with --url (THYRA_URL)"))
		}

		if *t == "" {
			return nil, cmp.Or(noWorkspaceHere(), errors.New("we need Thyra's admin token for this, with --token (THYRA_ADMIN_TOKEN)"))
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
		return nil, fmt.Errorf("Thyra doesn't answer at %s (%s). It only runs during thyra bootstrap and thyra node add, or with thyra serve", c.base, dialError(err))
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

// dialError is why a server didn't answer, without the URL that was asked.
func dialError(err error) string {
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}

	if o, ok := errors.AsType[*net.OpError](err); ok {
		err = o.Err
	}

	if s, ok := errors.AsType[*os.SyscallError](err); ok {
		err = s.Err
	}

	return err.Error()
}

func noWorkspaceHere() error {
	_, err := needWorkspace()

	return err
}

// parseArgs lets flags come before or after the positional arguments.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string

	if describeMode {
		described = fs

		return nil, errDescribed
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
		if nargs == 0 {
			return nil, nil, fmt.Errorf("thyra %s takes no names, only flags", fs.Name())
		}

		return nil, nil, missing("a machine's UUID, as in thyra machines", "thyra "+usage)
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

	var list machineList
	if err := json.Unmarshal(out, &list); err != nil {
		return err
	}

	printMachines(os.Stdout, list.Machines, time.Now())

	for _, addr := range sortedKeys(list.Stopped) {
		fmt.Printf("The machine at %s stopped %s, since there's an old install on one of its disks\n", addr, ago(time.Now(), list.Stopped[addr]))
	}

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
		return missing("--config and --token-sha256", "thyra "+usage)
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

// version is Thyra's release, set at build time: -ldflags "-X main.version=v0.1.0". A
// build between releases has the last release and how far past it, as git describe says,
// or dev.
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

	details := "Talos " + defaultTalosVersion()
	if b := build(); b != "" {
		details += ", " + b
	}

	fmt.Printf("thyra %s (%s)\n", version, details)

	return nil
}
