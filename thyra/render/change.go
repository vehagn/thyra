package render

import (
	"slices"

	"github.com/siderolabs/talos/pkg/machinery/config"
	coreconfig "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	"github.com/siderolabs/talos/pkg/machinery/constants"
)

// Change is what a rollout has to know of a machine's next config, next to the one it runs with.
type Change struct {
	// Network: its links, addresses, DNS or the like change.
	Network bool
	// Issuer is the one in the tokens that the cluster's pods have, if the API server would no
	// longer accept it. Talos takes the endpoint for it, so it changes with that one.
	Issuer string
	// Encryption are the volumes that would be encrypted, or no longer be. Talos only does that when it
	// makes them. It takes the config anyway, and can't open the volume after the next restart.
	Encryption []string
}

// Compare compares a machine's next config to the one it runs with.
func Compare(live, next []byte) (Change, error) {
	was, err := configloader.NewFromBytes(live)
	if err != nil {
		return Change{}, err
	}

	will, err := configloader.NewFromBytes(next)
	if err != nil {
		return Change{}, err
	}

	before, err := networkPart(was)
	if err != nil {
		return Change{}, err
	}

	after, err := networkPart(will)

	return Change{Network: !slices.Equal(before, after), Issuer: droppedIssuer(was, will), Encryption: otherEncryption(was, will)}, err
}

// otherEncryption are the volumes that both configs have, and only one of them encrypts.
func otherEncryption(was, will config.Provider) []string {
	before, after := encrypted(was), encrypted(will)

	var out []string

	for name, now := range after {
		if then, ok := before[name]; ok && then != now {
			out = append(out, name)
		}
	}

	slices.Sort(out)

	return out
}

// encrypted says of each volume in a config whether it's encrypted. Every machine has STATE and
// EPHEMERAL, also if the config doesn't mention them.
func encrypted(cfg config.Provider) map[string]bool {
	out := map[string]bool{}

	for _, name := range []string{constants.StatePartitionLabel, constants.EphemeralPartitionLabel} {
		v, _ := cfg.Volumes().ByName(name)
		out[name] = v.Encryption() != nil ||
			cfg.Machine() != nil && cfg.Machine().SystemDiskEncryption().Get(name) != nil
	}

	for _, v := range cfg.UserVolumeConfigs() {
		out[v.Name()] = v.Encryption() != nil
	}

	for _, v := range cfg.RawVolumeConfigs() {
		out[v.Name()] = v.Encryption() != nil
	}

	return out
}

func networkPart(cfg config.Provider) ([]string, error) {
	docs := []coreconfig.Document{withNetwork(&v1alpha1.Config{MachineConfig: &v1alpha1.MachineConfig{}}, cfg.RawV1Alpha1(), true)}

	for _, d := range cfg.Documents() {
		if inNetwork(d) {
			docs = append(docs, d)
		}
	}

	parts := make([]string, len(docs))

	for i, d := range docs {
		text, err := encoder.NewEncoder(d, encoder.WithComments(encoder.CommentsDisabled)).Encode()
		if err != nil {
			return nil, err
		}

		parts[i] = string(text)
	}

	slices.Sort(parts)

	return parts, nil
}

// droppedIssuer only knows the document for it, which control plane nodes have from Talos 1.15 on.
func droppedIssuer(was, will config.Provider) string {
	live, ok := was.K8sServiceAccountConfig().(*k8s.KubeServiceAccountConfigV1Alpha1)
	if !ok {
		return ""
	}

	next, ok := will.K8sServiceAccountConfig().(*k8s.KubeServiceAccountConfigV1Alpha1)
	if !ok {
		return ""
	}

	issuer, accepted := live.IssuerURL(), append(next.AcceptedIssuers(), next.IssuerURL())
	audience := func(a string) bool { return slices.Contains(next.APIAudiences(), a) }

	if slices.Contains(accepted, issuer) && slices.ContainsFunc(live.APIAudiences(), audience) {
		return ""
	}

	return issuer
}
