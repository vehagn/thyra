package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v4"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/api/mirror"
	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/state"
)

// The mirror's resources.
var (
	gvrClusters        = schema.GroupVersionResource{Group: mirror.Group, Version: mirror.Version, Resource: "clusters"}
	gvrMachines        = schema.GroupVersionResource{Group: mirror.Group, Version: mirror.Version, Resource: "machines"}
	gvrRolloutPolicies = schema.GroupVersionResource{Group: mirror.Group, Version: mirror.Version, Resource: "rolloutpolicies"}
)

const (
	labelManagedBy = "app.kubernetes.io/managed-by"
	labelCluster   = "thyroros.dev/cluster"
	annotCommit    = "thyroros.dev/commit"
	// eventNamespace is where Events about cluster-scoped objects go.
	eventNamespace = "default"
	// publishEvery is how often the status is brought up to date during a sync.
	publishEvery = 10 * time.Second
)

// publisher writes the status mirror (package mirror) into the cluster Thyra runs in:
// the commit's Cluster, Machines and RolloutPolicy, their status, and Events for each
// rollout step. Output only: nothing it writes is ever read back.
type publisher struct {
	dyn      dynamic.Interface
	kube     kubernetes.Interface
	log      *slog.Logger
	instance string
	now      func() time.Time

	mu       sync.Mutex
	sent     map[string]string // kind/name (+"/status") → hash of what was last written
	uids     map[string]types.UID
	gens     map[string]int64
	conds    map[string][]metav1.Condition
	cluster  string
	machines map[string]string // name → uuid, from the last spec written
	missing  time.Time         // the CRDs aren't there: not before then again
	stepKey  string
	headKey  string
}

func newPublisher(dyn dynamic.Interface, kube kubernetes.Interface, log *slog.Logger) *publisher {
	host, _ := os.Hostname()

	return &publisher{
		dyn: dyn, kube: kube, log: log, instance: host, now: time.Now,
		sent: map[string]string{}, uids: map[string]types.UID{}, gens: map[string]int64{},
		conds: map[string][]metav1.Condition{}, machines: map[string]string{},
	}
}

// off reports whether the CRDs were missing a short while ago.
func (p *publisher) off() bool { return p.now().Before(p.missing) }

// crdsMissing notes that the server doesn't know the kinds: the chart's CRDs aren't
// installed. Thyra goes on without the mirror, and looks again in two minutes.
func (p *publisher) crdsMissing(err error) bool {
	if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return false
	}

	var status apierrors.APIStatus
	if errors.As(err, &status) && status.Status().Details != nil && status.Status().Details.Name != "" {
		return false // an object, not the resource
	}

	if p.missing.IsZero() || !p.off() {
		p.log.Info("status mirror off: the thyroros.dev CRDs aren't installed (they come with the chart)")
	}

	p.missing = p.now().Add(2 * time.Minute)

	return true
}

// specs writes the commit's Cluster, Machines and RolloutPolicy from dir, the commit's
// folder Thyra planned from, and removes the Machines that are gone from it.
func (p *publisher) specs(ctx context.Context, dir, commit string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.off() || dir == "" {
		return
	}

	if err := p.writeSpecs(ctx, dir, commit); err != nil && !p.crdsMissing(err) {
		p.log.Warn("status mirror: spec", "err", err)
	}
}

func (p *publisher) writeSpecs(ctx context.Context, dir, commit string) error {
	clusters, err := v1alpha1.DecodeFile(filepath.Join(dir, render.ClusterFile), v1alpha1.KindCluster,
		func() *v1alpha1.Cluster { return &v1alpha1.Cluster{} })
	if err != nil || len(clusters) != 1 {
		return err
	}

	c := clusters[0]
	p.cluster = c.Metadata.Name

	if err := p.apply(ctx, gvrClusters, v1alpha1.KindCluster, c.Metadata.Name, c.Spec, commit); err != nil {
		return err
	}

	files, _ := filepath.Glob(filepath.Join(dir, render.MachinesFolder, "*.yaml"))
	names := map[string]string{}

	for _, f := range files {
		ms, err := v1alpha1.DecodeFile(f, v1alpha1.KindMachine, func() *v1alpha1.Machine { return &v1alpha1.Machine{} })
		if err != nil {
			return err
		}

		for _, m := range ms {
			names[m.Metadata.Name] = m.Spec.UUID

			if err := p.apply(ctx, gvrMachines, v1alpha1.KindMachine, m.Metadata.Name, m.Spec, commit); err != nil {
				return err
			}
		}
	}

	p.machines = names

	var policies []string

	if rp, err := v1alpha1.DecodeFile(filepath.Join(dir, gates.File), v1alpha1.KindRolloutPolicy,
		func() *v1alpha1.RolloutPolicy { return &v1alpha1.RolloutPolicy{} }); err == nil {
		for _, r := range rp {
			policies = append(policies, r.Metadata.Name)

			if err := p.apply(ctx, gvrRolloutPolicies, v1alpha1.KindRolloutPolicy, r.Metadata.Name, r.Spec, commit); err != nil {
				return err
			}
		}
	}

	if err := p.prune(ctx, gvrMachines, v1alpha1.KindMachine, func(n string) bool { _, ok := names[n]; return ok }); err != nil {
		return err
	}

	if err := p.prune(ctx, gvrRolloutPolicies, v1alpha1.KindRolloutPolicy, func(n string) bool { return slices.Contains(policies, n) }); err != nil {
		return err
	}

	return p.prune(ctx, gvrClusters, v1alpha1.KindCluster, func(n string) bool { return n == p.cluster })
}

// asJSON turns a spec, written for YAML, into what Kubernetes stores: the same field
// names as in git, a Machine's patches included.
func asJSON(v any) (map[string]any, error) {
	data, err := v1alpha1.Marshal(v)
	if err != nil {
		return nil, err
	}

	var y any
	if err := yaml.Unmarshal(data, &y); err != nil {
		return nil, err
	}

	j, err := json.Marshal(y)
	if err != nil {
		return nil, err
	}

	out := map[string]any{}
	if err := json.Unmarshal(j, &out); err != nil {
		return nil, err
	}

	return out, nil
}

func hashOf(v any) string {
	data, _ := json.Marshal(v)
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

// apply writes one object's spec, with server-side apply as field manager thyra, unless
// it is what was written last.
func (p *publisher) apply(ctx context.Context, gvr schema.GroupVersionResource, kind, name string, spec any, commit string) error {
	s, err := asJSON(spec)
	if err != nil {
		return err
	}

	obj := map[string]any{
		"apiVersion": mirror.Group + "/" + mirror.Version,
		"kind":       kind,
		"metadata": map[string]any{
			"name":        name,
			"labels":      map[string]any{labelManagedBy: mirror.ManagedBy, labelCluster: p.cluster},
			"annotations": map[string]any{annotCommit: commit},
		},
		"spec": s,
	}

	key := kind + "/" + name

	h := hashOf(obj)
	if p.sent[key] == h {
		return nil
	}

	res, err := p.dyn.Resource(gvr).Apply(ctx, name, &unstructured.Unstructured{Object: obj},
		metav1.ApplyOptions{FieldManager: mirror.ManagedBy, Force: true})
	if err != nil {
		return err
	}

	p.sent[key], p.uids[key], p.gens[key] = h, res.GetUID(), res.GetGeneration()

	return nil
}

// prune deletes the objects Thyra published that the commit no longer has.
func (p *publisher) prune(ctx context.Context, gvr schema.GroupVersionResource, kind string, keep func(string) bool) error {
	list, err := p.dyn.Resource(gvr).List(ctx, metav1.ListOptions{LabelSelector: labelManagedBy + "=" + mirror.ManagedBy})
	if err != nil {
		return err
	}

	for _, o := range list.Items {
		if keep(o.GetName()) {
			continue
		}

		if err := p.dyn.Resource(gvr).Delete(ctx, o.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}

		key := kind + "/" + o.GetName()
		delete(p.sent, key)
		delete(p.sent, key+"/status")
		delete(p.uids, key)
		delete(p.conds, key)
	}

	return nil
}

// view is what the status is made of: the watcher's latest plan and rollout, the state
// folder, the machine table and the lend.
type view struct {
	plan      *plan.Plan
	rollout   *state.Rollout
	err       string
	state     *state.State
	enrolment map[string]string // uuid → pending, approved or enrolled
	lentUntil time.Time
}

// status writes every object's status, and Events for what changed.
func (p *publisher) status(ctx context.Context, v view) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.off() || p.cluster == "" || v.plan == nil {
		return
	}

	if err := p.writeStatus(ctx, v); err != nil && !p.crdsMissing(err) {
		p.log.Warn("status mirror: status", "err", err)
	}
}

func (p *publisher) writeStatus(ctx context.Context, v view) error {
	pl, ro := v.plan, v.rollout
	phase := pl.Phase

	if ro != nil && ro.Phase != "" {
		phase = ro.Phase
	}

	errText := firstOf(v.err, pl.Error)
	if ro != nil {
		errText = firstOf(errText, ro.Error)
	}

	cs := mirror.ClusterStatus{
		ObservedGeneration: p.gens[v1alpha1.KindCluster+"/"+p.cluster],
		Commit:             pl.Hash, Head: short(pl.Hash), Subject: pl.Subject, Signer: pl.Signer,
		Applied: pl.Applied, Phase: phase, Error: errText,
	}

	gs := pl.Gates
	if ro != nil {
		cs.Rollout = &mirror.Rollout{
			Commit: ro.Commit, State: ro.Phase, Machine: ro.Node, Step: ro.Step, Done: ro.Done, Error: ro.Error,
			Started: metaTime(ro.Started), Updated: metaTime(ro.Updated),
		}

		if len(ro.Gates) > 0 {
			gs = ro.Gates
		}
	}

	for _, g := range gs {
		cs.Gates = append(cs.Gates, mirror.Gate{Name: g.Name, Type: g.Kind, OK: g.OK, Detail: g.Detail})
	}

	if !v.lentUntil.IsZero() {
		cs.LentUntil = metaTime(v.lentUntil)
	}

	cs.Conditions = p.conditions(v1alpha1.KindCluster+"/"+p.cluster, clusterConditions(phase, v.err))

	if err := p.applyStatus(ctx, gvrClusters, v1alpha1.KindCluster, p.cluster, cs); err != nil {
		return err
	}

	actions := map[string]plan.Machine{}
	for _, m := range pl.Machines {
		actions[m.Name] = m
	}

	for name, uuid := range p.machines {
		m, planned := actions[name]

		ms := mirror.MachineStatus{
			ObservedGeneration: p.gens[v1alpha1.KindMachine+"/"+name],
			Action:             m.Action, Reasons: m.Reasons, Enrolment: v.enrolment[uuid],
		}

		if v.state != nil {
			if sm, ok := v.state.Machines[name]; ok {
				ms.TalosVersion, ms.SchematicID, ms.Installer = sm.TalosVersion, sm.SchematicID, sm.Installer
			}
		}

		rolling := ro != nil && ro.Node == name && (ro.Phase == state.PhaseRunning || ro.Phase == state.PhaseBlocked)
		ms.Conditions = p.conditions(v1alpha1.KindMachine+"/"+name, machineConditions(planned, m.Action, rolling, ro))

		if err := p.applyStatus(ctx, gvrMachines, v1alpha1.KindMachine, name, ms); err != nil {
			return err
		}
	}

	p.events(ctx, pl, ro, phase)

	return nil
}

// applyStatus writes one object's status, unless it is what was written last. An object
// that isn't there (its spec not written yet) is skipped.
func (p *publisher) applyStatus(ctx context.Context, gvr schema.GroupVersionResource, kind, name string, status any) error {
	s, err := asStatusJSON(status)
	if err != nil {
		return err
	}

	obj := map[string]any{
		"apiVersion": mirror.Group + "/" + mirror.Version,
		"kind":       kind,
		"metadata":   map[string]any{"name": name},
		"status":     s,
	}

	key := kind + "/" + name + "/status"

	h := hashOf(obj)
	if p.sent[key] == h {
		return nil
	}

	_, err = p.dyn.Resource(gvr).ApplyStatus(ctx, name, &unstructured.Unstructured{Object: obj},
		metav1.ApplyOptions{FieldManager: mirror.ManagedBy, Force: true})
	if apierrors.IsNotFound(err) && !p.crdsMissingQuiet(err) {
		return nil
	}

	if err != nil {
		return err
	}

	p.sent[key] = h

	return nil
}

// crdsMissingQuiet: a NotFound that names the object (not the resource) is an object
// not written yet.
func (p *publisher) crdsMissingQuiet(err error) bool {
	var status apierrors.APIStatus

	return !errors.As(err, &status) || status.Status().Details == nil || status.Status().Details.Name == ""
}

func asStatusJSON(v any) (map[string]any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}

	out := map[string]any{}

	return out, json.Unmarshal(data, &out)
}

// conditions keeps each condition's lastTransitionTime while its status stays.
func (p *publisher) conditions(key string, want []metav1.Condition) []metav1.Condition {
	old := p.conds[key]
	now := metav1.NewTime(p.now().Truncate(time.Second))

	for i := range want {
		want[i].LastTransitionTime = now

		for _, o := range old {
			if o.Type == want[i].Type && o.Status == want[i].Status {
				want[i].LastTransitionTime = o.LastTransitionTime
			}
		}
	}

	p.conds[key] = want

	return want
}

func cond(t string, s metav1.ConditionStatus, reason, msg string) metav1.Condition {
	return metav1.Condition{Type: t, Status: s, Reason: reason, Message: msg}
}

// clusterConditions are Ready, Reconciling and Stalled for a phase.
func clusterConditions(phase, planErr string) []metav1.Condition {
	t, f := metav1.ConditionTrue, metav1.ConditionFalse

	if planErr != "" {
		return []metav1.Condition{
			cond(mirror.ConditionReady, metav1.ConditionUnknown, "PlanFailed", truncate(planErr, 1000)),
			cond(mirror.ConditionReconciling, f, "PlanFailed", ""),
			cond(mirror.ConditionStalled, t, "PlanFailed", truncate(planErr, 1000)),
		}
	}

	switch phase {
	case state.PhaseIdle, state.PhaseDone:
		return []metav1.Condition{
			cond(mirror.ConditionReady, t, "Synced", "the machines run the commit Thyra follows"),
			cond(mirror.ConditionReconciling, f, "Synced", ""),
			cond(mirror.ConditionStalled, f, "Synced", ""),
		}
	case state.PhaseWaitingForSync:
		return []metav1.Condition{
			cond(mirror.ConditionReady, f, "WaitingForSync", "a verified commit has changes: thyra sync, or thyra unlock, applies them"),
			cond(mirror.ConditionReconciling, t, "WaitingForSync", "a verified commit has changes"),
			cond(mirror.ConditionStalled, f, "WaitingForSync", ""),
		}
	case state.PhaseRunning, state.PhaseBlocked:
		reason := "RollingOut"
		if phase == state.PhaseBlocked {
			reason = "WaitingForGates"
		}

		return []metav1.Condition{
			cond(mirror.ConditionReady, f, reason, "a sync is under way"),
			cond(mirror.ConditionReconciling, t, reason, "a sync is under way"),
			cond(mirror.ConditionStalled, f, reason, ""),
		}
	case state.PhasePaused:
		return []metav1.Condition{
			cond(mirror.ConditionReady, f, "Paused", "rollout.yaml says paused"),
			cond(mirror.ConditionReconciling, f, "Paused", ""),
			cond(mirror.ConditionStalled, f, "Paused", ""),
		}
	case state.PhaseRefused:
		return []metav1.Condition{
			cond(mirror.ConditionReady, f, "CommitRefused", "the branch head isn't signed by a key Thyra trusts"),
			cond(mirror.ConditionReconciling, f, "CommitRefused", ""),
			cond(mirror.ConditionStalled, t, "CommitRefused", "the branch head isn't signed by a key Thyra trusts"),
		}
	default: // failed
		return []metav1.Condition{
			cond(mirror.ConditionReady, f, "RolloutFailed", "the last sync failed; a new commit or a new unlock tries again"),
			cond(mirror.ConditionReconciling, f, "RolloutFailed", ""),
			cond(mirror.ConditionStalled, t, "RolloutFailed", "the last sync failed"),
		}
	}
}

// machineConditions are a machine's Ready and Reconciling.
func machineConditions(planned bool, action string, rolling bool, ro *state.Rollout) []metav1.Condition {
	t, f := metav1.ConditionTrue, metav1.ConditionFalse

	ready := cond(mirror.ConditionReady, t, "Synced", "it runs the commit Thyra follows")

	switch {
	case !planned:
		ready = cond(mirror.ConditionReady, metav1.ConditionUnknown, "NotPlanned", "no plan for it yet")
	case action != plan.ActionNone && action != "":
		ready = cond(mirror.ConditionReady, f, titleCase(action), "a sync would "+action+" it")
	}

	rec := cond(mirror.ConditionReconciling, f, ready.Reason, "")
	if rolling {
		rec = cond(mirror.ConditionReconciling, t, "RollingOut", "step "+ro.Step)
	}

	return []metav1.Condition{ready, rec}
}

// events records rollout steps on Machines, and new heads and rollout ends on the
// Cluster.
func (p *publisher) events(ctx context.Context, pl *plan.Plan, ro *state.Rollout, phase string) {
	if key := pl.Hash + "/" + pl.Phase; key != p.headKey {
		if p.headKey != "" || pl.Phase == state.PhaseRefused {
			switch pl.Phase {
			case state.PhaseRefused:
				p.event(ctx, v1alpha1.KindCluster, p.cluster, corev1.EventTypeWarning, "CommitRefused", truncate(pl.Error, 500))
			default:
				if strings.SplitN(p.headKey, "/", 2)[0] != pl.Hash {
					p.event(ctx, v1alpha1.KindCluster, p.cluster, corev1.EventTypeNormal, "NewCommit",
						short(pl.Hash)+" "+pl.Subject+" (signed by "+pl.Signer+")")
				}
			}
		}

		p.headKey = key
	}

	if ro == nil {
		return
	}

	key := ro.Commit + "/" + ro.Phase + "/" + ro.Node + "/" + ro.Step
	if key == p.stepKey {
		return
	}

	first := p.stepKey == ""
	p.stepKey = key

	if first {
		return // what was going on before Thyra started is in the status
	}

	switch ro.Phase {
	case state.PhaseRunning, state.PhaseBlocked:
		if ro.Node != "" {
			p.event(ctx, v1alpha1.KindMachine, ro.Node, corev1.EventTypeNormal, titleCase(strings.ReplaceAll(ro.Step, "_", " ")),
				short(ro.Commit)+": "+ro.Step+" ("+phase+")")
		}
	case state.PhaseDone:
		p.event(ctx, v1alpha1.KindCluster, p.cluster, corev1.EventTypeNormal, "RolloutDone",
			short(ro.Commit)+" is on every machine ("+strings.Join(ro.Done, ", ")+")")
	case state.PhaseFailed:
		obj, name := v1alpha1.KindCluster, p.cluster
		if ro.Node != "" {
			if _, ok := p.machines[ro.Node]; ok {
				obj, name = v1alpha1.KindMachine, ro.Node
			}
		}

		p.event(ctx, obj, name, corev1.EventTypeWarning, "RolloutFailed", short(ro.Commit)+": "+truncate(ro.Error, 500))
	}
}

func (p *publisher) event(ctx context.Context, kind, name, typ, reason, msg string) {
	uid, ok := p.uids[kind+"/"+name]
	if !ok || p.kube == nil {
		return
	}

	now := metav1.NewTime(p.now())
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{GenerateName: strings.ToLower(name) + ".", Namespace: eventNamespace},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: mirror.Group + "/" + mirror.Version, Kind: kind, Name: name, UID: uid,
		},
		Reason: strings.ReplaceAll(reason, " ", ""), Message: msg, Type: typ,
		FirstTimestamp: now, LastTimestamp: now, Count: 1,
		Source: corev1.EventSource{Component: "thyra", Host: p.instance},
	}

	if _, err := p.kube.CoreV1().Events(eventNamespace).Create(ctx, ev, metav1.CreateOptions{}); err != nil {
		p.log.Warn("status mirror: event", "err", err)
	}
}

func metaTime(t time.Time) *metav1.Time {
	if t.IsZero() {
		return nil
	}

	m := metav1.NewTime(t.UTC().Truncate(time.Second))

	return &m
}

func short(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}

	return hash
}

func firstOf(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}

	return ""
}

func titleCase(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}

	return strings.Join(words, "")
}

// publisher is the status mirror for thyra serve --publish: auto writes it when Thyra
// runs in the cluster, true also from a workstation with --kubeconfig.
func (o *gitOptions) publisher(mode string, log *slog.Logger) (*publisher, error) {
	switch mode {
	case "false", "off", "no":
		return nil, nil
	case "auto", "":
		if os.Getenv("KUBERNETES_SERVICE_HOST") == "" {
			return nil, nil
		}
	case "true", "on", "yes":
	default:
		return nil, fmt.Errorf("--publish is auto, true or false, not %q", mode)
	}

	kube, dyn, err := o.kube()
	if err != nil {
		return nil, err
	}

	if kube == nil {
		return nil, errors.New("--publish=true needs the cluster: --kubeconfig, or Thyra running in it")
	}

	log.Info("status mirror on: thyroros.dev Cluster, Machines and RolloutPolicy")

	return newPublisher(dyn, kube, log), nil
}
