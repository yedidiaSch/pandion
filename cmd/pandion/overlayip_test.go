// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yedidiaSch/pandion/internal/orchestrator"
)

// status --json carries each node's overlay IP, read from the local manifest and
// matched by public IP (provider node names differ from manifest names).
func TestStatusJSON_OverlayIPFromManifest(t *testing.T) {
	isolatedHome(t)
	man := clusterManifest{ID: "agent", Nodes: []nodeManifest{
		{Name: "a", IP: "1.2.3.4", OverlayIP: "10.77.0.1"},
		{Name: "b", IP: "5.6.7.8", OverlayIP: "10.77.0.2"},
	}}
	b, _ := json.Marshal(man)
	if err := os.MkdirAll(filepath.Dir(manifestPath("agent")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath("agent"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	clusters := []orchestrator.ClusterStatus{
		{ClusterID: "agent", Nodes: []orchestrator.NodeStatus{
			{Name: "pandion-agent--b", IP: "5.6.7.8"},
			{Name: "pandion-agent--a", IP: "1.2.3.4"},
			{Name: "stray", IP: "9.9.9.9"},
		}},
		{ClusterID: "nomanifest", Nodes: []orchestrator.NodeStatus{{Name: "x", IP: "4.4.4.4"}}},
	}
	fillOverlayIPs(clusters)

	var sb strings.Builder
	if err := renderStatusJSON(&sb, clusters, "EUR"); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Clusters []struct {
			Nodes []map[string]any `json:"nodes"`
		} `json:"clusters"`
	}
	if err := json.Unmarshal([]byte(sb.String()), &got); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"10.77.0.2", "10.77.0.1", ""}, {""}}
	for ci, c := range got.Clusters {
		for ni, n := range c.Nodes {
			v, present := n["overlay_ip"]
			if !present {
				t.Fatalf("cluster %d node %d: overlay_ip missing (must always be present)", ci, ni)
			}
			if v != want[ci][ni] {
				t.Errorf("cluster %d node %d: overlay_ip = %v, want %q", ci, ni, v, want[ci][ni])
			}
		}
	}
}
