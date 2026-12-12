// Package mirror is what Thyra publishes in the cluster it runs in: the Cluster, Machines
// and RolloutPolicy of the commit it follows, as thyroros.dev objects with a status.
//
// They are a mirror, never an input. Their spec is a copy of what is in git, which Thyra
// has verified and decoded strictly; changing an object changes nothing on a machine,
// Thyra overwrites it on its next pass, and the chart's ValidatingAdmissionPolicy lets
// only Thyra's ServiceAccount write them. Thyra never reads them back.
//
// The CRDs in charts/thyra/crds are generated from these types (just thyra crds).
//
// +groupName=thyroros.dev
// +versionName=v1alpha1
package mirror

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

//go:generate go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0 crd paths=. output:crd:dir=../../../charts/thyra/crds

// Group and version of the objects.
const (
	Group   = "thyroros.dev"
	Version = "v1alpha1"
)

// ManagedBy is the label value on every object Thyra publishes.
const ManagedBy = "thyra"

// Condition types, in the kstatus shape that Flux and Argo CD read.
const (
	// ConditionReady: the machines run the commit Thyra follows.
	ConditionReady = "Ready"
	// ConditionReconciling: a change is on its way (waiting for a sync, or rolling out).
	ConditionReconciling = "Reconciling"
	// ConditionStalled: Thyra can't go on by itself (a refused commit, a failed rollout).
	ConditionStalled = "Stalled"
)

// Cluster is the cluster's cluster.yaml at the commit Thyra follows, with where the
// cluster stands.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=tcluster,categories=thyra
// +kubebuilder:printcolumn:name="Talos",type=string,JSONPath=`.spec.talos.version`
// +kubebuilder:printcolumn:name="Head",type=string,JSONPath=`.status.head`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Lent until",type=string,JSONPath=`.status.lentUntil`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Cluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec is cluster.yaml's spec, as committed.
	// +kubebuilder:pruning:PreserveUnknownFields
	Spec runtime.RawExtension `json:"spec,omitempty"`

	Status ClusterStatus `json:"status,omitempty"`
}

// ClusterStatus is where the cluster stands.
type ClusterStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Commit is the branch head Thyra follows, verified or not; Head is it, short.
	Commit string `json:"commit,omitempty"`
	Head   string `json:"head,omitempty"`
	// Subject and Signer of that commit.
	Subject string `json:"subject,omitempty"`
	Signer  string `json:"signer,omitempty"`
	// Applied is the last commit synced in full.
	Applied string `json:"applied,omitempty"`
	// Phase: idle, waiting_for_sync, refused, paused, running, blocked, done or failed.
	Phase string `json:"phase,omitempty"`
	// Rollout is the last or current sync.
	Rollout *Rollout `json:"rollout,omitempty"`
	// Gates are the health gates' last answers.
	Gates []Gate `json:"gates,omitempty"`
	// LentUntil is when the lent secrets bundle goes back; empty while Thyra is locked.
	LentUntil *metav1.Time `json:"lentUntil,omitempty"`
	// Error is why Thyra can't plan or sync, if it can't.
	Error string `json:"error,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Rollout is a sync's progress.
type Rollout struct {
	Commit  string       `json:"commit,omitempty"`
	State   string       `json:"state,omitempty"`
	Machine string       `json:"machine,omitempty"`
	Step    string       `json:"step,omitempty"`
	Done    []string     `json:"done,omitempty"`
	Error   string       `json:"error,omitempty"`
	Started *metav1.Time `json:"started,omitempty"`
	Updated *metav1.Time `json:"updated,omitempty"`
}

// Gate is one health gate's last answer.
type Gate struct {
	Name   string `json:"name"`
	Type   string `json:"type,omitempty"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Machine is one machines/<name>.yaml at the commit Thyra follows, with where the
// machine stands.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=tmachine,categories=thyra
// +kubebuilder:printcolumn:name="Role",type=string,JSONPath=`.spec.role`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.spec.address`
// +kubebuilder:printcolumn:name="Talos",type=string,JSONPath=`.status.talosVersion`
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=`.status.action`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Machine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec is machines/<name>.yaml's spec, as committed, patches included.
	// +kubebuilder:pruning:PreserveUnknownFields
	Spec runtime.RawExtension `json:"spec,omitempty"`

	Status MachineStatus `json:"status,omitempty"`
}

// MachineStatus is where a machine stands.
type MachineStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Action is what a sync of the head would do: none, install, apply, upgrade or remove.
	Action string `json:"action,omitempty"`
	// Reasons for it, e.g. the Talos version or the installer changed.
	Reasons []string `json:"reasons,omitempty"`
	// Enrolment is pending, approved or enrolled while Thyra has seen the machine ask
	// for its config since it started.
	Enrolment string `json:"enrolment,omitempty"`
	// TalosVersion, SchematicID and Installer it was installed or last upgraded with.
	TalosVersion string `json:"talosVersion,omitempty"`
	SchematicID  string `json:"schematicId,omitempty"`
	Installer    string `json:"installer,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// RolloutPolicy is rollout.yaml at the commit Thyra follows.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=trollout,categories=thyra
// +kubebuilder:printcolumn:name="Paused",type=boolean,JSONPath=`.spec.paused`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type RolloutPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec is rollout.yaml's spec, as committed.
	// +kubebuilder:pruning:PreserveUnknownFields
	Spec runtime.RawExtension `json:"spec,omitempty"`

	Status RolloutPolicyStatus `json:"status,omitempty"`
}

// RolloutPolicyStatus says which generation Thyra has seen.
type RolloutPolicyStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// ClusterList, MachineList and RolloutPolicyList are the lists of the kinds.
//
// +kubebuilder:object:root=true
type ClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Cluster `json:"items"`
}

// +kubebuilder:object:root=true
type MachineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Machine `json:"items"`
}

// +kubebuilder:object:root=true
type RolloutPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RolloutPolicy `json:"items"`
}
