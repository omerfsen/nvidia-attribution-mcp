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
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/catalog"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
)

// Argument bounds.
const (
	jobsPerPage     = 25
	maxJobPages     = 400
	nodesPerPage    = 64
	maxNodePages    = 64
	maxFailurePages = 16
	maxSymptomsCap  = 50
	defaultSymptoms = 10
	chainPerPage    = 50
	maxChainPages   = 20
	maxJobLength    = 128
	maxFailureIDLen = 80
	stateAny        = "ANY"
	stateOther      = "OTHER"
	stageAll        = "ALL"
	orderByID       = "id"
	orderByEnd      = "end_time_desc"
)

var (
	jobStates = []string{
		stateAny, "BOOT_FAIL", "CANCELLED", "COMPLETED", "DEADLINE", "FAILED", "NODE_FAIL", "OUT_OF_MEMORY",
		"PREEMPTED", "TIMEOUT", "UNKNOWN", stateOther,
	}
	stages     = []string{stageAll, "EXTRACTION", "FILTER", "SCRUB", "REFINER", "CASCADE_PRUNE", "OUTCOME", "UNKNOWN"}
	logSources = []string{"applog", "syslog"}
)

// Empty is a tool's input when it takes none.
type Empty struct{}

// ListJobsInput is attribution_list_jobs's input.
type ListJobsInput struct {
	State    string `json:"state,omitempty" jsonschema:"only jobs in this scheduler state; OTHER is any state not listed; default ANY"`
	Order    string `json:"order,omitempty" jsonschema:"id (default) or end_time_desc (newest end first)"`
	Page     int    `json:"page,omitempty" jsonschema:"which page of 25 jobs, default 1"`
	MinNodes int    `json:"min_nodes,omitempty" jsonschema:"only jobs with at least this many nodes, default 0"`
}

// DescribeJobInput is attribution_describe_job's input.
type DescribeJobInput struct {
	Job      string `json:"job" jsonschema:"the job's id in contexts.json; attribution_list_jobs lists them"`
	NodePage int    `json:"node_page,omitempty" jsonschema:"which page of 64 nodes, default 1"`
}

// ListFailuresInput is attribution_list_failures's input.
type ListFailuresInput struct {
	Category         string `json:"category,omitempty" jsonschema:"only entries in this category, default any"`
	LikelyOwner      string `json:"likely_owner,omitempty" jsonschema:"only entries with this likely owner, default any"`
	Severity         string `json:"severity,omitempty" jsonschema:"only entries of this severity, default any"`
	OperationalState string `json:"operational_state,omitempty" jsonschema:"only entries recommending this node state, default any"`
	Page             int    `json:"page,omitempty" jsonschema:"which page of 25 entries, default 1"`
}

// ExplainFailureInput is attribution_explain_failure's input.
type ExplainFailureInput struct {
	FailureID string `json:"failure_id" jsonschema:"a catalog entry id such as xid-79; attribution_list_failures lists them, and a diagnosis names one in root_symptom.catalog.id"`
}

// DiagnoseInput is attribution_diagnose_job's input.
type DiagnoseInput struct {
	Job            string   `json:"job" jsonschema:"the job's id in contexts.json; attribution_list_jobs lists them"`
	Sources        []string `json:"sources,omitempty" jsonschema:"which logs to send, default both applog and syslog"`
	MaxSymptoms    int      `json:"max_symptoms,omitempty" jsonschema:"how many symptoms to list, default 10"`
	IncludeDemoted bool     `json:"include_demoted,omitempty" jsonschema:"also list sites the Service demoted to supporting evidence (status interesting), default false"`
}

// ChainInput is attribution_get_symptom_chain's input.
type ChainInput struct {
	Job   string `json:"job" jsonschema:"a job attribution_diagnose_job has diagnosed in the last 30 minutes"`
	Stage string `json:"stage,omitempty" jsonschema:"only decision nodes from this pipeline stage, default ALL"`
	Page  int    `json:"page,omitempty" jsonschema:"which page of 50 decision nodes, default 1"`
}

func jobArgument(schema *jsonschema.Schema) {
	schema.Pattern = logroot.JobPattern.String()
	schema.MaxLength = pointer(maxJobLength)
}

func (s *Server) register() {
	statusTool := &mcp.Tool{
		Name: "attribution_service_status", Title: "Service status",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Service status",
			ReadOnlyHint: true, DestructiveHint: pointer(false), IdempotentHint: true, OpenWorldHint: pointer(false),
		},
		Description: "Check the local Attribution Service this server is configured for: whether it answers " +
			"GET /v2/healthz, its API version from openapi.json (cached 60 s) and whether this server can use it " +
			"(major version 2), and whether the listening socket belongs to the expected user. Also reports " +
			"whether attribution_diagnose_job is available, running or waiting for its interval, the verdict " +
			"cache, the log root's valid and skipped contexts.json rows, and this server's limits and pinned " +
			"upstream release. Sends no log data and creates no Service session. Use attribution_list_jobs to " +
			"find jobs.",
	}
	statusTool.InputSchema = schemaFor[Empty](nil)
	register(s, statusTool, s.handleStatus)

	listJobsTool := &mcp.Tool{
		Name: "attribution_list_jobs", Title: "List jobs",
		Annotations: &mcp.ToolAnnotations{
			Title:        "List jobs",
			ReadOnlyHint: true, DestructiveHint: pointer(false), IdempotentHint: true, OpenWorldHint: pointer(false),
		},
		Description: "List the valid jobs in the log root's contexts.json, 25 per page, ordered by id or by " +
			"end time, optionally only one scheduler state or jobs with at least min_nodes nodes. Each job has " +
			"its id (the job argument of the other tools), times, node count, how many applog files and bytes " +
			"and how many of its syslog node directories are present, partial and warnings when something could not " +
			"be read, and cached_verdict: the diagnosis attribution_diagnose_job last returned (null when none, " +
			"or when it was too large to cache). Reads only contexts.json, one listing of each job's applog " +
			"directory with an Lstat per file, and one Lstat per row node under its syslog directory; never file " +
			"content, never the Service. Use attribution_describe_job for one job's files " +
			"and attribution_diagnose_job for a verdict.",
	}
	listJobsTool.InputSchema = schemaFor[ListJobsInput](func(properties map[string]*jsonschema.Schema) {
		properties["state"].Enum = enum(jobStates)
		properties["state"].Default = defaultValue(stateAny)
		properties["order"].Enum = enum([]string{orderByID, orderByEnd})
		properties["order"].Default = defaultValue(orderByID)
		bounded(properties["page"], 1, maxJobPages, 1)
		bounded(properties["min_nodes"], 0, logroot.MaxNodes, 0)
	})
	register(s, listJobsTool, s.handleListJobs)

	describeTool := &mcp.Tool{
		Name: "attribution_describe_job", Title: "Describe a job",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Describe a job",
			ReadOnlyHint: true, DestructiveHint: pointer(false), IdempotentHint: true, OpenWorldHint: pointer(false),
		},
		Description: "Show what attribution_diagnose_job would send for one job: its contexts.json row (times, " +
			"time zone and whether it was given or derived, scheduler, state), its applog files and, 64 nodes " +
			"per page, each node's syslog directory and files, each with its index, size, the window that " +
			"would be sent (the last MAX_FILE_MIB) and whether it is cut, the files skipped and why, the totals " +
			"against the job cap, and warnings for anything that could not be read. Uses stat and readdir only: " +
			"no file content is read and nothing is sent, so a file that cannot be read is still listed and " +
			"attribution_diagnose_job reports it as read_error. File indexes here are the ones file_ref uses. " +
			"Capped at 64 KiB: when the file lists do not fit, every directory lists the same number of files " +
			"and says files_total and files_truncated; when no file list fits, the warnings are cut too and end " +
			"with warnings_truncated. Totals, skip counts and warnings_total stay exact.",
	}
	describeTool.InputSchema = schemaFor[DescribeJobInput](func(properties map[string]*jsonschema.Schema) {
		jobArgument(properties["job"])
		bounded(properties["node_page"], 1, maxNodePages, 1)
	})
	register(s, describeTool, s.handleDescribeJob)

	listFailuresTool := &mcp.Tool{
		Name: "attribution_list_failures", Title: "List catalog failures",
		Annotations: &mcp.ToolAnnotations{
			Title:        "List catalog failures",
			ReadOnlyHint: true, DestructiveHint: pointer(false), IdempotentHint: true, OpenWorldHint: pointer(false),
		},
		Description: "List entries of the NVIDIA Attribution failure catalog compiled into this server (378 " +
			"entries at the pinned commit), 25 per page, sorted by id, filtered by category, likely owner, " +
			"severity and recommended operational state. Each entry has its id, title, category, likely owner, " +
			"severity, operational state, ordered remediation steps and verification status. Reads no log and " +
			"calls no Service. Use attribution_explain_failure for one entry's full text.",
	}
	listFailuresTool.InputSchema = schemaFor[ListFailuresInput](func(properties map[string]*jsonschema.Schema) {
		properties["category"].Enum = enum([]string{catalog.Any}, catalog.Categories)
		properties["category"].Default = defaultValue(catalog.Any)
		properties["likely_owner"].Enum = enum([]string{catalog.Any}, catalog.LikelyOwners)
		properties["likely_owner"].Default = defaultValue(catalog.Any)
		properties["severity"].Enum = enum([]string{catalog.Any}, catalog.Severities)
		properties["severity"].Default = defaultValue(catalog.Any)
		properties["operational_state"].Enum = enum([]string{catalog.Any}, catalog.OperationalStates)
		properties["operational_state"].Default = defaultValue(catalog.Any)
		bounded(properties["page"], 1, maxFailurePages, 1)
	})
	register(s, listFailuresTool, s.handleListFailures)

	explainTool := &mcp.Tool{
		Name: "attribution_explain_failure", Title: "Explain a catalog failure",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Explain a catalog failure",
			ReadOnlyHint: true, DestructiveHint: pointer(false), IdempotentHint: true, OpenWorldHint: pointer(false),
		},
		Description: "Return one failure catalog entry in full: aliases, summary, technical details, the " +
			"tenant SRE's title, impact, action and support details, the recommended operational state and " +
			"remediation steps, the documented signals (patterns shown as text, never matched against logs), " +
			"related entries, references and review date. Capped at 16 KiB; truncated says when text was cut. " +
			"Reads no log and calls no Service. Use attribution_list_failures to find an id.",
	}
	explainTool.InputSchema = schemaFor[ExplainFailureInput](func(properties map[string]*jsonschema.Schema) {
		properties["failure_id"].Pattern = catalog.IDPattern.String()
		properties["failure_id"].MaxLength = pointer(maxFailureIDLen)
	})
	register(s, explainTool, s.handleExplainFailure)

	if s.client == nil {
		return
	}

	diagnoseTool := &mcp.Tool{
		Name: "attribution_diagnose_job", Title: "Diagnose a job",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Diagnose a job",
			ReadOnlyHint: false, DestructiveHint: pointer(false), IdempotentHint: true, OpenWorldHint: pointer(false),
		},
		Description: "Send one job's log files (the last MAX_FILE_MIB of each, up to MAX_JOB_MIB in all) to the " +
			"local Attribution Service in a session of its own, get the Service's verdict, and delete the " +
			"session. Returns terminal_state and sub_domain (branch on these; attribution_outcome is the " +
			"Service's raw string they come from), the root symptom with its catalog entry and file_ref, " +
			"responsible_nodes (from bad node sites on job nodes only), log_text_node_hints (job nodes a " +
			"tenant-written log line names: unverified, and never blame), node_pairs, up to max_symptoms " +
			"symptoms, evidence (how much reached the Service, by source), caveats, partial and warnings. No raw " +
			"log text is returned. It reads the job's files and creates and deletes one Service session; it " +
			"changes no file. A repeat within 30 minutes over unchanged files is served from the cache, unless " +
			"that verdict lost evidence to the Service (caveat observations_failed, observation_not_processed " +
			"or storage_full): then it runs again. The Service's version is part of the cache key, so a repeat " +
			"still needs the Service to answer its version check (cached for 60 seconds); while it is down, " +
			"attribution_get_symptom_chain still reads the cached diagnosis. One " +
			"diagnosis at a time, a second call is refused (busy), and new ones wait for the interval. Capped at " +
			"64 KiB: node lists are bounded (each with a _total and a _truncated field) and symptoms are " +
			"trimmed last first; the verdict, root, caveats and evidence are never trimmed. Use " +
			"attribution_describe_job first to see what would be sent, and attribution_get_symptom_chain for " +
			"the decision graph.",
	}
	diagnoseTool.InputSchema = schemaFor[DiagnoseInput](func(properties map[string]*jsonschema.Schema) {
		jobArgument(properties["job"])
		properties["sources"].Items = &jsonschema.Schema{Type: "string", Enum: enum(logSources)}
		properties["sources"].Type, properties["sources"].Types = "array", nil
		properties["sources"].MinItems = pointer(1)
		properties["sources"].MaxItems = pointer(len(logSources))
		properties["sources"].UniqueItems = true
		properties["sources"].Default = defaultValue(logSources)
		bounded(properties["max_symptoms"], 1, maxSymptomsCap, defaultSymptoms)
		properties["include_demoted"].Default = defaultValue(false)
	})
	register(s, diagnoseTool, s.handleDiagnose)

	chainTool := &mcp.Tool{
		Name: "attribution_get_symptom_chain", Title: "Get the symptom chain",
		Annotations: &mcp.ToolAnnotations{
			Title:        "Get the symptom chain",
			ReadOnlyHint: true, DestructiveHint: pointer(false), IdempotentHint: true, OpenWorldHint: pointer(false),
		},
		Description: "Show the decision graph of the diagnosis attribution_diagnose_job last returned for a job " +
			"(fresh or from the cache): path_to_outcome, the " +
			"node indexes from the root evidence to the OUTCOME node; then 50 decision nodes per page, " +
			"optionally from one pipeline stage only, each with its stage, action (CREATED, MATCHED, REMOVED, " +
			"PRUNED), fenced symptom and reason, rule, node, time and file_ref; the edges between node " +
			"indexes; and counts per stage. A symptom the pipeline pruned shows here and not in the diagnosis. " +
			"Reads only the cache: it sends nothing and reads no file. With no diagnosis of the job in the last " +
			"30 minutes it fails with no_cached_verdict; run attribution_diagnose_job first. With the cache off " +
			"(ATTRIBUTION_MCP_CACHE_MIB=0), or when that diagnosis was too large to cache (caveat not_cached), " +
			"it fails with chain_unavailable, and diagnosing again will not help.",
	}
	chainTool.InputSchema = schemaFor[ChainInput](func(properties map[string]*jsonschema.Schema) {
		jobArgument(properties["job"])
		properties["stage"].Enum = enum(stages)
		properties["stage"].Default = defaultValue(stageAll)
		bounded(properties["page"], 1, maxChainPages, 1)
	})
	register(s, chainTool, s.handleChain)
}
