// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package schematic

import "testing"

// IDs the Image Factory returned for these schematics.
func TestKnownIDs(t *testing.T) {
	for _, tc := range []struct{ name, yaml, id string }{
		{"vanilla", "customization: {}\n", "376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"},
		{"extensions", `customization:
  systemExtensions:
    officialExtensions:
      - siderolabs/intel-ucode
      - siderolabs/i915
      - siderolabs/realtek-firmware
`, "611c46fd514a0cbc412c3945e3a9b1c8ff49f3408a9ada6c170e936ad97cbe6d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Unmarshal([]byte(tc.yaml))
			if err != nil {
				t.Fatal(err)
			}

			id, err := s.ID()
			if err != nil {
				t.Fatal(err)
			}

			if id != tc.id {
				t.Errorf("ID = %s, want %s", id, tc.id)
			}
		})
	}
}

func TestUnknownField(t *testing.T) {
	if _, err := Unmarshal([]byte("customization:\n  extensions: []\n")); err == nil {
		t.Error("an unknown field was accepted")
	}
}
