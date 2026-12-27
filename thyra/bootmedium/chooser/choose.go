//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
)

const (
	// A machine without an installed Talos has nothing to choose. Its disks turn up one by one.
	disksWithin = 3 * time.Minute
	// noNetwork is how long the network may take to come up, with a switch that takes its time.
	noNetwork = time.Minute
	// noAnswer is how long Thyra may take to answer once there's a network.
	noAnswer = 15 * time.Second
	// refusals in a row mean that the computer is there, but that Thyra doesn't run.
	refusals = 3
)

// choose decides what an installed machine starts. It only returns if it leaves the machine to
// Talos.
func choose(conf *protocol.Config, say func(string, ...any)) error {
	var disks []disk

	for start := time.Now(); len(disks) == 0; time.Sleep(time.Second) {
		if time.Since(start) > disksWithin {
			return nil
		}

		var err error
		if disks, err = installed("/sys"); err != nil {
			return fmt.Errorf("couldn't look for an installed Talos: %w", err)
		}
	}

	time.Sleep(time.Second) // another disk with one may be a moment behind

	disks, err := installed("/sys")
	if err != nil {
		return err
	}

	say("Talos is installed on %s. Asking Thyra at %s what to do", names(disks), conf.URL)

	uuid, err := os.ReadFile("/sys/class/dmi/id/product_uuid")
	if err != nil {
		return err
	}

	c, err := newClient(conf, string(uuid), disks)
	if err != nil {
		return err
	}

	switch answer := c.ask(say); answer.Do {
	case protocol.Stay:
		say("Thyra wants this machine to stay here")

		return nil
	case protocol.Wipe:
		for _, name := range answer.Disks {
			i := slices.IndexFunc(disks, func(d disk) bool { return d.Name == name })
			if i < 0 {
				return fmt.Errorf("Thyra wants to wipe %s, which has no Talos on it", name)
			}

			say("Wiping %s, since you've asked Thyra to install this machine again", disks[i])

			if err := wipe(disks[i]); err != nil {
				return fmt.Errorf("couldn't wipe %s: %w", name, err)
			}
		}

		c.wiped()

		return restart(conf, say, "Restarting")
	}

	if len(disks) > 1 {
		return errors.New("Talos is on more than one disk, so we can't tell which one to start. Pick one in the firmware's boot menu")
	}

	entry, err := startNext(disks[0], conf)
	if err != nil {
		return fmt.Errorf("couldn't have the firmware start %s: %w", disks[0].Name, err)
	}

	return restart(conf, say, fmt.Sprintf("Restarting from %s (%s)", disks[0], entry))
}

// restart gives a person time to read why, first.
func restart(conf *protocol.Config, say func(string, ...any), why string) error {
	say("%s in %d seconds", why, conf.RestartAfter)
	time.Sleep(time.Duration(conf.RestartAfter) * time.Second)
	unix.Sync()

	return os.NewSyscallError("reboot", unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART))
}
