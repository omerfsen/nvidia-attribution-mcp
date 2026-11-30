# Copyright (c) 2026, Omer Sen.
# Licensed under the Apache License, Version 2.0; see LICENSE.
"""Write the parity goldens in testdata/goldens/ with the pinned Blueprint's own functions.

Run it with `make goldens`, which uses the Python 3.12 venv in lab/.venv (lab/goldens/setup.sh)
as `python -I`: no PYTHONPATH, no user site, and no network. The Blueprint and its generated
Service client are imported from the verified upstream tree in lab/service/.work/src, which
`make lab-fetch` checks against the pinned commit and tree.

Three goldens, each compared entry by entry by pkg/entries' Go tests:

- corpus-rows.json: one contexts.json row per corpus config (blueprint/examples/static/configs,
  staged in testdata/lab/configs), with gpus_per_node 8 as every config sets.
- corpus-info.jsonl: _build_attributor_info(ctx) per row, as the generated client puts it on the
  wire. The nodes object (37,006 nodes in all) is kept as its count and the SHA-256 of its exact
  compact JSON in Python's insertion order.
- corpus-observations.jsonl: every observation LocalFileLogConnector.collect(ctx) builds for the
  corpus (applog and syslog), one line each, with the file it came from.
- ported-cases.json: the inputs of upstream's own tests at the pin
  (tests/connectors/logs/test_syslog_entries.py and local_file/test_connector.py, the cases that
  apply to a connector without path templates), plus a few decoding cases of our own, with the
  upstream output for each.
"""

import base64
import hashlib
import json
import os
import shutil
import sys
import tempfile
import tomllib
from datetime import datetime, timezone
from pathlib import Path
from types import SimpleNamespace

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent
SRC = REPO / "lab" / "service" / ".work" / "src"
CORPUS = REPO / "testdata" / "lab"
OUT = REPO / "testdata" / "goldens"

sys.path[:0] = [str(SRC / "blueprint" / "src"), str(SRC / "service" / "service-app" / "nvidia_attribution_client")]

from loguru import logger  # noqa: E402
from nvidia_attribution_client import ApiClient, ObservationV2  # noqa: E402

from attribution_blueprint.connectors.logs.local_file import LocalFileLogConnector  # noqa: E402
from attribution_blueprint.connectors.logs.syslog import syslog_entries_from_text  # noqa: E402
from attribution_blueprint.orchestrator import AttributionOrchestrator  # noqa: E402
from attribution_blueprint.types import Source  # noqa: E402

logger.remove()  # upstream's warnings are not part of the output
API = ApiClient()
PIN = (REPO / "lab" / "service" / "pin.env").read_text()


def pin_value(name: str) -> str:
    for line in PIN.splitlines():
        if line.startswith(name + "="):
            return line.split("=", 1)[1].strip().strip("'\"")
    raise SystemExit(f"gen: {name} missing from pin.env")


def wire(observation: dict) -> dict:
    """The observation as the generated client sends it, with its body decoded."""
    sent = API.sanitize_for_serialization(ObservationV2.model_validate(observation))
    return {"context": sent["context"], "entries": json.loads(sent["body"])}


class RecordingConnector(LocalFileLogConnector):
    """LocalFileLogConnector that remembers which file each read was, in order."""

    def __init__(self, **kwargs):
        super().__init__(**kwargs)
        self.reads: list[tuple[Path, bool]] = []

    def _read(self, path: Path) -> str:
        body = super()._read(path)
        self.reads.append((path, body != ""))
        return body


def collect(connector: RecordingConnector, ctx: dict, base: Path) -> list[dict]:
    observations = connector.collect(ctx)
    paths = [path for path, non_empty in connector.reads if non_empty]
    assert len(paths) == len(observations), (len(paths), len(observations))
    out = []
    for path, observation in zip(paths, observations):
        relative = path.relative_to(base).as_posix()
        out.append({"path": relative, **wire(observation)})
    return out


def corpus() -> None:
    sample = CORPUS / "sample-data"
    rows, infos, observations = [], [], []
    orchestrator = SimpleNamespace(gpus_per_node=8)

    for config_path in sorted((CORPUS / "configs").glob("*.toml")):
        config = tomllib.loads(config_path.read_text())
        static = config["eca"]["static"]
        assert config["workload"]["gpus_per_node"] == 8, config_path
        start = datetime.fromisoformat(static["start_time"])
        end = datetime.fromisoformat(static["end_time"])
        ctx = {
            "id": static["id"],
            "job_id": static["id"],
            "nodes": list(static["nodes"]),
            "start_time": start,
            "end_time": end,
            "state": static.get("state", "UNKNOWN"),
            "workload_type": static.get("workload_type", ""),
            "workload_framework": static.get("workload_framework", ""),
            "scheduler": "static",
            "attempt_id": "0",
            # Sent by upstream; this server sends name = id and username "" instead.
            "name": static.get("name", ""),
            "user_name": static.get("user_name", ""),
        }
        rows.append(
            {
                "id": ctx["id"],
                "start_time": static["start_time"],
                "end_time": static["end_time"],
                "nodes": ctx["nodes"],
                "state": ctx["state"],
                "workload_type": ctx["workload_type"],
                "workload_framework": ctx["workload_framework"],
                "gpus_per_node": 8,
            }
        )

        info = API.sanitize_for_serialization(AttributionOrchestrator._build_attributor_info(orchestrator, ctx))
        nodes = info["workload"].pop("nodes")
        compact = json.dumps(nodes, separators=(",", ":"))
        info["workload"]["nodes"] = {
            "count": len(nodes),
            "sha256": hashlib.sha256(compact.encode()).hexdigest(),
        }
        infos.append({"job": ctx["id"], "info": info})

        applog_dir = sample / "applog" / ctx["id"]
        syslog_dir = sample / "syslog" / ctx["id"]
        for source, template in ((Source.APPLOG, applog_dir), (Source.SYSLOG, syslog_dir)):
            connector = RecordingConnector(log_path_templates=[str(template)], source=source)
            for item in collect(connector, ctx, sample):
                observations.append({"job": ctx["id"], "source": source.value, **item})

    # One compact row per line: the node lists are long.
    (OUT / "corpus-rows.json").write_text(
        "[\n" + ",\n".join(json.dumps(row, separators=(",", ":")) for row in rows) + "\n]\n"
    )
    write_lines(OUT / "corpus-info.jsonl", infos)
    write_lines(OUT / "corpus-observations.jsonl", observations)
    print(f"gen: corpus: {len(rows)} rows, {len(observations)} observations")


# Upstream's test inputs at the pin. Each case names the test it comes from.
WINDOW_START = "2026-01-05T11:00:00+00:00"
WINDOW_END = "2026-01-05T12:00:00+00:00"

SYSLOG_TEXT_CASES = [
    # test_syslog_entries.py
    ("test_supported_timestamp_line_is_dated_from_the_line[iso]", "2026-01-05T11:59:03Z node-a kernel: iso\n", None, "node-a", WINDOW_END),
    ("test_supported_timestamp_line_is_dated_from_the_line[rfc5424]", "<34>1 2026-01-05T11:59:03Z node-a app - - - rfc5424\n", None, "node-a", WINDOW_END),
    ("test_supported_timestamp_line_is_dated_from_the_line[rfc3164]", "Jan  5 11:59:03 node-a kernel: rfc3164\n", None, "node-a", WINDOW_END),
    ("test_supported_timestamp_line_is_dated_from_the_line[dmesg-ctime]", "[Mon Jan  5 11:59:03 2026] nvidia-nvlink: dmesg -T\n", None, "node-a", WINDOW_END),
    ("test_nanosecond_iso_fraction_is_kept_to_the_microsecond", "2026-01-05T11:59:03.123456789Z node-a kernel: nano\n", None, "node-a", WINDOW_END),
    ("test_offsetless_line_is_dated_in_the_execution_context_timezone", "Jan  5 03:30:00 node-a kernel: oom-killer\n", "America/Los_Angeles", "node-a", WINDOW_END),
    ("test_yearless_december_line_in_a_january_window_is_dated_to_the_previous_year", "Dec 31 23:59:03 node-a kernel: stale oom\n", None, "node-a", WINDOW_END),
    ("test_yearless_leap_day_line_is_dated_to_the_preceding_leap_year", "Feb 29 12:00:00 node-a kernel: leap day\n", None, "node-a", "2025-03-01T00:00:00+00:00"),
    ("test_yearless_line_is_not_dated_past_a_window_end_in_another_year", "Dec 31 23:00:00 node-a kernel: stale oom\n", "America/New_York", "node-a", "2026-01-01T02:00:00+00:00"),
    (
        "test_lines_without_a_parseable_timestamp_are_dropped_with_one_warning",
        "[12345.678901] NVRM: Xid 43\nnode-a nvrm\n2026-01-05 node-a kernel: date with no time\n2026-01-05T11:59:03Z node-a kernel: ok\n",
        None,
        "node-a",
        WINDOW_END,
    ),
    ("test_known_node_is_declared_on_every_entry_and_omitted_when_unknown[node]", "2026-01-05T11:59:03Z node-a kernel: ok\n", None, "node-a", WINDOW_END),
    ("test_known_node_is_declared_on_every_entry_and_omitted_when_unknown[none]", "2026-01-05T11:59:03Z node-a kernel: ok\n", None, None, WINDOW_END),
]

# local_file/test_connector.py: (test, source, nodes, max_bytes, files as (relative path, bytes)).
LOCAL_FILE_CASES = [
    ("test_reads_existing_file_and_emits_one_observation", "applog", ["node-a"], None,
     [("applog/12345/12345.log", b"line one\nline two\nline three\n")]),
    ("test_max_bytes_reads_tail", "applog", ["node-a"], 100,
     [("applog/12345/big.log", b"HEAD-content-that-should-be-dropped" + b"x" * (1000 - 35 - 30) + b"TAIL-content-that-must-survive")]),
    ("test_max_bytes_smaller_than_file_reads_all", "applog", ["node-a"], 1024,
     [("applog/12345/small.log", b"short content")]),
    ("test_decode_errors_replaced", "applog", ["node-a"], None,
     [("applog/12345/binary.log", b"valid \xff\xfe binary trailing")]),
    ("test_max_bytes_string_form_reads_tail", "applog", ["node-a"], 100,
     [("applog/12345/big.log", b"x" * 900 + b"FINAL")]),
    ("test_directory_template_expands_to_all_files", "applog", ["node-a"], None,
     [("applog/12345/node_0.err", b"rank0 error"), ("applog/12345/node_1.err", b"rank1 error"),
      ("applog/12345/node_2.err", b"rank2 error")]),
    ("test_syslog_directory_expands_context_node_directories", "syslog", ["node-a", "node-b", "node-c"], None,
     [("syslog/12345/node-a/kernel.log", b"2026-05-01T00:00:03Z node-a kernel\nnode-a nvrm\n"),
      ("syslog/12345/node-b/messages.log", b"May  1 00:00:04 node-b kernel: oops\n"),
      ("syslog/12345/node-b/undated.log", b"node-b kernel\n")]),
    ("test_syslog_warns_when_no_context_node_directories_exist", "syslog", ["node-a", "node-b"], None,
     [("syslog/12345/(directory only)", None)]),
    # Ours: decoding, which this connector must match byte for byte.
    ("ours_truncated_sequence_is_one_replacement", "applog", ["node-a"], None,
     [("applog/12345/a.log", b"x \xe2\x82A \xf0\x9f\x98 \xed\xa0\x80 \xc0\xaf end\n")]),
    ("ours_tail_cut_mid_character", "applog", ["node-a"], 7,
     [("applog/12345/a.log", "ab€€€".encode())]),
]


def ported() -> None:
    cases = []
    for name, text, tz, node, window_end in SYSLOG_TEXT_CASES:
        ctx = {
            "id": "ctx-1",
            "nodes": ["node-a"],
            "start_time": datetime.fromisoformat(WINDOW_START),
            "end_time": datetime.fromisoformat(window_end),
        }
        if tz is not None:
            ctx["timezone"] = tz
        entries = syslog_entries_from_text(text, ctx, node=node)
        cases.append(
            {"kind": "syslog_text", "test": name, "text": text, "timezone": tz, "node": node,
             "start_time": WINDOW_START, "end_time": window_end, "entries": entries}
        )

    for name, source, nodes, max_bytes, files in LOCAL_FILE_CASES:
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            for relative, data in files:
                path = base / relative
                path.parent.mkdir(parents=True, exist_ok=True)
                if data is None:
                    continue  # only the directory
                path.write_bytes(data)
            ctx = {
                "id": "sluid-1",
                "job_id": "12345",
                "nodes": nodes,
                "start_time": datetime(2026, 5, 1, 0, 0, 0, tzinfo=timezone.utc),
                "end_time": datetime(2026, 5, 1, 1, 0, 0, tzinfo=timezone.utc),
            }
            kwargs = {"source": Source(source)}
            if max_bytes is not None:
                kwargs["max_bytes_per_file"] = max_bytes
            template = base / source / "12345"
            template.mkdir(parents=True, exist_ok=True)
            connector = RecordingConnector(log_path_templates=[str(template)], **kwargs)
            observations = collect(connector, ctx, base)
        cases.append(
            {
                "kind": "local_file",
                "test": name,
                "source": source,
                "nodes": nodes,
                "max_bytes": max_bytes,
                "start_time": "2026-05-01T00:00:00+00:00",
                "end_time": "2026-05-01T01:00:00+00:00",
                "files": [
                    {"path": relative, "content_b64": base64.b64encode(data).decode()}
                    for relative, data in files
                    if data is not None
                ],
                "observations": observations,
            }
        )

    write_json(OUT / "ported-cases.json", cases)
    print(f"gen: ported: {len(cases)} cases")


def write_json(path: Path, value) -> None:
    path.write_text(json.dumps(value, indent=1, ensure_ascii=False) + "\n")


def write_lines(path: Path, values) -> None:
    with path.open("w") as out:
        for value in values:
            out.write(json.dumps(value, ensure_ascii=False, separators=(",", ":")) + "\n")


def check_lock() -> None:
    """Refuse unless the tree has exactly the blobs internal/upstream/upstream.lock lists."""
    lock = REPO / "internal" / "upstream" / "upstream.lock"
    commit = pin_value("UPSTREAM_COMMIT")
    checked = 0
    for line in lock.read_text().splitlines():
        if line.startswith("#") or not line.strip():
            continue
        if line.startswith("commit "):
            if line.split()[1] != commit:
                raise SystemExit(f"gen: upstream.lock is for {line.split()[1]}, the pin is {commit}")
            continue
        if line.startswith("tags "):
            continue
        blob, path = line.split(None, 1)
        data = (SRC / path).read_bytes()
        actual = hashlib.sha1(b"blob %d\0" % len(data) + data).hexdigest()
        if actual != blob:
            raise SystemExit(f"gen: {path} is blob {actual}, upstream.lock says {blob}")
        checked += 1
    print(f"gen: upstream.lock: {checked} files match")


def main() -> None:
    assert sys.version_info[:2] == (3, 12), sys.version
    assert sys.flags.isolated, "run with python -I"
    if not (SRC / "blueprint" / "src" / "attribution_blueprint").is_dir():
        raise SystemExit("gen: no verified upstream tree; run make lab-fetch")
    check_lock()
    OUT.mkdir(parents=True, exist_ok=True)
    os.environ["TZ"] = "UTC"
    corpus()
    ported()
    meta = {
        "generator": "lab/goldens/gen.py",
        "python": sys.version.split()[0],
        "upstream_commit": pin_value("UPSTREAM_COMMIT"),
        "upstream_tree": pin_value("UPSTREAM_TREE"),
        "differences_skipped_in_comparison": [
            "metadata.agent (ours is nvidia-attribution-mcp/<version>/<random>)",
            "workload.name only where it differs from the row id (ours is always the id; equal on the corpus)",
            "workload.username (upstream sends the context's user_name; ours is always empty)",
            "context.is_prefiltered (upstream sends the default false; ours omits it)",
        ],
    }
    write_json(OUT / "README.json", meta)
    shutil.rmtree(OUT / "__pycache__", ignore_errors=True)


if __name__ == "__main__":
    main()
