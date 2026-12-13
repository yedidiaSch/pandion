// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	gossh "golang.org/x/crypto/ssh"

	envssh "github.com/yedidiaSch/pandion/internal/ssh"
)

// conntrackPrimeCmd loads a throwaway table that uses a conntrack expression, so
// the kernel starts tracking connections BEFORE the real ruleset is applied.
//
// Why: on a fresh node nothing uses conntrack yet. The SSH connection that runs
// `nft -f` was opened untracked, so once the ruleset (which relies on
// `ct state established`) goes live, conntrack picks that connection up
// mid-stream and its next outbound packet is classified NEW. The output chain has
// no rule for it and answers with a TCP reset, so the session dies before
// reporting an exit status even though the ruleset loaded fine. Priming on its
// own connection means the apply connection is tracked from its SYN, and the
// ruleset's `flush ruleset` removes this table atomically with the swap.
const conntrackPrimeCmd = "nft add table inet pandion_ct && " +
	"nft add chain inet pandion_ct prime '{ type filter hook output priority 0; policy accept; }' && " +
	"nft add rule inet pandion_ct prime ct state new counter"

// markRuleset adds a uniquely named counter object to the pandion table, so a
// reconnect can prove THIS ruleset is live (nft -f is one atomic transaction:
// if the marker exists, the whole ruleset loaded).
func markRuleset(rules, gen string) (string, bool) {
	const head = "table inet pandion {\n"
	i := strings.Index(rules, head)
	if i < 0 {
		return rules, false
	}
	j := i + len(head)
	return rules[:j] + "  counter " + gen + " {\n  }\n" + rules[j:], true
}

func newRulesetGen() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "pandion_gen_" + hex.EncodeToString(b)
}

// applyFirewall loads an nftables ruleset on a node over SSH. It primes
// conntrack first, and if the apply session is lost without an exit status it
// reconnects and checks the ruleset's marker before reporting failure: a real
// failure (nft exits non-zero, or the marker is absent) stays an error.
func applyFirewall(ctx context.Context, addr string, signer gossh.Signer, pinned gossh.PublicKey, rules string) (string, error) {
	// best-effort: an old nft without these features still gets the apply below
	_, _ = envssh.Run(ctx, addr, "root", signer, pinned, conntrackPrimeCmd)

	gen := newRulesetGen()
	marked, ok := markRuleset(rules, gen)
	out, err := envssh.Run(ctx, addr, "root", signer, pinned, "echo "+b64(marked)+" | base64 -d | nft -f -")
	if err == nil {
		return out, nil
	}
	var exitErr *gossh.ExitError
	if errors.As(err, &exitErr) || !ok {
		return out, err // nft ran and failed, or nothing to verify against
	}
	// the session ended without an exit status: verify on a fresh connection
	if _, verr := envssh.Run(ctx, addr, "root", signer, pinned, "nft list counter inet pandion "+gen+" >/dev/null"); verr == nil {
		return out, nil
	}
	return out, fmt.Errorf("%w (reconnected, but the new ruleset is not live)", err)
}
