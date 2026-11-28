# Upstream sample corpus (lab copy)

The synthetic 118-job static corpus from the NVIDIA Attribution project, copied unchanged for this repo's
end-to-end tests. Every job in it is a failure; it has no Pass job and no health_check data.

| Here | Upstream path at the pin |
|---|---|
| `sample-data/` | `blueprint/docs/sample-data/static/` (minus the empty `out/.gitkeep`): `applog/`, `syslog/`, `sample-jobs.json`, `representative-jobs.json`, `static-sample.toml`, `README.md` |
| `configs/` | `blueprint/examples/static/configs/` (the 118 per-job TOML files) |
| `LICENSE` | `blueprint/LICENSE`, the license closest to these files (Apache-2.0) |

- **Provenance:** `SOURCES` names the upstream URL, commit `6bbb99c05e318435f7b86d0233b1deb73ea0f621`,
  its tree and tags, and the git blob hash of each file.
- **Check:** `make lab-corpus-verify` hashes every file again (`git hash-object --no-filters`) and fails on any
  change, a missing or extra file at any depth, a symlink, or a file count other than the pin's 452. Only the
  top-level `SOURCES` and `README.md` are exempt. It needs no clone and no network. `.gitattributes` marks
  `testdata/lab/**` as `-text`, so git never rewrites line endings here.
- **Refresh:** `make lab-corpus` copies the files again from the verified upstream tree (`make lab-fetch`).
  Never edit them by hand.
- **License:** Apache-2.0, Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. See `LICENSE` here and the
  repo's `NOTICE`.
