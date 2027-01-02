package cluster

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"slices"

	flag "github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// NodeListUsage is the help of thyra node list.
const NodeListUsage = `usage: thyra node list [--output text|json]

List the machines in git as they are right now, with the Talos version each one runs, its
Kubernetes node, and what thyra sync would do to it. Nodes that only Kubernetes knows about are
listed as well.`

// Node is a machine as git, Talos and Kubernetes see it.
type Node struct {
	Name    string `json:"name"`
	Role    string `json:"role,omitempty"`
	Address string `json:"address,omitempty"`
	// Talos is the version it runs; empty: it doesn't answer.
	Talos string `json:"talos,omitempty"`
	// Kubernetes is its kubelet's version, and State its node's: Ready, NotReady, and
	// cordoned. Both are empty when Kubernetes has no node for it.
	Kubernetes string `json:"kubernetes,omitempty"`
	State      string `json:"state,omitempty"`
	// Plan is what thyra sync would do: none, install, apply, reinstall, upgrade or remove. It is empty
	// for a node that git doesn't list.
	Plan string `json:"plan,omitempty"`
}

// CmdNodeList lists the cluster's machines.
func CmdNodeList(fs *flag.FlagSet) cli.RunIn {
	output := cli.OutputFlag(fs)

	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		if len(pos) > 0 {
			return errors.New("thyra node list lists every machine, so it takes no names")
		}

		if err := cli.CheckOutput(*output); err != nil {
			return err
		}

		s := ui.Begin("Asking the machines, and Kubernetes")
		nodes, err := (&Checkout{Workspace: w}).Nodes(ctx)
		s.End()

		if err != nil {
			return err
		}

		if *output == "json" {
			return cli.WriteJSON(os.Stdout, nodes)
		}

		WriteNodes(os.Stdout, nodes)

		return nil
	}
}

// WriteNodes writes the machines as a table, one in each row.
func WriteNodes(w io.Writer, nodes []Node) {
	rows := [][]ui.Cell{{{Text: "MACHINE", Style: ui.Dim}, {Text: "ROLE", Style: ui.Dim}, {Text: "ADDRESS", Style: ui.Dim}, {Text: "TALOS", Style: ui.Dim}, {Text: "KUBERNETES", Style: ui.Dim}, {Text: "NODE", Style: ui.Dim}, {Text: "SYNC", Style: ui.Dim}}}

	for _, n := range nodes {
		talos, node, sync := ui.Cell{Text: n.Talos, Style: ""}, ui.Cell{Text: n.State, Style: ui.Green}, ui.Cell{Text: actionWords[n.Plan], Style: actionStyle(n.Plan)}
		if n.Talos == "" {
			talos = ui.Cell{Text: "no answer", Style: ui.Yellow}
		}

		if n.State != "Ready" {
			node = ui.Cell{Text: cmp.Or(n.State, "none"), Style: ui.Yellow}
		}

		if n.Plan == "" {
			sync = ui.Cell{Text: "not in git", Style: ui.Yellow}
		}

		rows = append(rows, []ui.Cell{{Text: n.Name, Style: ui.Bold}, {Text: ui.Dash(cli.RoleWords(n.Role)), Style: ""}, {Text: ui.Dash(n.Address), Style: ""}, talos, {Text: ui.Dash(n.Kubernetes), Style: ""}, node, sync})
	}

	ui.Table(w, ui.For(w), rows)
}

// Nodes asks git, each machine and Kubernetes. Who doesn't answer is left out of the
// answer, since that is when a list is wanted most.
func (c *Checkout) Nodes(ctx context.Context) ([]Node, error) {
	if err := needSecrets(c.Workspace); err != nil {
		return nil, err
	}

	l, err := c.Look(ctx)
	if err != nil {
		return nil, err
	}
	defer l.Close()

	return l.Nodes(ctx), nil
}

// Nodes are the machines as git, they themselves and Kubernetes see them.
func (l *Look) Nodes(ctx context.Context) []Node {
	nodes := make([]Node, len(l.Result.Plan.Machines))

	for i, m := range l.Result.Plan.Machines {
		nodes[i] = Node{Name: m.Name, Role: m.Role, Address: m.Address, Plan: m.Action}

		if m.Live != nil {
			nodes[i].Talos = m.Live.Talos

			if m.Live.Other {
				ui.Warn("%s: %s", m.Name, m.Live.Silent)
			}
		}
	}

	if l.runner == nil || l.runner.Kube == nil { // before the first control plane node there is no endpoint
		return nodes
	}

	return askKubernetes(ctx, l.runner.Kube, nodes)
}

// askKubernetes adds what Kubernetes says of its nodes, and those that git doesn't list.
func askKubernetes(ctx context.Context, kube kubernetes.Interface, nodes []Node) []Node {
	list, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		ui.Warn("Kubernetes doesn't answer: %v", err)

		return nodes
	}

	for _, k := range list.Items {
		i := slices.IndexFunc(nodes, func(n Node) bool { return n.Name == k.Name })
		if i < 0 {
			nodes = append(nodes, Node{Name: k.Name, Role: nodeRole(&k), Address: nodeAddress(&k)})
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
