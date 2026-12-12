# BOSH Acceptance Tests

The [BOSH Acceptance Tests](https://github.com/cloudfoundry/bosh-acceptance-tests) (BATS) exercise a live BOSH director end to end through the CPI under test: deploys, recreates, persistent disks, cloud-check resolutions, manual networking with static IP changes, and the stemcell's agent and supervision contract. We run the suite against a Proxmox VE lab with `./scripts/bats`; [Running BATS](../bats.md) documents the setup and invocation.

## Latest run

**PASSED** on 2026-12-12: 47 examples, 0 failures, 11 skipped, in 2h23m45s. Full report: [runs/2026-12-12-041436.md](runs/2026-12-12-041436.md).

| Item | Value |
|---|---|
| CPI release | v0.14.3-2-gdf8e7952-dirty |
| BATS revision | cd2d8e4 |
| BOSH director | 282.1.13 |
| Stemcell | bosh-proxmox-kvm-ubuntu-noble-go_agent-light/1.383 |
| Proxmox VE | 9.3.1 |

## Run history

| Date | Result | Examples | Failures | Wall clock | Report |
|---|---|---|---|---|---|
| 2026-12-12 | PASSED | 47 | 0 | 2h23m45s | [runs/2026-12-12-041436.md](runs/2026-12-12-041436.md) |
| 2026-12-10 | PASSED | 47 | 0 | 2h23m54s | [runs/2026-12-10-212133.md](runs/2026-12-10-212133.md) |
| 2026-12-05 | PASSED | 47 | 0 | 2h23m38s | [runs/2026-12-05-040807.md](runs/2026-12-05-040807.md) |
| 2026-12-04 | PASSED | 47 | 0 | 2h23m42s | [runs/2026-12-04-054553.md](runs/2026-12-04-054553.md) |
| 2026-11-28 | PASSED | 47 | 0 | 2h23m32s | [runs/2026-11-28-040846.md](runs/2026-11-28-040846.md) |
| 2026-11-27 | PASSED | 47 | 0 | 2h23m31s | [runs/2026-11-27-160800.md](runs/2026-11-27-160800.md) |
| 2026-11-26 | PASSED | 47 | 0 | 2h23m44s | [runs/2026-11-26-043251.md](runs/2026-11-26-043251.md) |
| 2026-11-25 | PASSED | 47 | 0 | 2h23m41s | [runs/2026-11-25-211455.md](runs/2026-11-25-211455.md) |
| 2026-11-25 | PASSED | 47 | 0 | 2h23m36s | [runs/2026-11-25-042505.md](runs/2026-11-25-042505.md) |
| 2026-11-21 | PASSED | 47 | 0 | 2h23m19s | [runs/2026-11-21-040620.md](runs/2026-11-21-040620.md) |
| 2026-11-18 | PASSED | 47 | 0 | 2h23m20s | [runs/2026-11-18-005936.md](runs/2026-11-18-005936.md) |
| 2026-11-12 | PASSED | 47 | 0 | 2h23m02s | [runs/2026-11-12-161157.md](runs/2026-11-12-161157.md) |
| 2026-11-12 | PASSED | 47 | 0 | 2h22m49s | [runs/2026-11-12-040443.md](runs/2026-11-12-040443.md) |
| 2026-11-02 | PASSED | 47 | 0 | 2h23m36s | [runs/2026-11-02-234114.md](runs/2026-11-02-234114.md) |
| 2026-10-31 | PASSED | 47 | 0 | 2h22m58s | [runs/2026-10-31-041817.md](runs/2026-10-31-041817.md) |
| 2026-10-24 | PASSED | 47 | 0 | 2h22m47s | [runs/2026-10-24-041426.md](runs/2026-10-24-041426.md) |
| 2026-10-20 | PASSED | 47 | 0 | 2h22m52s | [runs/2026-10-20-212947.md](runs/2026-10-20-212947.md) |
| 2026-10-19 | PASSED | 47 | 0 | 2h22m53s | [runs/2026-10-19-180930.md](runs/2026-10-19-180930.md) |
| 2026-10-17 | PASSED | 47 | 0 | 2h22m40s | [runs/2026-10-17-040625.md](runs/2026-10-17-040625.md) |
| 2026-10-14 | PASSED | 47 | 0 | 2h22m48s | [runs/2026-10-14-013213.md](runs/2026-10-14-013213.md) |
| 2026-10-13 | PASSED | 46 | 0 | 2h13m43s | [runs/2026-10-13-164220-secondary-only.md](runs/2026-10-13-164220-secondary-only.md) |
| 2026-10-13 | FAILED | 94 | 7 | 4h36m02s | [runs/2026-10-13-120453.md](runs/2026-10-13-120453.md) |
| 2026-10-11 | PASSED | 47 | 0 | 2h22m57s | [runs/2026-10-11-185403.md](runs/2026-10-11-185403.md) |
| 2026-10-10 | PASSED | 47 | 0 | 2h22m57s | [runs/2026-10-10-201503.md](runs/2026-10-10-201503.md) |
| 2026-10-10 | PASSED | 47 | 0 | 2h22m36s | [runs/2026-10-10-041549.md](runs/2026-10-10-041549.md) |
| 2026-10-06 | PASSED | 47 | 0 | 2h22m28s | [runs/2026-10-06-123401.md](runs/2026-10-06-123401.md) |
| 2026-09-12 | PASSED | 47 | 0 | 2h21m33s | [runs/2026-09-12-040359.md](runs/2026-09-12-040359.md) |
| 2026-09-05 | PASSED | 47 | 0 | 2h21m33s | [runs/2026-09-05-040215.md](runs/2026-09-05-040215.md) |
| 2026-08-29 | PASSED | 47 | 0 | 2h21m36s | [runs/2026-08-29-040219.md](runs/2026-08-29-040219.md) |
| 2026-08-24 | PASSED | 47 | 0 | 2h21m43s | [runs/2026-08-24-155302.md](runs/2026-08-24-155302.md) |
| 2026-08-22 | PASSED | 47 | 0 | 2h21m39s | [runs/2026-08-22-041333.md](runs/2026-08-22-041333.md) |
| 2026-08-21 | PASSED | 47 | 0 | 2h21m51s | [runs/2026-08-21-171022.md](runs/2026-08-21-171022.md) |
| 2026-08-20 | PASSED | 47 | 0 | 2h21m51s | [runs/2026-08-20.md](runs/2026-08-20.md) |
| 2026-08-18 | PASSED | 47 | 0 | 2h22m20s | [runs/2026-08-18.md](runs/2026-08-18.md) |
