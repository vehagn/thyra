// Package protocol is what a boot medium and Thyra say to each other about a machine that Talos is
// already installed on.
package protocol

// Path is where a boot medium asks, on Thyra's URL.
const Path = "/v1/boot"

// Config is what the boot medium of a machine knows about Thyra.
type Config struct {
	URL string `json:"url"`
	// CA is the certificate, in PEM, that Thyra's comes from; empty: a public one.
	CA    string `json:"ca,omitempty"`
	Token string `json:"token"`
	// RestartAfter is how many seconds a person gets to read why the machine restarts.
	RestartAfter int `json:"restartAfter"`
	// Wait is how many seconds Thyra has to answer, and 0 or less is until it does. Without it, the
	// machine doesn't wait for a Thyra that isn't running.
	Wait *int `json:"wait,omitempty"`
}

// Request is a machine that asks what to start.
type Request struct {
	UUID  string `json:"uuid"`
	Token string `json:"token"`
	// Start is another one each time the machine starts, so that it's wiped once for each yes.
	Start string `json:"start"`
	// Disks are those with an installed Talos.
	Disks []Disk `json:"disks"`
	// Wiped: it has done what Wipe asked for, and restarts.
	Wiped bool `json:"wiped,omitempty"`
}

// Disk is a disk of the machine.
type Disk struct {
	Name   string `json:"name"`
	Model  string `json:"model,omitempty"`
	Serial string `json:"serial,omitempty"`
	Bytes  uint64 `json:"bytes,omitempty"`
}

// What a machine may do.
const (
	Start = "disk" // start the disk, which is also what it does without an answer
	Wait  = "wait" // ask again in a moment
	Stay  = "stay" // stop here, as Talos does by itself
	Wipe  = "wipe" // wipe Answer.Disks and restart
)

// Answer is what Thyra says.
type Answer struct {
	Do string `json:"do"`
	// Disks are the names of the ones to wipe.
	Disks []string `json:"disks,omitempty"`
}
