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
	"math"
	"sort"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/catalog"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/output"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/svcclient"
)

// maxWarningsShown bounds the warnings in one result; the counts stay exact.
const maxWarningsShown = 50

// ServiceStatus is the Service part of attribution_service_status.
type ServiceStatus struct {
	Transport   string `json:"transport" jsonschema:"tcp (loopback), or none when no Service is configured"`
	Address     string `json:"address" jsonschema:"the configured loopback address; empty when none"`
	Version     string `json:"version" jsonschema:"openapi.json info.version; empty when unknown"`
	OwnerCheck  string `json:"owner_check" jsonschema:"off (ATTRIBUTION_MCP_SERVICE_UID is not set), passed, failed, or not_checked (nothing listened, so there was no owner to check)"`
	ErrorKind   string `json:"error_kind" jsonschema:"why a probe failed; empty when none did"`
	NextStep    string `json:"next_step" jsonschema:"what to do about error_kind; empty when none"`
	Configured  bool   `json:"configured"`
	Reachable   bool   `json:"reachable"`
	Healthy     bool   `json:"healthy" jsonschema:"GET /v2/healthz answered null"`
	Compatible  bool   `json:"compatible" jsonschema:"the API's major version is 2"`
	VersionSkew bool   `json:"version_skew" jsonschema:"the version is not the pinned 2.0.0"`
}

// DiagnoseStatus says whether attribution_diagnose_job can run.
type DiagnoseStatus struct {
	AvailableInSeconds int  `json:"available_in_seconds" jsonschema:"0 when a new diagnosis may start now"`
	IntervalSeconds    int  `json:"interval_seconds"`
	Available          bool `json:"available" jsonschema:"the diagnose tools are registered (a Service is configured)"`
	Running            bool `json:"running"`
}

// CacheStatus describes the verdict cache.
type CacheStatus struct {
	Entries     int   `json:"entries"`
	Bytes       int64 `json:"bytes"`
	BudgetBytes int64 `json:"budget_bytes" jsonschema:"0 means the cache is off"`
	TTLSeconds  int   `json:"ttl_seconds"`
}

// LogRootStatus describes contexts.json.
type LogRootStatus struct {
	SkippedRows     []logroot.ReasonCount `json:"skipped_rows" jsonschema:"rows refused, by reason; their content is never shown"`
	ValidJobs       int                   `json:"valid_jobs"`
	ReloadFailed    bool                  `json:"reload_failed" jsonschema:"the last reload of a changed contexts.json failed; the previous rows are still used"`
	WritableWarning bool                  `json:"writable_warning" jsonschema:"this process could write the log root, which it never needs"`
}

// Limits are the operator's settings and the fixed limits.
type Limits struct {
	MaxFileBytes          int64 `json:"max_file_bytes"`
	MaxJobBytes           int64 `json:"max_job_bytes"`
	RequestTimeoutSeconds int   `json:"request_timeout_seconds"`
	CallTimeoutSeconds    int   `json:"call_timeout_seconds"`
	CallsPerSecond        int   `json:"calls_per_second"`
	CallBurst             int   `json:"call_burst"`
	MaxResultBytes        int   `json:"max_result_bytes"`
}

// ServerInfo names this server and the upstream release it is pinned to.
type ServerInfo struct {
	Name           string   `json:"name"`
	Version        string   `json:"version"`
	UpstreamCommit string   `json:"upstream_commit"`
	ServiceAPI     string   `json:"service_api" jsonschema:"the Service API version this server is built against"`
	UpstreamTags   []string `json:"upstream_tags"`
}

// StatusOutput is attribution_service_status's result.
type StatusOutput struct {
	LogRoot  LogRootStatus  `json:"log_root"`
	Server   ServerInfo     `json:"server"`
	Service  ServiceStatus  `json:"service"`
	Cache    CacheStatus    `json:"cache"`
	Diagnose DiagnoseStatus `json:"diagnose"`
	Limits   Limits         `json:"limits"`
}

func (s *Server) handleStatus(ctx context.Context, _ *mcp.CallToolRequest, _ Empty) (
	*mcp.CallToolResult, *StatusOutput, error,
) {
	index, reloadFailed := s.root.Index()
	entries, bytes := s.cache.stats()
	set := s.config.Settings

	out := &StatusOutput{
		Service: ServiceStatus{Transport: "none", OwnerCheck: "off"},
		Diagnose: DiagnoseStatus{
			Available: s.client != nil, IntervalSeconds: int(set.DiagnoseInterval.Seconds()),
		},
		Cache: CacheStatus{Entries: entries, Bytes: bytes, BudgetBytes: set.CacheBytes, TTLSeconds: int(CacheTTL.Seconds())},
		LogRoot: LogRootStatus{
			ValidJobs: len(index.Rows), SkippedRows: index.SkippedReasons(), ReloadFailed: reloadFailed,
			WritableWarning: s.config.WritableWarning,
		},
		Limits: Limits{
			MaxFileBytes: set.MaxFileBytes, MaxJobBytes: set.MaxJobBytes,
			RequestTimeoutSeconds: int(set.RequestTimeout.Seconds()), CallTimeoutSeconds: int(set.CallTimeout.Seconds()),
			CallsPerSecond: callsPerSecond, CallBurst: callBurst, MaxResultBytes: output.MaxResultBytes,
		},
		Server: ServerInfo{
			Name: Name, Version: s.config.Version, UpstreamCommit: catalog.UpstreamCommit,
			ServiceAPI: svcclient.PinnedVersion, UpstreamTags: append([]string{}, upstreamTags...),
		},
	}

	if out.LogRoot.SkippedRows == nil {
		out.LogRoot.SkippedRows = []logroot.ReasonCount{}
	}

	if s.client == nil {
		return nil, out, nil
	}

	out.Diagnose.Running = s.running.Load()
	out.Diagnose.AvailableInSeconds = s.diagnoseWait()

	status := s.client.Status(ctx)
	service := &out.Service
	service.Configured, service.Transport, service.Address = true, "tcp", s.client.Config().Address()
	service.Version, service.Reachable, service.Healthy = status.Version, status.Reachable, status.Healthy
	service.Compatible, service.VersionSkew, service.OwnerCheck = status.Compatible, status.VersionSkew, status.OwnerCheck
	service.ErrorKind = string(status.ErrorKind)

	if status.OwnerCheck == "failed" && status.ErrorKind == svcclient.KindNotRunning {
		service.OwnerCheck = "not_checked"
	}

	if status.ErrorKind != "" {
		service.NextStep = svcclient.Hint(status.ErrorKind)
	}

	return nil, out, nil
}

// diagnoseWait is how many seconds until the diagnose interval allows a new diagnosis.
func (s *Server) diagnoseWait() int {
	missing := 1 - s.diagnose.Tokens()
	if missing <= 0 {
		return 0
	}

	return int(math.Ceil(missing / float64(s.diagnose.Limit())))
}

// ApplogGlance counts a job's applog files.
type ApplogGlance struct {
	Files int   `json:"file_count" jsonschema:"regular, non-empty files directly in applog/<job_id>, at most 64"`
	Bytes int64 `json:"bytes" jsonschema:"the sizes of the files counted. Past 64 files, which 64 are counted follows directory order, not the name order attribution_describe_job uses"`
}

// SyslogGlance counts a job's syslog node directories.
type SyslogGlance struct {
	NodeDirsPresent int `json:"node_dirs_present" jsonschema:"node directories that exist as directories; attribution_describe_job says whether each can be read"`
	NodeDirsMissing int `json:"node_dirs_missing" jsonschema:"node directories that do not exist; one that exists but could not be checked is a warning instead"`
}

// CachedVerdict is the diagnosis attribution_diagnose_job last returned for a job, while it is
// cached.
type CachedVerdict struct {
	TerminalState string `json:"terminal_state"`
	SubDomain     string `json:"sub_domain"`
	AgeSeconds    int    `json:"age_seconds"`
	Partial       bool   `json:"partial"`
}

// JobSummary is one job in a list.
type JobSummary struct {
	CachedVerdict *CachedVerdict    `json:"cached_verdict" jsonschema:"the diagnosis attribution_diagnose_job last returned, while cached; null when none or when that diagnosis was too large to cache"`
	Job           string            `json:"job" jsonschema:"the id: the job argument of the other tools"`
	JobID         string            `json:"job_id" jsonschema:"the directory name under applog/ and syslog/"`
	AttemptID     string            `json:"attempt_id"`
	State         string            `json:"state" jsonschema:"the scheduler state as contexts.json writes it"`
	StartTime     string            `json:"start_time"`
	EndTime       string            `json:"end_time"`
	Timezone      string            `json:"timezone"`
	Syslog        SyslogGlance      `json:"syslog"`
	Warnings      []logroot.Warning `json:"warnings" jsonschema:"what attribution_list_jobs could not read in the job's directories (a directory refused, a symlink, not a directory), by resource and kind: at most 2, then a warnings_truncated mark. Empty files and writable directories are left out. Always [] in attribution_describe_job's row, whose top-level warnings list every warning"`
	Applog        ApplogGlance      `json:"applog"`
	NodeCount     int               `json:"node_count"`
	GPUsPerNode   int               `json:"gpus_per_node"`
	Partial       bool              `json:"partial" jsonschema:"something in the job's directories could not be read, so applog and syslog count less than the job's logs: never read zeros here as no logs"`
}

// ListJobsOutput is attribution_list_jobs's result.
type ListJobsOutput struct {
	Jobs          []JobSummary          `json:"jobs"`
	SkippedRows   []logroot.ReasonCount `json:"skipped_rows" jsonschema:"contexts.json rows refused, by reason"`
	TotalMatching int                   `json:"total_matching"`
	Page          int                   `json:"page"`
	Pages         int                   `json:"pages"`
	ReloadFailed  bool                  `json:"reload_failed"`
}

var listedStates = map[string]bool{}

func init() {
	for _, state := range jobStates {
		if state != stateAny && state != stateOther {
			listedStates[state] = true
		}
	}
}

func matchesState(filter, state string) bool {
	switch filter {
	case stateAny:
		return true
	case stateOther:
		return !listedStates[state]
	}

	return state == filter
}

func formatTime(t time.Time) string { return t.Format(time.RFC3339Nano) }

func (s *Server) summary(row *logroot.Row, glance bool) JobSummary {
	out := JobSummary{
		Job: row.ID, JobID: row.JobID, AttemptID: row.AttemptID, State: row.State, StartTime: formatTime(row.Start),
		EndTime: formatTime(row.End), Timezone: row.Timezone, NodeCount: len(row.Nodes), GPUsPerNode: row.GPUsPerNode,
		Warnings: []logroot.Warning{},
	}

	if glance {
		g := s.root.Glance(row)
		out.Applog = ApplogGlance{Files: g.ApplogFiles, Bytes: g.ApplogBytes}
		out.Syslog = SyslogGlance{NodeDirsPresent: g.NodeDirsPresent, NodeDirsMissing: g.NodeDirsMissing}
		out.Warnings, out.Partial = g.Warnings, g.Partial
	}

	if d, ok, _ := s.cache.latest(row.ID); ok {
		out.CachedVerdict = &CachedVerdict{
			TerminalState: d.View.TerminalState, SubDomain: d.View.SubDomain, Partial: d.View.Partial,
			AgeSeconds: int(s.config.Now().Sub(d.At).Seconds()),
		}
	}

	return out
}

func pages(total, perPage int) int {
	return max(1, (total+perPage-1)/perPage)
}

func (s *Server) handleListJobs(_ context.Context, _ *mcp.CallToolRequest, in ListJobsInput) (
	*mcp.CallToolResult, *ListJobsOutput, error,
) {
	index, reloadFailed := s.root.Index()

	var matching []*logroot.Row

	for _, row := range index.Rows {
		if matchesState(in.State, row.State) && len(row.Nodes) >= in.MinNodes {
			matching = append(matching, row)
		}
	}

	if in.Order == orderByEnd {
		sort.SliceStable(matching, func(i, j int) bool { return matching[i].End.After(matching[j].End) })
	} else {
		sort.SliceStable(matching, func(i, j int) bool { return matching[i].ID < matching[j].ID })
	}

	out := &ListJobsOutput{
		Jobs: []JobSummary{}, SkippedRows: index.SkippedReasons(), TotalMatching: len(matching), Page: in.Page,
		Pages: pages(len(matching), jobsPerPage), ReloadFailed: reloadFailed,
	}

	if out.SkippedRows == nil {
		out.SkippedRows = []logroot.ReasonCount{}
	}

	for i := (in.Page - 1) * jobsPerPage; i < len(matching) && i < in.Page*jobsPerPage; i++ {
		out.Jobs = append(out.Jobs, s.summary(matching[i], true))
	}

	return nil, out, nil
}

// FileInfo is one file that would be sent.
type FileInfo struct {
	Name        string `json:"name" jsonschema:"the file name, or (name withheld) when it is not a safe name"`
	Index       int    `json:"index" jsonschema:"file_index in file_ref"`
	Size        int64  `json:"size"`
	WindowBytes int64  `json:"window_bytes" jsonschema:"how much of the end of the file would be sent"`
	Cut         bool   `json:"cut" jsonschema:"the file is larger than the window"`
}

// DirFiles is one directory's files.
type DirFiles struct {
	Files          []FileInfo            `json:"files" jsonschema:"the files that would be sent, in index order; fewer than files_total when the result was cut to 64 KiB"`
	Skipped        []logroot.ReasonCount `json:"skipped" jsonschema:"files not sent, by reason"`
	FilesTotal     int                   `json:"files_total"`
	Present        bool                  `json:"present"`
	FilesTruncated bool                  `json:"files_truncated"`
}

// NodeFiles is one job node's syslog directory.
type NodeFiles struct {
	Name           string                `json:"name"`
	Dir            string                `json:"dir" jsonschema:"present or missing"`
	Files          []FileInfo            `json:"files" jsonschema:"the files that would be sent, in index order; fewer than files_total when the result was cut to 64 KiB"`
	Skipped        []logroot.ReasonCount `json:"skipped"`
	Index          int                   `json:"index" jsonschema:"node_index in file_ref"`
	FilesTotal     int                   `json:"files_total"`
	FilesTruncated bool                  `json:"files_truncated"`
}

// Totals are what a diagnosis would send.
type Totals struct {
	BytesToSend int64 `json:"bytes_to_send"`
	FilesToSend int   `json:"files_to_send"`
	OverJobCap  int   `json:"over_job_cap" jsonschema:"files left out because the job total MAX_JOB_MIB was reached"`
}

// JobDetail is a job's row as this server reads it.
type JobDetail struct {
	TimeLimit  *int64  `json:"time_limit" jsonschema:"null when not set"`
	GPUCount   *int64  `json:"gpu_count" jsonschema:"null when not set; not sent to the Service"`
	FailedNode *string `json:"failed_node" jsonschema:"lowercased, as sent; null when not set"`
	JobSummary
	TimezoneSource     string `json:"timezone_source" jsonschema:"given, or derived from end_time's offset"`
	Scheduler          string `json:"scheduler" jsonschema:"sent (slurm or kueue) or omitted (static or empty)"`
	SchedulerName      string `json:"scheduler_name" jsonschema:"slurm, kueue or empty"`
	WorkloadType       string `json:"workload_type"`
	WorkloadFramework  string `json:"workload_framework"`
	GPUsPerNodeSource  string `json:"gpus_per_node_source" jsonschema:"row, or setting (ATTRIBUTION_MCP_GPUS_PER_NODE)"`
	CancelledByPresent bool   `json:"cancelled_by_present" jsonschema:"the row sets cancelled_by; its value is sent, never shown"`
}

// DescribeOutput is attribution_describe_job's result.
type DescribeOutput struct {
	Applog            DirFiles          `json:"applog_dir"`
	PredictedEvidence string            `json:"predicted_evidence" jsonschema:"no_logs, workload_logs_only, host_logs_only or workload_and_host_logs, from the files that would be sent"`
	Nodes             []NodeFiles       `json:"node_dirs" jsonschema:"each job node's syslog directory, at most 64 per page"`
	Warnings          []logroot.Warning `json:"warnings" jsonschema:"what was skipped or could not be read, by resource and kind: at most 50, then a warnings_truncated mark when more were left out (fewer when the result was cut to 64 KiB)"`
	Job               JobDetail         `json:"row" jsonschema:"the job's contexts.json row as this server reads it"`
	Totals            Totals            `json:"totals"`
	NodePage          int               `json:"node_page"`
	NodePages         int               `json:"node_pages"`
	WarningsTotal     int               `json:"warnings_total" jsonschema:"every warning, those left out included; the mark is not counted"`
	Partial           bool              `json:"partial" jsonschema:"something was skipped or could not be listed; see warnings. Files are only stat-ed, so one that cannot be read still shows here and attribution_diagnose_job then reports read_error"`
	FilesTruncated    bool              `json:"files_truncated" jsonschema:"to fit 64 KiB, every directory lists at most the same number of files; each says files_total and files_truncated. totals stay exact"`
}

func unknownJob() error {
	return refuse("unknown_job", "no valid row in contexts.json has this id; attribution_list_jobs lists the jobs")
}

func (s *Server) job(id string) (*logroot.Row, error) {
	index, _ := s.root.Index()

	row, ok := index.Job(id)
	if !ok {
		return nil, unknownJob()
	}

	return row, nil
}

func fileInfos(files []logroot.File) []FileInfo {
	out := make([]FileInfo, 0, len(files))
	for _, f := range files {
		out = append(out, FileInfo{Index: f.Index, Name: f.Display, Size: f.Size, WindowBytes: f.WindowLen, Cut: f.Cut})
	}

	return out
}

func counts(skipped map[string]int) []logroot.ReasonCount {
	out := []logroot.ReasonCount{}
	for reason, count := range skipped {
		out = append(out, logroot.ReasonCount{Reason: reason, Count: count})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Reason < out[j].Reason })

	return out
}

// warningsTotal counts every warning of an inventory, those past its bound included.
func warningsTotal(inv *logroot.Inventory) int {
	total := inv.WarningsDropped
	for _, w := range inv.Warnings {
		if w.Kind != logroot.KindWarningsTruncated {
			total++
		}
	}

	return total
}

// capWarnings keeps at most maxWarningsShown warnings and says when it cut.
func capWarnings(warnings []logroot.Warning) []logroot.Warning {
	out := make([]logroot.Warning, 0, min(len(warnings), maxWarningsShown+1))

	for _, w := range warnings {
		if len(out) == maxWarningsShown {
			out = append(out, logroot.Warning{Resource: "applog+syslog", Kind: logroot.KindWarningsTruncated})
			break
		}

		out = append(out, w)
	}

	return out
}

// describeWait is how long a describe_job call waits for the one running before it is
// refused as busy.
var describeWait = 2 * time.Second

func (s *Server) handleDescribeJob(ctx context.Context, _ *mcp.CallToolRequest, in DescribeJobInput) (
	*mcp.CallToolResult, *DescribeOutput, error,
) {
	row, err := s.job(in.Job)
	if err != nil {
		return nil, nil, err
	}

	wait := time.NewTimer(describeWait)
	defer wait.Stop()

	select {
	case s.describing <- struct{}{}:
		defer func() { <-s.describing }()
	case <-wait.C:
		return nil, nil, refuse("busy", "another attribution_describe_job is still listing a large job and "+
			"this server lists one at a time; call again in a few seconds")
	case <-ctx.Done():
		return nil, nil, refuse(string(svcclient.KindCancelled), svcclient.Hint(svcclient.KindCancelled))
	}

	inv := s.root.Inventory(row, logroot.Sources{Applog: true, Syslog: true})

	scheduler := "omitted"
	if row.Scheduler != "" {
		scheduler = "sent"
	}

	gpuSource := "setting"
	if row.GPUsGiven {
		gpuSource = "row"
	}

	out := &DescribeOutput{
		Job: JobDetail{
			JobSummary: s.summary(row, false), TimezoneSource: row.TimezoneSource, Scheduler: scheduler,
			SchedulerName: row.Scheduler, WorkloadType: row.WorkloadType, WorkloadFramework: row.Framework,
			GPUsPerNodeSource: gpuSource, CancelledByPresent: row.CancelledBy != nil, TimeLimit: row.TimeLimit,
			GPUCount: row.GPUCount, FailedNode: row.FailedNode,
		},
		Applog: DirFiles{
			Present: inv.ApplogPresent, Files: fileInfos(inv.Applog), Skipped: counts(inv.ApplogSkipped),
			FilesTotal: len(inv.Applog),
		},
		Nodes: []NodeFiles{}, NodePage: in.NodePage, NodePages: pages(len(inv.Nodes), nodesPerPage),
		Totals:   Totals{FilesToSend: inv.FilesToSend, BytesToSend: inv.BytesToSend, OverJobCap: inv.OverJobCap},
		Warnings: capWarnings(inv.Warnings), WarningsTotal: warningsTotal(inv),
	}

	// The job summary's glance would read the same directories again; take it from here.
	out.Job.Applog = ApplogGlance{Files: len(inv.Applog), Bytes: 0}
	syslogFiles := 0

	for _, f := range inv.Applog {
		out.Job.Applog.Bytes += f.Size
	}

	for i, node := range inv.Nodes {
		if node.Present {
			out.Job.Syslog.NodeDirsPresent++
		} else {
			out.Job.Syslog.NodeDirsMissing++
		}

		syslogFiles += len(node.Files)

		if i < (in.NodePage-1)*nodesPerPage || i >= in.NodePage*nodesPerPage {
			continue
		}

		dir := "missing"
		if node.Present {
			dir = "present"
		}

		out.Nodes = append(out.Nodes, NodeFiles{
			Index: node.Index, Name: node.Name, Dir: dir, Files: fileInfos(node.Files), Skipped: counts(node.Skipped),
			FilesTotal: len(node.Files),
		})
	}

	switch {
	case len(inv.Applog) > 0 && syslogFiles > 0:
		out.PredictedEvidence = "workload_and_host_logs"
	case len(inv.Applog) > 0:
		out.PredictedEvidence = "workload_logs_only"
	case syslogFiles > 0:
		out.PredictedEvidence = "host_logs_only"
	default:
		out.PredictedEvidence = "no_logs"
	}

	// A writable directory is reported, not refused, and upstream skips empty files too; past
	// the warning bound, the mark alone is no loss.
	out.Partial = inv.Partial()
	// The row's own fields are attribution_list_jobs's: here the top-level warnings list
	// everything, so the row only repeats partial.
	out.Job.Partial = out.Partial

	fitDescribe(out)

	return nil, out, nil
}

// fitDescribe makes the result fit 64 KiB. It first cuts every directory's file list to the
// same largest length that fits. When even no files at all do not fit (64 long-named nodes,
// every skip reason in every directory and 50 warnings at the longest resource), it then
// keeps the most warnings that fit, ending them with the warnings_truncated mark. With no
// files and no warnings the result fits with room at every cap the server has: the counts
// per directory are at most nine reasons, and TestDescribeFloorFitsWithRoom checks that
// floor at its caps and longest names.
func fitDescribe(out *DescribeOutput) {
	if size(out) <= output.MaxResultBytes {
		return
	}

	applog := out.Applog.Files
	nodes := make([][]FileInfo, len(out.Nodes))

	for i := range out.Nodes {
		nodes[i] = out.Nodes[i].Files
	}

	keep := func(n int) {
		out.Applog.Files, out.Applog.FilesTruncated = firstN(applog, n)
		for i := range out.Nodes {
			out.Nodes[i].Files, out.Nodes[i].FilesTruncated = firstN(nodes[i], n)
		}
	}

	keep(largestFitting(logroot.MaxFilesPerDir, func(n int) bool {
		keep(n)
		return size(out) <= output.MaxResultBytes
	}))
	out.FilesTruncated = true

	if size(out) <= output.MaxResultBytes {
		return
	}

	warnings, marked := out.Warnings, false
	if n := len(warnings); n > 0 && warnings[n-1].Kind == logroot.KindWarningsTruncated {
		warnings, marked = warnings[:n-1], true
	}

	keepWarnings := func(n int) {
		out.Warnings = append([]logroot.Warning{}, warnings[:n]...)
		if marked || n < len(warnings) {
			out.Warnings = append(out.Warnings, logroot.Warning{Resource: "applog+syslog", Kind: logroot.KindWarningsTruncated})
		}
	}

	keepWarnings(largestFitting(len(warnings), func(n int) bool {
		keepWarnings(n)
		return size(out) <= output.MaxResultBytes
	}))
}

// largestFitting is the largest n in [0, high] for which fits holds, given that it holds for
// every n below one it holds for. It returns 0 when none fits.
func largestFitting(high int, fits func(n int) bool) int {
	low := 0
	for low < high {
		mid := (low + high + 1) / 2
		if fits(mid) {
			low = mid
		} else {
			high = mid - 1
		}
	}

	return low
}
