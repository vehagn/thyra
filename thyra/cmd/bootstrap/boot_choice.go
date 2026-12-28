package bootstrap

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
	"github.com/vehagn/thyra/thyra/cmd/flash"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/ui"
)

// describeInstalled says in words which disks have an installed Talos.
func describeInstalled(disks []protocol.Disk) string {
	s := make([]string, len(disks))

	for i, d := range disks {
		parts := slices.DeleteFunc([]string{d.Model, flash.HumanSize(int64(d.Bytes)), ui.Prefixed("serial ", d.Serial)}, func(s string) bool { return s == "" }) //nolint:gosec // disk sizes fit
		s[i] = fmt.Sprintf("%s (%s)", d.Name, strings.Join(parts, ", "))
	}

	return strings.Join(s, " and ")
}

// mayWipe asks whether the disks that Talos is on may be wiped, on a machine that has started from
// its boot medium to be installed. With a no it starts its disk again, and we stop. Where we can't ask,
// it stays where it is, and sayStopped says what you can do.
func (b *bootstrapper) mayWipe(ctx context.Context, name string, a enrol.Asking) error {
	if !b.p.Interactive() {
		b.store.AnswerBoot(a, protocol.Answer{Do: protocol.Stay})

		return nil
	}

	what := name
	if name == "" { // it boots from the ISO that they share
		name, what = "The machine at "+a.RemoteAddr, "this machine"
	}

	ui.Info("%s has started from its boot medium, and Talos is already installed on %s", name, describeInstalled(a.Disks))
	b.p.ForgetTyped()

	ok, err := b.p.YesNo(fmt.Sprintf("Wipe %s, and install %s?", ui.Plural(len(a.Disks), "it", "them"), what), false)
	if err != nil {
		return err
	}

	if !ok {
		b.store.AnswerBoot(a, protocol.Answer{Do: protocol.Start})

		return fmt.Errorf("stopped. %s is left as it is, and starts from its disk", name)
	}

	if err := b.leaves(ctx, what); err != nil {
		return err
	}

	wipe := protocol.Answer{Do: protocol.Wipe}
	for _, d := range a.Disks {
		wipe.Disks = append(wipe.Disks, d.Name)
	}

	b.agreed = append(b.agreed, a.Disks...)
	b.store.AnswerBoot(a, wipe)
	ui.OK("%s wipes %s, and restarts from its boot medium", name, ui.Plural(len(a.Disks), "it", "them"))

	return nil
}

// allAgreed reports whether you've let us wipe every disk that the installs wipe, on this run. They were
// installed on then, and are empty now. A disk may have another name since the machine restarted.
func (b *bootstrapper) allAgreed(machines []*waitingMachine) bool {
	for _, w := range machines {
		_, matched, err := b.installDisks(w)
		if err != nil || len(w.hw.wipe) > 0 {
			return false
		}

		for _, d := range matched {
			if d.Serial == "" || !slices.ContainsFunc(b.agreed, func(a protocol.Disk) bool { return a.Serial == d.Serial }) {
				return false
			}
		}
	}

	return true
}

// leaves takes a machine that is installed again out of the cluster, if it was in it and couldn't do so
// itself.
func (b *bootstrapper) leaves(ctx context.Context, name string) error {
	leave := b.leaving[name]
	if leave == nil {
		return nil
	}

	delete(b.leaving, name)

	return leave(ctx)
}
