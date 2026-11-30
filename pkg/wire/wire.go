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

// Package wire holds the request and reply shapes of the Attribution Service /v2 API at
// the pinned release (openapi.json info.version 2.0.0). Only the fields this server sends
// or reads are declared.
package wire

import (
	"bytes"
	"encoding/json"
)

// The observation sources this server sends. The pinned Blueprint collects only these two.
const (
	SourceApplog = "applog"
	SourceSyslog = "syslog"
)

// Entry is one element of an entry_timeseries observation body. The Service rejects any
// other key.
type Entry struct {
	// TS is nanoseconds since the epoch; nil leaves it to the Service.
	TS        *int64     `json:"ts,omitempty"`
	Body      string     `json:"body"`
	Resources []Resource `json:"resources,omitempty"`
}

// Resource names the node a syslog entry belongs to.
type Resource struct {
	Kind     string `json:"kind"`
	Hostname string `json:"hostname"`
}

// TimeInterval is an observation window. A nil bound is unbounded on that side.
type TimeInterval struct {
	Start *string `json:"start"`
	End   *string `json:"end"`
}

// ObservationContext is ObservationV2.context.
type ObservationContext struct {
	TimeInterval TimeInterval `json:"time_interval"`
	Source       string       `json:"source"`
}

// Observation is ObservationV2: the body is the JSON-encoded list of entries.
type Observation struct {
	Context ObservationContext `json:"context"`
	Body    string             `json:"body"`
}

// AttributorInfo is AttributorInfoV2, the create body.
type AttributorInfo struct {
	Workload Workload `json:"workload"`
	Metadata Metadata `json:"metadata"`
}

// Metadata is AttributorMetadata. Only agent is set; the rest are "".
type Metadata struct {
	Cluster string `json:"cluster"`
	Agent   string `json:"agent"`
	Tenant  string `json:"tenant"`
	Ruleset string `json:"ruleset"`
}

// Workload is AttributorWorkloadInfoV2 with the fields the Blueprint sends at the pin.
// srun_cmd and parameters are never sent, so the Service defaults apply.
type Workload struct {
	TimeLimit         *int64  `json:"time_limit,omitempty"`
	CancelledBy       *string `json:"cancelled_by,omitempty"`
	FailedNode        *string `json:"failed_node,omitempty"`
	ID                string  `json:"id"`
	Type              string  `json:"type"`
	Status            string  `json:"status"`
	Framework         string  `json:"framework"`
	Name              string  `json:"name"`
	Username          string  `json:"username"`
	JobStartTime      string  `json:"job_start_time"`
	Timezone          string  `json:"timezone"`
	JobEndTime        string  `json:"job_end_time"`
	InterestStartTime string  `json:"interest_start_time"`
	InterestEndTime   string  `json:"interest_end_time"`
	Scheduler         string  `json:"scheduler,omitempty"`
	Nodes             NodeMap `json:"nodes"`
}

// NodeMap is the node-to-ranks object. It keeps the manifest's node order on the wire, as
// a Python dict does, instead of Go's sorted map keys.
type NodeMap struct {
	Names []string
	Ranks [][]int
}

// MarshalJSON writes {"name": [ranks...], ...} in order.
func (m NodeMap) MarshalJSON() ([]byte, error) {
	var buffer bytes.Buffer

	buffer.WriteByte('{')

	for i, name := range m.Names {
		if i > 0 {
			buffer.WriteByte(',')
		}

		key, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}

		ranks, err := json.Marshal(m.Ranks[i])
		if err != nil {
			return nil, err
		}

		buffer.Write(key)
		buffer.WriteByte(':')
		buffer.Write(ranks)
	}

	buffer.WriteByte('}')

	return buffer.Bytes(), nil
}

// NewResponse is NewResponseV2, the 201 to a create.
type NewResponse struct {
	AttributorID string `json:"attributor_id"`
	ModelType    string `json:"model_type"`
}

// DuplicateAttributor is the 409 body to a create.
type DuplicateAttributor struct {
	ModelType string `json:"model_type"`
	AttID     string `json:"att_id"`
}

// ObservationResponse is ObservationResponseV2. observation_id is a Python hash: signed,
// and anywhere in the int64 range.
type ObservationResponse struct {
	Ingest        IngestSummary `json:"ingest"`
	ModelType     string        `json:"model_type"`
	ObservationID int64         `json:"observation_id"`
}

// IngestSummary is IngestSummaryV2.
type IngestSummary struct {
	Dropped  map[string]int64 `json:"dropped"`
	Accepted int64            `json:"accepted"`
}

// DuplicateObservation is the 409 body to an observation: delivered before.
type DuplicateObservation struct {
	ModelType string `json:"model_type"`
	ObsID     int64  `json:"obs_id"`
}

// Encode writes v as compact JSON without HTML escaping and without a trailing newline.
func Encode(v any) ([]byte, error) {
	var buffer bytes.Buffer

	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)

	if err := encoder.Encode(v); err != nil {
		return nil, err
	}

	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}
