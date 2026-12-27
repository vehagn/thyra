//go:build linux

package main

import (
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
)

const (
	esp  = "b64231b6-e81a-4a26-b3d0-016afa6b9aef"
	meta = "0c5a7c36-93a7-4c8c-9a55-7a7a35fd55f1"
)

func put(t *testing.T, path, data string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Talos is on the disk with a partition labelled META, and not on others.
func TestInstalled(t *testing.T) {
	sys := t.TempDir()
	add := func(name string, files map[string]string) {
		for f, data := range files {
			put(t, filepath.Join(sys, "block", name, f), data)
		}
	}

	add("mmcblk0", map[string]string{"size": "121634816\n"})
	add("nvme0n1", map[string]string{"size": "1000\n", "nvme0n1p1/partition": "1\n", "nvme0n1p1/uevent": "PARTNAME=ceph\n"})

	if disks, err := installed(sys); err != nil || len(disks) != 0 {
		t.Fatalf("before the install: %v, %v", disks, err)
	}

	add("nvme1n1", map[string]string{
		"size": "468862128\n", "device/model": "KINGSTON SEDC2000BM8240G   \n", "device/serial": "50026B\n", "queue/rotational": "0\n",
		"nvme1n1p1/partition": "1\n", "nvme1n1p1/start": "2048\n", "nvme1n1p1/size": "409600\n",
		"nvme1n1p1/uevent":    "DEVNAME=nvme1n1p1\nPARTNAME=EFI\nPARTUUID=" + strings.ToUpper(esp) + "\n",
		"nvme1n1p2/partition": "2\n", "nvme1n1p2/uevent": "PARTNAME=META\nPARTUUID=" + meta + "\n",
	})

	disks, err := installed(sys)
	if err != nil || len(disks) != 1 {
		t.Fatalf("%v, %v", disks, err)
	}

	want := protocol.Disk{Name: "nvme1n1", Model: "KINGSTON SEDC2000BM8240G", Serial: "50026B", Bytes: 468862128 * 512}
	if disks[0].Disk != want {
		t.Errorf("%+v, want %+v", disks[0].Disk, want)
	}

	if want := (part{dev: "nvme1n1p1", label: "EFI", uuid: esp, number: 1, start: 2048, sectors: 409600}); len(disks[0].parts) != 2 || disks[0].parts[0] != want {
		t.Errorf("%+v, want %+v", disks[0].parts, want)
	}
}

func installedDisk() disk {
	return disk{Disk: protocol.Disk{Name: "nvme1n1"}, parts: []part{
		{dev: "nvme1n1p1", label: "EFI", uuid: esp, number: 1, start: 2048, sectors: 409600}, {dev: "nvme1n1p2", label: "META", uuid: meta, number: 2},
	}}
}

// variable reads what we set, and checks that it's kept and for the firmware too.
func (f firmware) variable(t *testing.T, name string) []byte {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(f.dir, name))
	if err != nil {
		t.Fatal(err)
	}

	if a := binary.LittleEndian.Uint32(data); a != attributes {
		t.Errorf("%s has attributes %d", name, a)
	}

	return data[4:]
}

func TestStartNext(t *testing.T) {
	f, now := firmware{dir: t.TempDir()}, time.Unix(1_800_000_000, 0)

	if _, err := f.startNext(installedDisk(), now); err == nil || !strings.Contains(err.Error(), "none of its variables") {
		t.Errorf("without variables: %v", err)
	}

	other, err := newEntry(part{uuid: meta, number: 1})
	if err != nil {
		t.Fatal(err)
	}

	set := func(name string, data []byte) {
		put(t, filepath.Join(f.dir, name+"-"+global), "\x07\x00\x00\x00"+string(data))
	}
	// There's no BootCurrent: not every firmware has it.
	set("Boot0000", other)                     // another disk's
	set("Boot0001", []byte("x"))               // nothing we can read
	set("BootOrder", []byte{0, 0, 1, 0, 2, 0}) // and one that Linux doesn't show

	name, err := f.startNext(installedDisk(), now)
	if err != nil || name != "Boot0003, Talos (Thyra)" {
		t.Fatalf("%q, %v", name, err)
	}

	if next := f.variable(t, "BootNext-"+global); !slices.Equal(next, []byte{3, 0}) {
		t.Errorf("BootNext is %v", next)
	}

	if name, on := parseEntry(f.variable(t, "Boot0003-"+global)); name != entryName || on != esp {
		t.Errorf("the new entry is %q, on %s", name, on)
	}

	if order := f.variable(t, "BootOrder-"+global); !slices.Equal(order, []byte{0, 0, 1, 0, 2, 0}) {
		t.Errorf("the boot order has changed: %v", order)
	}

	// An entry that's there already is used, so that they don't pile up.
	for i := 1; i < circle; i++ {
		if name, err := f.startNext(installedDisk(), now.Add(time.Duration(i)*time.Minute)); err != nil || name != "Boot0003, Talos (Thyra)" {
			t.Fatalf("start %d: %q, %v", i+1, name, err)
		}
	}

	if _, err := f.startNext(installedDisk(), now.Add(circle*time.Minute)); err == nil || !strings.Contains(err.Error(), "Put the disk first in its boot order") {
		t.Errorf("in circles: %v", err)
	}

	if _, err := f.startNext(installedDisk(), now.Add(circleWithin)); err != nil {
		t.Errorf("a while later: %v", err)
	}

	// Starts that wait for Thyra are further apart.
	slow := firmware{dir: t.TempDir(), each: 10 * time.Minute}
	put(t, filepath.Join(slow.dir, "Boot0000-"+global), "\x07\x00\x00\x00"+string(other))

	for i := range circle + 1 {
		_, err := slow.startNext(installedDisk(), now.Add(time.Duration(i)*11*time.Minute))
		if stops := err != nil && strings.Contains(err.Error(), "6 times in 65 minutes"); stops != (i == circle) || err != nil && !stops {
			t.Errorf("slow start %d: %v", i+1, err)
		}
	}

	// A clock that was wrong is no reason to stop.
	if _, err := f.startNext(installedDisk(), now.Add(-24*time.Hour)); err != nil {
		t.Errorf("the day before: %v", err)
	}

	d := installedDisk()
	d.parts = d.parts[1:]

	if _, err := f.startNext(d, now.Add(-24*time.Hour)); err == nil || !strings.Contains(err.Error(), "no EFI partition") {
		t.Errorf("without an EFI partition: %v", err)
	}
}

// What the firmware has can be cut off anywhere.
func TestParseEntry(t *testing.T) {
	entry, err := newEntry(installedDisk().parts[0])
	if err != nil {
		t.Fatal(err)
	}

	for n := range entry {
		if _, on := parseEntry(entry[:n]); on != "" && on != esp {
			t.Errorf("the first %d bytes: %s", n, on)
		}
	}

	for _, s := range []string{"", "x", strings.Repeat("z", 36), esp[:35]} {
		if _, err := guidBytes(s); err == nil {
			t.Errorf("%q is a UUID", s)
		}
	}
}

func TestAsk(t *testing.T) {
	var (
		got     []protocol.Request
		answers []string
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.Request
		if r.URL.Path != protocol.Path || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Errorf("it asked for %s", r.URL)
		}

		got = append(got, req)

		do := answers[0]
		answers = answers[1:]

		if do == "" {
			http.NotFound(w, r)

			return
		}

		_ = json.NewEncoder(w).Encode(protocol.Answer{Do: do})
	}))
	defer srv.Close()

	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	ask := func(conf protocol.Config, with ...string) (string, string) {
		t.Helper()

		got, answers = nil, with

		c, err := newClient(&conf, "UUID\n", []disk{installedDisk()})
		if err != nil {
			t.Fatal(err)
		}

		c.every, c.remind = time.Millisecond, 20*time.Millisecond
		if c.noAnswer = 50 * time.Millisecond; c.patient {
			c.noAnswer = 200 * time.Millisecond
		}

		var said strings.Builder

		a := c.ask(func(s string, _ ...any) { said.WriteString(s + "\n") })

		return a.Do, said.String()
	}

	conf := protocol.Config{URL: srv.URL + "/", CA: ca, Token: "token"}

	if do, said := ask(conf, protocol.Wait, protocol.Wait, protocol.Wipe); do != protocol.Wipe || strings.Count(said, "Waiting") != 1 {
		t.Errorf("told to wait, then to wipe: %q, %s", do, said)
	}

	if len(got) != 3 || got[0].Start == "" || got[0].Start != got[2].Start || got[0].UUID != "uuid" || got[0].Token != "token" || got[0].Disks[0].Name != "nvme1n1" {
		t.Errorf("it asked %+v", got)
	}

	start := got[0].Start

	if do, _ := ask(conf, protocol.Start); do != protocol.Start || got[0].Start == start {
		t.Errorf("told to start the disk: %q, start %s, before it %s", do, got[0].Start, start)
	}

	if do, _ := ask(conf, ""); do != protocol.Start {
		t.Errorf("an older Thyra: %q", do)
	}

	// Someone else at Thyra's address is no Thyra.
	stranger := conf
	stranger.CA = ""

	if do, _ := ask(stranger); do != protocol.Start || len(got) > 0 {
		t.Errorf("another certificate: %q, and it sent %+v", do, got)
	}

	// When you've said how long to wait, only Thyra decides before that.
	patient, minute, forever := conf, 60, 0

	for _, patient.Wait = range []*int{&minute, &forever} {
		if do, said := ask(patient, "", "", "", protocol.Wait, protocol.Wipe); do != protocol.Wipe || !strings.Contains(said, "Waiting for Thyra") {
			t.Errorf("waiting for %d s: %q, %s", *patient.Wait, do, said)
		}
	}

	srv.Close()

	began := time.Now()

	patient.Wait = &minute
	if do, said := ask(patient); do != protocol.Start || time.Since(began) < 200*time.Millisecond || strings.Count(said, "Waiting for Thyra") < 2 {
		t.Errorf("Thyra isn't running, and we wait: %q after %s, %s", do, time.Since(began), said)
	}

	if do, said := ask(conf); do != protocol.Start || !strings.Contains(said, "doesn't answer") {
		t.Errorf("Thyra isn't running: %q, %s", do, said)
	}
}

func TestClearEnds(t *testing.T) {
	file := filepath.Join(t.TempDir(), "disk")
	put(t, file, strings.Repeat("x", 2*ends+10))

	if err := clearEnds(file); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	zeros := strings.Repeat("\x00", ends)
	if len(data) != 2*ends+10 || string(data[:ends]) != zeros || string(data[ends:ends+10]) != "xxxxxxxxxx" || string(data[ends+10:]) != zeros {
		t.Error("both ends should be empty, and nothing between them")
	}
}
