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

package logroot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/isotime"
)

// Row limits.
const (
	MaxRows = 10000
	// MaxRowBytes bounds one row as written: 4096 nodes of the longest name take about 1 MiB.
	MaxRowBytes     = 2 << 20
	MaxNodes        = 4096
	MaxGPUsPerNode  = 64
	MaxSpan         = 366 * 24 * time.Hour
	MaxTimeLimit    = 1_000_000_000
	maxTimezoneName = 64
)

// The row patterns. id is also the tools' job argument.
var (
	JobPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	attemptPattern   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)
	NodePattern      = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,251}[A-Za-z0-9])?$`)
	statePattern     = regexp.MustCompile(`^[A-Za-z_]{1,32}$`)
	labelPattern     = regexp.MustCompile(`^[A-Za-z0-9_.-]{0,32}$`)
	cancelledPattern = regexp.MustCompile(`^[A-Za-z0-9_.@-]{1,64}$`)
	timezonePattern  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)
)

// Reasons a row is skipped. A row's content is never returned, only these counts.
const (
	ReasonNotObject       = "not_an_object"
	ReasonUnknownKey      = "unknown_key"
	ReasonBadID           = "bad_id"
	ReasonDuplicateID     = "duplicate_id"
	ReasonBadJobID        = "bad_job_id"
	ReasonBadAttemptID    = "bad_attempt_id"
	ReasonBadTime         = "bad_time"
	ReasonBadSpan         = "bad_span"
	ReasonBadNodes        = "bad_nodes"
	ReasonNoGPUsPerNode   = "no_gpus_per_node"
	ReasonBadGPUsPerNode  = "bad_gpus_per_node"
	ReasonBadState        = "bad_state"
	ReasonBadLabel        = "bad_workload_label"
	ReasonBadScheduler    = "unsupported_scheduler"
	ReasonBadTimezone     = "bad_timezone"
	ReasonBadTimeLimit    = "bad_time_limit"
	ReasonBadFailedNode   = "bad_failed_node"
	ReasonBadCancelledBy  = "bad_cancelled_by"
	ReasonBadGPUCount     = "bad_gpu_count"
	ReasonTooManyRows     = "too_many_rows"
	ReasonRowTooLarge     = "row_too_large"
	TimezoneSourceGiven   = "given"
	TimezoneSourceDerived = "derived"
)

// Row is one checked contexts.json row: one job the tools can name.
type Row struct {
	Start time.Time
	End   time.Time
	// LineZone is where offsetless syslog times are read: the row's timezone, or else the
	// fixed offset of end_time (the Blueprint's _line_timezone).
	LineZone       *time.Location
	TimeLimit      *int64
	GPUCount       *int64
	FailedNode     *string // lowercased
	CancelledBy    *string // sent, never returned
	ID             string
	JobID          string
	AttemptID      string
	State          string
	WorkloadType   string
	Framework      string
	Scheduler      string // "slurm", "kueue" or "" (not sent)
	SchedulerGiven string // as written, for describe_job
	Timezone       string // the IANA key sent to the Service
	TimezoneSource string
	Nodes          []string // as written; the syslog directory names
	GPUsPerNode    int
	GPUsGiven      bool
}

// Index is a loaded contexts.json.
type Index struct {
	byID    map[string]*Row
	Skipped map[string]int
	Rows    []*Row // in file order
}

// Job returns the row for an id.
func (x *Index) Job(id string) (*Row, bool) {
	row, ok := x.byID[id]
	return row, ok
}

// SkippedReasons lists the skip counts sorted by reason.
func (x *Index) SkippedReasons() []ReasonCount {
	return sortedCounts(x.Skipped)
}

// ReasonCount is one {reason, count}.
type ReasonCount struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

func sortedCounts(counts map[string]int) []ReasonCount {
	out := make([]ReasonCount, 0, len(counts))
	for reason, count := range counts {
		out = append(out, ReasonCount{Reason: reason, Count: count})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Reason < out[j].Reason })

	return out
}

var allowedKeys = map[string]bool{
	"id": true, "job_id": true, "attempt_id": true, "start_time": true, "end_time": true, "nodes": true,
	"gpus_per_node": true, "state": true, "workload_type": true, "workload_framework": true, "scheduler": true,
	"timezone": true, "time_limit": true, "failed_node": true, "cancelled_by": true, "gpu_count": true,
	// Accepted, never read, sent or returned.
	"name": true, "user_name": true, "std_out": true, "std_err": true,
}

// ParseContexts reads contexts.json: a list of rows, or {"contexts": [...]}. Only invalid
// JSON or a wrong top-level shape is an error; a bad row is skipped and counted.
//
// The rows are read one at a time, so what a load costs is bounded by one row, not by the
// file: a row past MaxRows is only checked as JSON and counted, and a row over MaxRowBytes is
// skipped before it is decoded. Decoding a whole 16 MiB file into one tree first cost up to
// 0.9 GiB for some shapes.
func ParseContexts(raw []byte, defaultGPUsPerNode int) (*Index, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()

	index := &Index{byID: map[string]*Row{}, Skipped: map[string]int{}, Rows: []*Row{}}
	counts := map[string]int{}

	var rows []*Row

	// readList reads the rows of a list whose '[' was just read.
	readList := func() error {
		// One buffer for every row: Unmarshal into a json.RawMessage reuses it.
		var item json.RawMessage

		for i := 0; decoder.More(); i++ {
			if err := decoder.Decode(&item); err != nil {
				return fmt.Errorf("contexts.json is not valid JSON: %w", err)
			}

			switch {
			case i >= MaxRows:
				index.Skipped[ReasonTooManyRows]++
				continue
			case len(item) > MaxRowBytes:
				index.Skipped[ReasonRowTooLarge]++
				continue
			}

			var value any
			if err := strictUnmarshal(item, &value); err != nil {
				return fmt.Errorf("contexts.json is not valid JSON: %w", err)
			}

			row, reason := parseRow(value, defaultGPUsPerNode)
			if reason != "" {
				index.Skipped[reason]++
				continue
			}

			counts[row.ID]++
			rows = append(rows, row)
		}

		return expectDelim(decoder, ']')
	}

	shape := errors.New(`contexts.json must be a list of rows or an object with a "contexts" list`)

	first, err := decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("contexts.json is not valid JSON: %w", err)
	}

	switch first {
	case json.Delim('['):
		if err := readList(); err != nil {
			return nil, err
		}
	case json.Delim('{'):
		found := false

		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, fmt.Errorf("contexts.json is not valid JSON: %w", err)
			}

			if key != "contexts" {
				var skip json.RawMessage
				if err := decoder.Decode(&skip); err != nil {
					return nil, fmt.Errorf("contexts.json is not valid JSON: %w", err)
				}

				continue
			}

			if found {
				return nil, errors.New(`contexts.json has more than one "contexts" key`)
			}

			found = true

			if err := expectDelim(decoder, '['); err != nil {
				return nil, err
			}

			if err := readList(); err != nil {
				return nil, err
			}
		}

		if !found {
			return nil, shape
		}

		if err := expectDelim(decoder, '}'); err != nil {
			return nil, err
		}
	default:
		return nil, shape
	}

	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("contexts.json is not valid JSON: data after the JSON value")
	}

	// An id given twice is ambiguous: every copy is refused.
	for _, row := range rows {
		if counts[row.ID] > 1 {
			index.Skipped[ReasonDuplicateID]++
			continue
		}

		index.Rows = append(index.Rows, row)
		index.byID[row.ID] = row
	}

	return index, nil
}

// expectDelim reads the next token and refuses anything but want. In a list or an object,
// a value of another shape where a list belongs is the wrong top-level shape.
func expectDelim(decoder *json.Decoder, want json.Delim) error {
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("contexts.json is not valid JSON: %w", err)
	}

	if token != want {
		return errors.New(`contexts.json must be a list of rows or an object with a "contexts" list`)
	}

	return nil
}

// strictUnmarshal decodes one JSON value with numbers kept exact, and refuses trailing data.
func strictUnmarshal(raw []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()

	if err := decoder.Decode(v); err != nil {
		return err
	}

	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("data after the JSON value")
	}

	return nil
}

func parseRow(item any, defaultGPUsPerNode int) (*Row, string) {
	fields, ok := item.(map[string]any)
	if !ok {
		return nil, ReasonNotObject
	}

	for key := range fields {
		if !allowedKeys[key] {
			return nil, ReasonUnknownKey
		}
	}

	row := &Row{}

	id, ok := fields["id"].(string)
	if !ok || !JobPattern.MatchString(id) {
		return nil, ReasonBadID
	}

	row.ID = id

	row.JobID = id
	if value, present := fields["job_id"]; present {
		text, ok := value.(string)
		if !ok || !JobPattern.MatchString(text) {
			return nil, ReasonBadJobID
		}

		row.JobID = text
	}

	row.AttemptID = "0"
	if value, present := fields["attempt_id"]; present {
		text, ok := value.(string)
		if !ok || !attemptPattern.MatchString(text) {
			return nil, ReasonBadAttemptID
		}

		row.AttemptID = text
	}

	if reason := parseTimes(row, fields); reason != "" {
		return nil, reason
	}

	if reason := parseNodes(row, fields); reason != "" {
		return nil, reason
	}

	if reason := parseGPUs(row, fields, defaultGPUsPerNode); reason != "" {
		return nil, reason
	}

	if reason := parseLabels(row, fields); reason != "" {
		return nil, reason
	}

	if reason := parseTimezone(row, fields); reason != "" {
		return nil, reason
	}

	if reason := parseOptional(row, fields); reason != "" {
		return nil, reason
	}

	return row, ""
}

func parseTimes(row *Row, fields map[string]any) string {
	start, ok1 := fields["start_time"].(string)
	end, ok2 := fields["end_time"].(string)

	if !ok1 || !ok2 {
		return ReasonBadTime
	}

	var ok bool

	if row.Start, ok = isotime.ParseRFC3339(start); !ok {
		return ReasonBadTime
	}

	if row.End, ok = isotime.ParseRFC3339(end); !ok {
		return ReasonBadTime
	}

	if row.End.Before(row.Start) || row.End.Sub(row.Start) > MaxSpan {
		return ReasonBadSpan
	}

	return ""
}

func parseNodes(row *Row, fields map[string]any) string {
	list, ok := fields["nodes"].([]any)
	if !ok || len(list) == 0 || len(list) > MaxNodes {
		return ReasonBadNodes
	}

	seen := make(map[string]bool, len(list))
	row.Nodes = make([]string, 0, len(list))

	for _, item := range list {
		name, ok := item.(string)
		if !ok || !NodePattern.MatchString(name) || seen[strings.ToLower(name)] {
			return ReasonBadNodes
		}

		seen[strings.ToLower(name)] = true
		row.Nodes = append(row.Nodes, name)
	}

	return ""
}

func parseGPUs(row *Row, fields map[string]any, defaultGPUsPerNode int) string {
	value, present := fields["gpus_per_node"]
	if !present {
		if defaultGPUsPerNode == 0 {
			return ReasonNoGPUsPerNode
		}

		row.GPUsPerNode = defaultGPUsPerNode

		return ""
	}

	n, ok := integer(value, 1, MaxGPUsPerNode)
	if !ok {
		return ReasonBadGPUsPerNode
	}

	row.GPUsPerNode, row.GPUsGiven = int(n), true

	return ""
}

func parseLabels(row *Row, fields map[string]any) string {
	row.State = "UNKNOWN"
	if value, present := fields["state"]; present {
		text, ok := value.(string)
		if !ok || !statePattern.MatchString(text) {
			return ReasonBadState
		}

		row.State = text
	}

	for key, target := range map[string]*string{"workload_type": &row.WorkloadType, "workload_framework": &row.Framework} {
		if value, present := fields[key]; present {
			text, ok := value.(string)
			if !ok || !labelPattern.MatchString(text) {
				return ReasonBadLabel
			}

			*target = text
		}
	}

	if value, present := fields["scheduler"]; present {
		text, ok := value.(string)
		if !ok {
			return ReasonBadScheduler
		}

		switch text {
		case "slurm", "kueue":
			row.Scheduler = text
		case "static", "":
			// Not sent, as the Blueprint does at the pin.
		default:
			// kai: Service 2.0.0 raises NotImplementedError (HTTP 500) at attribution.
			return ReasonBadScheduler
		}

		row.SchedulerGiven = text
	}

	return ""
}

func parseTimezone(row *Row, fields map[string]any) string {
	if value, present := fields["timezone"]; present && value != nil && value != "" {
		name, ok := value.(string)
		if !ok || len(name) > maxTimezoneName || !timezonePattern.MatchString(name) || name == "Local" ||
			strings.Contains(name, "..") {
			return ReasonBadTimezone
		}

		zone, err := time.LoadLocation(name)
		if err != nil {
			return ReasonBadTimezone
		}

		row.Timezone, row.TimezoneSource, row.LineZone = name, TimezoneSourceGiven, zone

		return ""
	}

	// The Blueprint's _service_timezone_name for fixed offsets.
	_, startOffset := row.Start.Zone()
	_, endOffset := row.End.Zone()

	if startOffset != endOffset || startOffset%3600 != 0 {
		return ReasonBadTimezone
	}

	hours := startOffset / 3600

	switch {
	case hours == 0:
		row.Timezone = "UTC"
	case hours > 0:
		// POSIX Etc/GMT signs are inverted: UTC+5 is Etc/GMT-5.
		row.Timezone = fmt.Sprintf("Etc/GMT-%d", hours)
	default:
		row.Timezone = fmt.Sprintf("Etc/GMT+%d", -hours)
	}

	if _, err := time.LoadLocation(row.Timezone); err != nil {
		return ReasonBadTimezone
	}

	row.TimezoneSource = TimezoneSourceDerived
	row.LineZone = time.FixedZone("", endOffset)

	return ""
}

func parseOptional(row *Row, fields map[string]any) string {
	if value, present := fields["time_limit"]; present && value != nil {
		n, ok := integer(value, 0, MaxTimeLimit)
		if !ok {
			return ReasonBadTimeLimit
		}

		row.TimeLimit = &n
	}

	if value, present := fields["gpu_count"]; present && value != nil {
		n, ok := integer(value, 0, 1<<53)
		if !ok {
			return ReasonBadGPUCount
		}

		row.GPUCount = &n
	}

	if value, present := fields["failed_node"]; present {
		name, ok := value.(string)
		if !ok || !containsFold(row.Nodes, name) {
			return ReasonBadFailedNode
		}

		lower := strings.ToLower(name)
		row.FailedNode = &lower
	}

	if value, present := fields["cancelled_by"]; present {
		text, ok := value.(string)
		if !ok || !cancelledPattern.MatchString(text) {
			return ReasonBadCancelledBy
		}

		row.CancelledBy = &text
	}

	return ""
}

func containsFold(nodes []string, name string) bool {
	for _, node := range nodes {
		if strings.EqualFold(node, name) && NodePattern.MatchString(name) {
			return true
		}
	}

	return false
}

// integer reads a JSON integer (no fraction, no exponent) within [low, high].
func integer(value any, low, high int64) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok || strings.ContainsAny(string(number), ".eE") {
		return 0, false
	}

	n, err := number.Int64()
	if err != nil || n < low || n > high {
		return 0, false
	}

	return n, true
}
