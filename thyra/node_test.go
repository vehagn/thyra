package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The list has what each machine runs, also when one doesn't answer, and a node that git
// doesn't have.
func TestNodeList(t *testing.T) {
	l := newCluster(t, false, 2, 1)
	l.machines[1].off = true

	stray := l.kubeNode("node-9", "192.0.2.109", false)
	stray.Status.Conditions, stray.Spec.Unschedulable = nil, true

	if _, err := l.kube.CoreV1().Nodes().Create(context.Background(), stray, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	got, err := listNodes(context.Background(), l.bootstrapper("thyra node list").opts)
	if err != nil {
		t.Fatal(err)
	}

	want := []listedNode{
		{Name: "node-1", Role: "controlplane", Address: "192.0.2.101", Talos: "v1.15.0", Kubernetes: "v1.35.2", State: "Ready", Plan: "none"},
		{Name: "node-2", Role: "worker", Address: "192.0.2.102", Kubernetes: "v1.35.2", State: "Ready", Plan: "none"},
		{Name: "node-9", Role: "worker", Address: "192.0.2.109", Kubernetes: "v1.35.2", State: "NotReady, cordoned"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}

	var table strings.Builder

	writeNodes(&table, got)

	if want := `
MACHINE  ROLE          ADDRESS      TALOS      KUBERNETES  NODE                SYNC
node-1   controlplane  192.0.2.101  v1.15.0    v1.35.2     Ready               none
node-2   worker        192.0.2.102  no answer  v1.35.2     Ready               none
node-9   worker        192.0.2.109  no answer  v1.35.2     NotReady, cordoned  not in git
`; "\n"+table.String() != want {
		t.Errorf("got\n%swant%s", table.String(), want)
	}
}
