package enrol

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
)

// askBoot is what a boot medium does on an installed machine.
func (e *testEnv) askBoot(req protocol.Request) protocol.Answer {
	e.t.Helper()

	body, err := json.Marshal(req)
	if err != nil {
		e.t.Fatal(err)
	}

	resp, err := e.srv.Client().Post(e.srv.URL+protocol.Path, "application/json", bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()

	var a protocol.Answer
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&a) != nil {
		e.t.Fatalf("%s: %s", protocol.Path, resp.Status)
	}

	return a
}

// An installed machine starts its disk unless we wait for it, and is wiped once for each yes.
func TestAskBoot(t *testing.T) {
	e := newTestEnv(t)
	req := protocol.Request{UUID: testUUID, Token: testNodeToken, Start: "one", Disks: []protocol.Disk{{Name: "nvme1n1"}}}

	want := func(what, do string, req protocol.Request) {
		t.Helper()

		if a := e.askBoot(req); a.Do != do {
			t.Errorf("%s: %q, want %q", what, a.Do, do)
		}
	}

	want("nobody waits for it", protocol.Start, req)

	e.store.Expect(func(uuid, hash string) bool { return uuid == testUUID && hash == HashToken(testNodeToken) })

	stranger := req
	stranger.Token = "another"
	want("with another token", protocol.Start, stranger)

	stranger.Token = ""
	want("without a token", protocol.Start, stranger)

	want("we wait for it", protocol.Wait, req)

	asks := e.store.Asking()
	if len(asks) != 1 || asks[0].Disks[0].Name != "nvme1n1" {
		t.Fatalf("asking: %+v", asks)
	}

	e.store.AnswerBoot(asks[0], protocol.Answer{Do: protocol.Wipe, Disks: []string{"nvme1n1"}})
	want("after a yes", protocol.Wipe, req)
	want("if the answer got lost", protocol.Wipe, req)

	again := req
	again.Start = "two"
	want("restarted, and still installed", protocol.Wait, again)

	// An answer to what it asked before it restarted is of no use.
	e.store.AnswerBoot(asks[0], protocol.Answer{Do: protocol.Wipe})
	want("a late yes", protocol.Wait, again)

	e.now = e.now.Add(askedWithin)

	if asks := e.store.Asking(); len(asks) != 0 {
		t.Errorf("it's off, but still asks: %+v", asks)
	}

	e.store.Expect(nil)

	again.Start = "three"
	want("we're done waiting", protocol.Start, again)

	resp, err := e.srv.Client().Post(e.srv.URL+protocol.Path, "application/json", strings.NewReader(`{"uuid":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("nonsense: %s", resp.Status)
	}
}
