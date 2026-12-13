// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"strings"
	"testing"

	"github.com/yedidiaSch/pandion/internal/firewall"
)

func TestMarkRuleset_AddsGenerationCounterInsidePandionTable(t *testing.T) {
	rules := firewall.NFTables(firewall.Spec{AllowDNS: true, SSHFromCIDR: "1.2.3.4/32"})
	m, ok := markRuleset(rules, "pandion_gen_abc")
	if !ok {
		t.Fatal("marker not inserted")
	}
	if !strings.Contains(m, "table inet pandion {\n  counter pandion_gen_abc {\n  }\n") {
		t.Fatalf("marker not at the top of the pandion table:\n%s", m)
	}
	if strings.Replace(m, "  counter pandion_gen_abc {\n  }\n", "", 1) != rules {
		t.Fatal("marking changed the ruleset beyond the counter")
	}
	if _, ok := markRuleset("table ip other {\n}\n", "g"); ok {
		t.Fatal("marked a ruleset without the pandion table")
	}
}

func TestNewRulesetGen_UniqueAndNftSafe(t *testing.T) {
	a, b := newRulesetGen(), newRulesetGen()
	if a == b {
		t.Fatal("generations collide")
	}
	for _, r := range a {
		if !(r == '_' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			t.Fatalf("unsafe char %q in %s", r, a)
		}
	}
}
