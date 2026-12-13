// SPDX-License-Identifier: AGPL-3.0-or-later

package hetzner

import "testing"

func TestImageID(t *testing.T) {
	if id, ok := imageID("187654321"); !ok || id != 187654321 {
		t.Fatalf("snapshot id: %d %v", id, ok)
	}
	for _, s := range []string{"", "ubuntu-24.04", "0", "-1"} {
		if _, ok := imageID(s); ok {
			t.Errorf("imageID(%q) = true, want false", s)
		}
	}
}
