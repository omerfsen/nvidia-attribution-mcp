// Copyright (c) 2026, Omer Sen.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package entries

import (
	"crypto/rand"
	"encoding/hex"
	"strings"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/isotime"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// Agent is metadata.agent: nvidia-attribution-mcp/<version>/<128-bit random hex>. The
// random part makes every create body unique, so this server's session IDs never collide
// with each other's or with the Blueprint's. agent never reaches the Service's job info.
func Agent(version string) string {
	var nonce [16]byte

	_, _ = rand.Read(nonce[:])

	return "nvidia-attribution-mcp/" + version + "/" + hex.EncodeToString(nonce[:])
}

// Info is the create body for a row, as the Blueprint's _build_attributor_info at the pin
// builds it, with three listed differences: name is the row id, username is "", and agent
// is this server's. Node names are lowercased (the Service compares them verbatim after
// lowercasing its input), and node i gets ranks [i*gpn, (i+1)*gpn).
func Info(row *logroot.Row, agent string) wire.AttributorInfo {
	start, end := isotime.FormatPython(row.Start), isotime.FormatPython(row.End)

	nodes := wire.NodeMap{Names: make([]string, len(row.Nodes)), Ranks: make([][]int, len(row.Nodes))}
	for i, node := range row.Nodes {
		ranks := make([]int, row.GPUsPerNode)
		for k := range ranks {
			ranks[k] = i*row.GPUsPerNode + k
		}

		nodes.Names[i], nodes.Ranks[i] = strings.ToLower(node), ranks
	}

	return wire.AttributorInfo{
		Workload: wire.Workload{
			ID:                row.ID,
			Type:              row.WorkloadType,
			Status:            row.State,
			Framework:         row.Framework,
			Name:              row.ID,
			Username:          "",
			JobStartTime:      start,
			Timezone:          row.Timezone,
			JobEndTime:        end,
			InterestStartTime: start,
			InterestEndTime:   end,
			Nodes:             nodes,
			Scheduler:         row.Scheduler,
			FailedNode:        row.FailedNode,
			CancelledBy:       row.CancelledBy,
			TimeLimit:         row.TimeLimit,
		},
		Metadata: wire.Metadata{Cluster: "", Agent: agent, Tenant: "", Ruleset: ""},
	}
}

// Context is the observation context for a source: unbounded for applog, the job window
// for syslog (the Blueprint's DEFAULT_TIME_INTERVAL).
func Context(row *logroot.Row, source string) wire.ObservationContext {
	if source == wire.SourceApplog {
		return wire.ObservationContext{Source: source}
	}

	start, end := isotime.FormatPython(row.Start), isotime.FormatPython(row.End)

	return wire.ObservationContext{Source: source, TimeInterval: wire.TimeInterval{Start: &start, End: &end}}
}
