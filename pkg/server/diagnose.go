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

package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/entries"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/svcclient"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/verdict"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// SessionOut says what became of the Service session.
type SessionOut struct {
	Deleted    string `json:"deleted" jsonschema:"deleted, pending (the DELETE did not finish; the Service completes or expires it), lost (the Service no longer had it), not_created, or unknown (a create whose reply never arrived)"`
	AgeSeconds int    `json:"age_seconds" jsonschema:"how old the verdict is; 0 for a fresh one"`
	Opened     bool   `json:"opened" jsonschema:"this call opened a Service session"`
	Cached     bool   `json:"cached" jsonschema:"served from the cache; no session was opened"`
}

type auditRecord struct {
	outcome      string
	kind         string
	attributorID string
	session      string
	bytesSent    int64
	sent         int
	failed       int
	duplicate    int
	cacheHit     bool
}

// logDiagnose writes the one audit line every diagnose attempt gets, refusals included.
func (s *Server) logDiagnose(ctx context.Context, in DiagnoseInput, record auditRecord, start time.Time) {
	if logged, ok := ctx.Value(auditedKey{}).(*atomic.Bool); ok {
		logged.Store(true)
	}

	if record.session == "" {
		record.session = string(svcclient.SessionNotCreated)
	}

	s.audit.Info("diagnose",
		"tool", "attribution_diagnose_job", "job", in.Job, "sources", in.Sources, "max_symptoms", in.MaxSymptoms,
		"include_demoted", in.IncludeDemoted, "outcome", record.outcome, "kind", record.kind,
		"attributor_id", record.attributorID, "bytes_sent", record.bytesSent, "observations_sent", record.sent,
		"observations_failed", record.failed, "observations_duplicate", record.duplicate, "session", record.session,
		"cache_hit", record.cacheHit, "duration_ms", time.Since(start).Milliseconds())
}

func wantSources(in []string) logroot.Sources {
	if len(in) == 0 {
		return logroot.Sources{Applog: true, Syslog: true}
	}

	var out logroot.Sources

	for _, source := range in {
		switch source {
		case wire.SourceApplog:
			out.Applog = true
		case wire.SourceSyslog:
			out.Syslog = true
		}
	}

	return out
}

func sourceNames(sources logroot.Sources) []string {
	out := []string{}
	if sources.Applog {
		out = append(out, wire.SourceApplog)
	}

	if sources.Syslog {
		out = append(out, wire.SourceSyslog)
	}

	return out
}

// cacheKey covers everything that could change the verdict or its evidence: the row, the
// files' windows and hashes, what was skipped, the sources, the Service version and this
// server's version.
func (s *Server) cacheKey(row *logroot.Row, inv *logroot.Inventory, sources []string, serviceVersion string) string {
	info, _ := wire.Encode(entries.Info(row, ""))
	hash := sha256.New()

	write := func(parts ...string) {
		for _, part := range parts {
			hash.Write([]byte(strconv.Itoa(len(part))))
			hash.Write([]byte{':'})
			hash.Write([]byte(part))
		}
	}

	write(string(info), strconv.Itoa(row.GPUsPerNode), serviceVersion, s.config.Version)
	write(sources...)

	for _, f := range inv.Files() {
		write(f.Source, f.Node, f.RelPath(), strconv.FormatInt(f.WindowStart, 10), strconv.FormatInt(f.WindowLen, 10),
			hex.EncodeToString(f.SHA256[:]))
	}

	// What was not sent changes partial and the warnings, so a new skip is a new key.
	write("warnings", strconv.Itoa(inv.WarningsDropped))

	for _, w := range inv.Warnings {
		write(w.Resource, w.Kind)
	}

	return hex.EncodeToString(hash.Sum(nil))
}

func (s *Server) handleDiagnose(ctx context.Context, _ *mcp.CallToolRequest, in DiagnoseInput) (
	*mcp.CallToolResult, *DiagnoseOutput, error,
) {
	start := s.config.Now()

	if !s.diagnosing.TryLock() {
		s.logDiagnose(ctx, in, auditRecord{outcome: "refused_busy"}, start)

		return nil, nil, refuse("busy", "a diagnosis is already running and this server does not queue them; "+
			"call again when it ends (attribution_service_status shows running)")
	}
	defer s.diagnosing.Unlock()

	s.running.Store(true)
	defer s.running.Store(false)

	s.inFlight.Add(1)
	defer s.inFlight.Done()

	row, err := s.job(in.Job)
	if err != nil {
		s.logDiagnose(ctx, in, auditRecord{outcome: "refused_unknown_job"}, start)
		return nil, nil, err
	}

	sources := wantSources(in.Sources)
	names := sourceNames(sources)

	if err := ctx.Err(); err != nil {
		s.logDiagnose(ctx, in, auditRecord{outcome: "cancelled"}, start)
		return nil, nil, refuse(string(svcclient.KindCancelled), svcclient.Hint(svcclient.KindCancelled))
	}

	inv := s.root.Inventory(row, sources)
	s.root.Hash(inv)

	serviceVersion, _, err := s.client.Version(ctx)
	if err != nil {
		s.logDiagnose(ctx, in, auditRecord{outcome: "failed", kind: string(svcclient.KindOf(err))}, start)
		return nil, nil, serviceError("attribution_diagnose_job", err)
	}

	key := s.cacheKey(row, inv, names, serviceVersion)

	if cached, ok := s.cache.serve(key, func(d *Diagnosis) bool { return !lostToService(d.View) }); ok {
		s.logDiagnose(ctx, in, auditRecord{outcome: "ok", cacheHit: true, session: "not_created"}, start)

		session := SessionOut{Deleted: string(svcclient.SessionNotCreated), Cached: true,
			AgeSeconds: int(s.config.Now().Sub(cached.At).Seconds())}

		out, err := s.renderDiagnosis(cached, in, session, true)

		return nil, out, err
	}

	if !s.diagnose.Allow() {
		s.logDiagnose(ctx, in, auditRecord{outcome: "refused_interval"}, start)

		return nil, nil, refuse("rate_limited", fmt.Sprintf("at most one new diagnosis every %d seconds; try again "+
			"in %d seconds (a repeat over unchanged files is served from the cache at once while the Service answers)",
			int(s.config.Settings.DiagnoseInterval.Seconds()), max(1, s.diagnoseWait())))
	}

	info, err := wire.Encode(entries.Info(row, entries.Agent(s.config.Version)))
	if err != nil {
		s.logDiagnose(ctx, in, auditRecord{outcome: "failed", kind: "unexpected"}, start)
		return nil, nil, serviceError("attribution_diagnose_job", err)
	}

	connector := entries.NewConnector(s.root, inv)
	outcome := &svcclient.Outcome{}

	// A panic from here on (the connector, the decode, the projection) still gets the audit
	// line of what reached the Service: its attributor ID and what became of the session.
	// The panic then goes on to the panic guard. Diagnose's DELETE has run by then.
	logged := false

	defer func() {
		if recovered := recover(); recovered != nil {
			if !logged {
				record := recordOf(outcome)
				record.outcome, record.kind = "failed", kindUnexpected
				s.logDiagnose(ctx, in, record, start)
			}

			panic(recovered)
		}
	}()

	outcome, err = s.client.Diagnose(ctx, svcclient.Plan{Info: info, Next: connector.Next, Outcome: outcome})
	record := recordOf(outcome)

	if err != nil {
		record.outcome, record.kind = "failed", string(svcclient.KindOf(err))
		s.logDiagnose(ctx, in, record, start)

		return nil, nil, serviceError("attribution_diagnose_job", err)
	}

	resp, err := verdict.Decode(outcome.Attribution)
	if err != nil {
		record.outcome, record.kind = "failed", string(svcclient.KindBadResponse)
		s.logDiagnose(ctx, in, record, start)

		return nil, nil, serviceError("attribution_diagnose_job",
			refuse(string(svcclient.KindBadResponse), svcclient.Hint(svcclient.KindBadResponse)))
	}

	input := s.projectInput(row, inv, connector, outcome, resp)
	view := verdict.Project(resp, input)

	diagnosis := &Diagnosis{
		At: s.config.Now(), View: view, Job: row.ID, Sources: names,
		Session: SessionOut{Opened: true, Deleted: string(outcome.Session)},
	}

	if raw, err := json.Marshal(view); err == nil {
		diagnosis.Size = int64(len(raw))
	} else {
		diagnosis.Size = MaxCachedViewSize + 1
	}

	cached := s.cache.put(key, diagnosis)
	if !cached {
		view.AddCaveat(verdict.CaveatNotCached)
	}

	record.outcome = "ok"
	s.logDiagnose(ctx, in, record, start)
	logged = true

	out, err := s.renderDiagnosis(diagnosis, in, diagnosis.Session, cached)

	return nil, out, err
}

// lostToService reports a verdict the Service built without all the evidence it was sent:
// an observation failed, was not processed, or did not fit its storage. The next call over
// the same files runs a new diagnosis instead of serving it from the cache; it stays cached
// until then, for attribution_get_symptom_chain and the job lists.
func lostToService(view *verdict.View) bool {
	for _, caveat := range view.Caveats {
		switch caveat {
		case verdict.CaveatObservationsFailed, verdict.CaveatObservationNotProcessed, verdict.CaveatStorageFull:
			return true
		}
	}

	return false
}

func recordOf(outcome *svcclient.Outcome) auditRecord {
	record := auditRecord{session: string(svcclient.SessionNotCreated)}
	if outcome == nil {
		return record
	}

	record.attributorID, record.session, record.bytesSent = outcome.AttributorID, string(outcome.Session), outcome.BytesSent

	for _, o := range outcome.Observations {
		record.sent++

		switch o.State {
		case svcclient.ObservationFailed:
			record.failed++
		case svcclient.ObservationDuplicate:
			record.duplicate++
		}
	}

	return record
}

// projectInput gathers what this server knows about the diagnosis, and reads again the
// entries the verdict cites, so pkg/verdict can map them to file lines.
func (s *Server) projectInput(row *logroot.Row, inv *logroot.Inventory, connector *entries.Connector,
	outcome *svcclient.Outcome, resp *verdict.Response,
) *verdict.Input {
	in := &verdict.Input{
		Lines: map[verdict.LineKey]verdict.Line{}, StoppedBy: string(outcome.StoppedBy), JobNodes: row.Nodes,
		VersionSkew: outcome.VersionSkew, GraphUnavailable: outcome.DecisionGraphUnavailable,
		Observations: []verdict.Observation{}, Sources: []verdict.SourceReport{},
		Warnings: []verdict.Warning{}, WarningsDropped: inv.WarningsDropped, WarningsDroppedLoss: inv.LossDropped,
	}

	for _, w := range inv.Warnings {
		in.Warnings = append(in.Warnings, verdict.Warning{Resource: w.Resource, Kind: w.Kind})
	}

	for _, w := range connector.Warnings {
		in.Warnings = append(in.Warnings, verdict.Warning{Resource: w.Resource, Kind: w.Kind})
	}

	sent := map[int]bool{}
	bytesBySource := map[string]int64{}

	for _, o := range outcome.Observations {
		prepared := connector.Prepared[o.Ref]
		file := prepared.File
		sent[o.Ref] = true
		bytesBySource[file.Source] += int64(o.Bytes)

		in.Observations = append(in.Observations, verdict.Observation{
			ID: o.ObservationID, State: string(o.State), Source: file.Source, Node: file.Node, NodeIndex: file.NodeIndex,
			FileIndex: file.Index, File: file.Display, Accepted: o.Accepted, Dropped: o.Dropped,
		})

		switch {
		case o.State == svcclient.ObservationFailed:
			in.Warnings = append(in.Warnings, verdict.Warning{Resource: file.Resource(row.JobID), Kind: string(o.Kind)})
		case o.State == svcclient.ObservationDelivered && o.Accepted == 0:
			in.Warnings = append(in.Warnings, verdict.Warning{Resource: file.Resource(row.JobID), Kind: "no_entries_accepted"})
		}

		if file.Cut || prepared.EntriesCut {
			in.Warnings = append(in.Warnings, verdict.Warning{Resource: file.Resource(row.JobID), Kind: verdict.CaveatFilesCut})
		}
	}

	// Files that were ready but never sent, because sending stopped early.
	sentFiles, skippedFiles := map[*logroot.File]bool{}, map[string]bool{}
	for i, prepared := range connector.Prepared {
		if sent[i] {
			sentFiles[prepared.File] = true
		}
	}

	for _, w := range connector.Warnings {
		skippedFiles[w.Resource] = true
	}

	unsent := map[string]int{}

	for _, f := range inv.Files() {
		if resource := f.Resource(row.JobID); !sentFiles[f] && !skippedFiles[resource] {
			unsent[f.Source]++
			in.Warnings = append(in.Warnings, verdict.Warning{Resource: resource, Kind: "not_sent"})
		}
	}

	for _, source := range []string{wire.SourceApplog, wire.SourceSyslog} {
		if (source == wire.SourceApplog && !inv.Sources.Applog) || (source == wire.SourceSyslog && !inv.Sources.Syslog) {
			continue
		}

		report := connector.Reports[source]
		skipped := map[string]int{}

		// The inventory's skips, by source, then the connector's.
		if source == wire.SourceApplog {
			for kind, n := range inv.ApplogSkipped {
				skipped[kind] += n
			}
		} else {
			for kind, n := range inv.SyslogSkipped {
				skipped[kind] += n
			}

			for _, node := range inv.Nodes {
				for kind, n := range node.Skipped {
					skipped[kind] += n
				}
			}
		}

		for kind, n := range report.Skipped {
			skipped[kind] += n
		}

		in.Sources = append(in.Sources, verdict.SourceReport{
			Source: source, Skipped: skipped, EntriesDropped: report.Dropped, BytesSent: bytesBySource[source],
			FilesCut: report.FilesCut, Unsent: unsent[source],
		})
	}

	s.resolveLines(row, connector, outcome, resp, in)

	return in
}

// resolveLines reads again the windows the verdict cites, through the hash check, and finds
// each cited entry's line. A file that changed or cannot be read leaves its entries
// unmapped; pkg/verdict then adds evidence_line_unmapped.
func (s *Server) resolveLines(row *logroot.Row, connector *entries.Connector, outcome *svcclient.Outcome,
	resp *verdict.Response, in *verdict.Input,
) {
	byID := map[int64]int{}

	for i, o := range in.Observations {
		if o.ID == nil || o.State == verdict.ObservationFailed {
			continue
		}

		if _, seen := byID[*o.ID]; !seen {
			byID[*o.ID] = i
		}
	}

	for id, positions := range verdict.Wanted(resp) {
		index, ok := byID[id]
		if !ok {
			continue
		}

		file := connector.Prepared[outcome.Observations[index].Ref].File

		data, err := s.root.ReadWindow(file)
		if err != nil {
			continue
		}

		indexes := make([]int, 0, len(positions))
		for _, pos := range positions {
			if entry := pos - verdict.PosBase; entry >= 0 && entry <= int64(entries.MaxEntries) {
				indexes = append(indexes, int(entry))
			}
		}

		for entry, line := range entries.EntryLines(row, file.Source, data, indexes) {
			in.Lines[verdict.LineKey{Observation: index, Pos: int64(entry) + verdict.PosBase}] = verdict.Line{
				Number: line.Number, Text: line.Text,
			}
		}
	}
}
