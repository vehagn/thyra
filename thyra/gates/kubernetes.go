package gates

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/jsonpath"
)

func checkNodes(ctx context.Context, c *Checker, _ Gate) (string, error) {
	if c.Kube == nil {
		return "", ErrNoKubernetes
	}

	list, err := c.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}

	if len(list.Items) == 0 {
		return "", errors.New("no nodes")
	}

	var notReady []string

	for _, n := range list.Items {
		if !NodeReady(&n) {
			notReady = append(notReady, n.Name)
		}
	}

	if len(notReady) > 0 {
		return "", fmt.Errorf("these nodes aren't Ready: %s", strings.Join(notReady, ", "))
	}

	return fmt.Sprintf("%d Ready", len(list.Items)), nil
}

// NodeReady reports whether a Kubernetes node is Ready.
func NodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}

	return false
}

func validateCondition(g Gate) error {
	if g.APIVersion == "" || g.Resource == "" || g.Object == "" || g.JSONPath == "" {
		return errors.New("condition needs apiVersion, resource, object and jsonPath")
	}

	_, err := parseJSONPath(g.JSONPath)

	return err
}

func checkCondition(ctx context.Context, c *Checker, g Gate) (string, error) {
	if c.Dynamic == nil {
		return "", ErrNoKubernetes
	}

	gv, err := schema.ParseGroupVersion(g.APIVersion)
	if err != nil {
		return "", err
	}

	res := c.Dynamic.Resource(gv.WithResource(g.Resource))

	var ri dynamic.ResourceInterface = res
	if g.Namespace != "" {
		ri = res.Namespace(g.Namespace)
	}

	obj, err := ri.Get(ctx, g.Object, metav1.GetOptions{})
	if err != nil {
		return "", err
	}

	jp, err := parseJSONPath(g.JSONPath)
	if err != nil {
		return "", err
	}

	var buf bytes.Buffer
	if err := jp.Execute(&buf, obj.Object); err != nil {
		return "", fmt.Errorf("%s: %w", g.JSONPath, err)
	}

	got := buf.String()
	if got != g.Equals {
		return "", fmt.Errorf("%s is %q, want %q", g.JSONPath, got, g.Equals)
	}

	return fmt.Sprintf("%s is %q", g.JSONPath, got), nil
}

func parseJSONPath(expr string) (*jsonpath.JSONPath, error) {
	if !strings.HasPrefix(expr, "{") {
		expr = "{" + expr + "}"
	}

	jp := jsonpath.New("gate").AllowMissingKeys(false)
	if err := jp.Parse(expr); err != nil {
		return nil, fmt.Errorf("jsonPath: %w", err)
	}

	return jp, nil
}
