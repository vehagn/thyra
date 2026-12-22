package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/state"
)

const nodeListUsage = `usage: thyra node list [--output text|json]

The machines git lists, as they are now: the Talos version each runs, asked of the machine
itself, its Kubernetes node, and what thyra sync would do to it. A node that Kubernetes has
and git doesn't list is there too.`

// listedNode is a machine as git, Talos and Kubernetes see it.
type listedNode struct {
	Name    string `json:"name"`
	Role    string `json:"role,omitempty"`
	Address string `json:"address,omitempty"`
	// Talos is the version it runs; empty: it doesn't answer.
	Talos string `json:"talos,omitempty"`
	// Kubernetes is its kubelet's version, and State its node's: Ready, NotReady, and
	// cordoned. Both are empty when Kubernetes has no node for it.
	Kubernetes string `json:"kubernetes,omitempty"`
	State      string `json:"state,omitempty"`
	// Plan is what thyra sync would do: none, install, apply, upgrade or remove. It is empty
	// for a node that git doesn't list.
	Plan string `json:"plan,omitempty"`
}

func cmdNodeList(args []string) error {
	fs := flag.NewFlagSet("node list", flag.ContinueOnError)
	opts := addGitFlags(fs)
	output := outputFlag(fs)

	if pos, err := parseArgs(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return errors.New(nodeListUsage)
	}

	if err := checkOutput(*output); err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	nodes, err := listNodes(ctx, opts)
	if err != nil {
		return err
	}

	if *output == "json" {
		return writeJSONTo(os.Stdout, nodes)
	}

	writeNodes(os.Stdout, nodes)

	return nil
}

func writeNodes(w io.Writer, nodes []listedNode) {
	rows := [][]cell{{{"MACHINE", styleDim}, {"ROLE", styleDim}, {"ADDRESS", styleDim}, {"TALOS", styleDim}, {"KUBERNETES", styleDim}, {"NODE", styleDim}, {"SYNC", styleDim}}}

	for _, n := range nodes {
		talos, node, sync := cell{n.Talos, ""}, cell{n.State, styleOK}, cell{n.Plan, actionStyle(n.Plan)}
		if n.Talos == "" {
			talos = cell{"no answer", styleWarn}
		}

		if n.State != "Ready" {
			node = cell{orDefault(n.State, "none"), styleWarn}
		}

		if n.Plan == "" {
			sync = cell{"not in git", styleWarn}
		}

		rows = append(rows, []cell{{n.Name, styleBold}, {dash(n.Role), ""}, {dash(n.Address), ""}, talos, {dash(n.Kubernetes), ""}, node, sync})
	}

	writeTable(w, stdoutStyle(w), rows)
}

// listNodes asks git, each machine and Kubernetes. Who doesn't answer is left out of the
// answer, since that is when a list is wanted most.
func listNodes(ctx context.Context, opts *gitOptions) ([]listedNode, error) {
	if opts.secrets == "" {
		return nil, errors.New("set --secrets (THYRA_SECRETS): the list asks the machines, with access minted from the secrets bundle (in a cluster repository .thyra/ has it: cd into one, or thyra init)")
	}

	planner, err := opts.planner(ctx)
	if err != nil {
		return nil, err
	}
	defer planner.Source.Close()

	res, err := planner.Make(ctx)
	if err != nil {
		return nil, err
	}
	defer res.Cleanup()

	if res.Plan.Phase == state.PhaseRefused {
		return nil, errors.New(res.Plan.Error)
	}

	nodes := make([]listedNode, len(res.Plan.Machines))
	for i, m := range res.Plan.Machines {
		nodes[i] = listedNode{Name: m.Name, Role: m.Role, Address: m.Address, Plan: m.Action}
	}

	bundle, err := secrets.LoadBundle(opts.secrets)
	if err != nil {
		return nil, err
	}

	machines, kube, err := opts.readers(bundle, res.Inventory)
	if err != nil {
		return nil, err
	}

	askTalos(ctx, machines, res.Inventory, nodes)

	if kube == nil { // before the first control plane there is no endpoint
		return nodes, nil
	}

	return askKubernetes(ctx, kube, nodes), nil
}

// readers reach every machine, and Kubernetes, to ask for what they run.
func (o *gitOptions) readers(bundle *secrets.Bundle, inv *render.Inventory) (rollout.Machines, kubernetes.Interface, error) {
	if o.reach != nil {
		r := o.reach(inv)

		return r.Machines, r.Kube, nil
	}

	cfg, err := rollout.TalosConfigFor(bundle, "thyra", nil, readTTL, role.Reader)
	if err != nil {
		return nil, nil, err
	}

	kube, _, err := o.kube(bundle, inv.Cluster.Endpoint, readTTL)

	return &rollout.TalosMachines{Config: cfg, Timeout: 5 * time.Second}, kube, err
}

// askTalos asks every machine for its version, all at once: one that is off costs no more
// than the wait for itself.
func askTalos(ctx context.Context, machines rollout.Machines, inv *render.Inventory, nodes []listedNode) {
	var wg sync.WaitGroup

	for i := range nodes {
		m, _ := inv.Machine(nodes[i].Name)
		if m.Address == "" {
			continue
		}

		wg.Go(func() {
			node, version, err := rollout.Reach(ctx, machines, m)

			switch {
			case err == nil:
				nodes[i].Talos = version
				node.Close()
			case errors.Is(err, rollout.ErrOtherMachine):
				warnf("%s: %v", m.Name, err)
			}
		})
	}

	wg.Wait()
}

// askKubernetes adds what Kubernetes says of its nodes, and those that git doesn't list.
func askKubernetes(ctx context.Context, kube kubernetes.Interface, nodes []listedNode) []listedNode {
	list, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		warnf("Kubernetes doesn't answer: %v", err)

		return nodes
	}

	for _, k := range list.Items {
		i := slices.IndexFunc(nodes, func(n listedNode) bool { return n.Name == k.Name })
		if i < 0 {
			nodes = append(nodes, listedNode{Name: k.Name, Role: nodeRole(&k), Address: nodeAddress(&k)})
			i = len(nodes) - 1
		}

		nodes[i].Kubernetes = k.Status.NodeInfo.KubeletVersion
		nodes[i].State = nodeState(&k)
	}

	return nodes
}

func nodeState(n *corev1.Node) string {
	s := "NotReady"
	if gates.NodeReady(n) {
		s = "Ready"
	}

	if n.Spec.Unschedulable {
		s += ", cordoned"
	}

	return s
}

func nodeRole(n *corev1.Node) string {
	if _, ok := n.Labels["node-role.kubernetes.io/control-plane"]; ok {
		return render.RoleControlPlane
	}

	return render.RoleWorker
}

func nodeAddress(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}

	return ""
}
