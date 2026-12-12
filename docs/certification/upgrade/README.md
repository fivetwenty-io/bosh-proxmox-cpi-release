# BOSH Director Upgrade Test

The [BOSH CPI certification](https://github.com/cloudfoundry/bosh-cpi-certification) suite's Director Upgrade Test stands a Director up on one CPI release, deploys the upstream certification release under it, upgrades the Director onto a newer CPI release over the same state, and recreates the deployment through it. We run it against a Proxmox VE lab with `./scripts/certify`; [BOSH Director Upgrade Test](../upgrade.md) documents the setup and invocation.

## Latest run

**PASSED** on 2026-12-12: 0.14.2 to 0.14.3, 44 steps passed, 0 failed, in 1h10m12s. Full report: [runs/2026-12-12-023628.md](runs/2026-12-12-023628.md).

| Item | Value |
|---|---|
| CPI release before | 0.14.2 |
| CPI release after | 0.14.3 |
| bosh release | held |
| Stemcell | bosh-proxmox-kvm-ubuntu-noble-go_agent-light/1.383 |
| BOSH director | 282.1.13 |
| Certification suite revision | bbecb35 |
| Proxmox VE | 9.3.1 |

## Run history

| Date | Result | CPI upgrade | Steps failed | Wall clock | Report |
|---|---|---|---|---|---|
| 2026-12-12 | PASSED | 0.14.2 to 0.14.3 | 0 | 1h10m12s | [runs/2026-12-12-023628.md](runs/2026-12-12-023628.md) |
| 2026-12-10 | PASSED | 0.14.2 to candidate.tgz | 0 | 1h09m47s | [runs/2026-12-10-194343.md](runs/2026-12-10-194343.md) |
| 2026-12-05 | PASSED | 0.14.1 to 0.14.2 | 0 | 1h08m54s | [runs/2026-12-05-023155.md](runs/2026-12-05-023155.md) |
| 2026-12-04 | PASSED | 0.14.1 to candidate.tgz | 0 | 1h09m59s | [runs/2026-12-04-040820.md](runs/2026-12-04-040820.md) |
| 2026-11-28 | PASSED | 0.14.0 to 0.14.1 | 0 | 1h09m22s | [runs/2026-11-28-023148.md](runs/2026-11-28-023148.md) |
| 2026-11-27 | PASSED | 0.14.0 to candidate.tgz | 0 | 1h09m57s | [runs/2026-11-27-143000.md](runs/2026-11-27-143000.md) |
| 2026-11-26 | PASSED | 0.13.3 to candidate.tgz | 0 | 1h09m03s | [runs/2026-11-26-025636.md](runs/2026-11-26-025636.md) |
| 2026-11-25 | PASSED | 0.13.2 to candidate.tgz | 0 | 1h08m26s | [runs/2026-11-25-193848.md](runs/2026-11-25-193848.md) |
| 2026-11-25 | PASSED | 0.13.1 to candidate.tgz | 0 | 1h12m50s | [runs/2026-11-25-024454.md](runs/2026-11-25-024454.md) |
| 2026-11-21 | PASSED | 0.11.0 to 0.11.1 | 0 | 1h07m52s | [runs/2026-11-21-023131.md](runs/2026-11-21-023131.md) |
| 2026-11-17 | PASSED | 0.10.3 to candidate.tgz | 0 | 1h08m34s | [runs/2026-11-17-232331.md](runs/2026-11-17-232331.md) |
| 2026-11-12 | PASSED | 0.9.7 to candidate.tgz | 0 | 1h08m27s | [runs/2026-11-12-143642.md](runs/2026-11-12-143642.md) |
| 2026-11-12 | FAILED | 0.9.7 to candidate.tgz | 1 | 5m45s | [runs/2026-11-12-092001.md](runs/2026-11-12-092001.md) |
| 2026-11-12 | PASSED | 0.9.6 to candidate.tgz | 0 | 1h03m40s | [runs/2026-11-12-023352.md](runs/2026-11-12-023352.md) |
| 2026-11-12 | FAILED | 0.9.6 to candidate.tgz | 1 | 36m18s | [runs/2026-11-12-011240.md](runs/2026-11-12-011240.md) |
| 2026-11-07 | PASSED | 0.9.4 to 0.9.5 | 0 | 1h07m12s | [runs/2026-11-07-023135.md](runs/2026-11-07-023135.md) |
| 2026-11-02 | PASSED | 0.9.5 to candidate.tgz | 0 | 1h10m20s | [runs/2026-11-02-220122.md](runs/2026-11-02-220122.md) |
| 2026-10-31 | PASSED | 0.9.4 to 0.9.5 | 0 | 1h17m49s | [runs/2026-10-31-023328.md](runs/2026-10-31-023328.md) |
| 2026-10-24 | PASSED | 0.9.4 to 0.9.5 | 0 | 1h07m45s | [runs/2026-10-24-023946.md](runs/2026-10-24-023946.md) |
| 2026-10-20 | PASSED | 0.9.4 to candidate.tgz | 0 | 1h06m26s | [runs/2026-10-20-195650.md](runs/2026-10-20-195650.md) |
| 2026-10-19 | PASSED | 0.9.4 to candidate.tgz | 0 | 1h03m41s | [runs/2026-10-19-163817.md](runs/2026-10-19-163817.md) |
| 2026-10-17 | PASSED | 0.9.3 to 0.9.4 | 0 | 1h01m08s | [runs/2026-10-17-023845.md](runs/2026-10-17-023845.md) |
| 2026-10-14 | PASSED | 0.9.3 to candidate.tgz | 0 | 1h01m07s | [runs/2026-10-14-000442.md](runs/2026-10-14-000442.md) |
| 2026-10-13 | PASSED | 0.9.3 to dev (bosh-proxmox-cpi-dev-20261013140009.tgz) | 0 | 1h08m47s | [runs/2026-10-13-100004.md](runs/2026-10-13-100004.md) |
| 2026-10-11 | PASSED | 0.9.2 to candidate.tgz | 0 | 1h00m51s | [runs/2026-10-11-172650.md](runs/2026-10-11-172650.md) |
| 2026-10-10 | PASSED | 0.9.1 to candidate.tgz | 0 | 1h01m30s | [runs/2026-10-10-184709.md](runs/2026-10-10-184709.md) |
| 2026-10-10 | PASSED | 0.9.0 to 0.9.1 | 0 | 1h00m11s | [runs/2026-10-10-024930.md](runs/2026-10-10-024930.md) |
| 2026-10-06 | PASSED | 0.9.0 to candidate.tgz | 0 | 57m31s | [runs/2026-10-06-111024.md](runs/2026-10-06-111024.md) |
| 2026-10-03 | FAILED | 0.8.0 to 0.8.1 | 1 | 1m52s | [runs/2026-10-03-024941.md](runs/2026-10-03-024941.md) |
| 2026-09-26 | FAILED | 0.7.3 to 0.8.0 | 1 | 1m53s | [runs/2026-09-26-023821.md](runs/2026-09-26-023821.md) |
| 2026-09-19 | FAILED | 0.7.3 to 0.8.0 | 1 | 1m53s | [runs/2026-09-19-023804.md](runs/2026-09-19-023804.md) |
| 2026-09-12 | PASSED | 0.5.1 to 0.5.2 | 0 | 59m18s | [runs/2026-09-12-023853.md](runs/2026-09-12-023853.md) |
| 2026-09-05 | PASSED | 0.5.1 to 0.5.2 | 0 | 58m35s | [runs/2026-09-05-023803.md](runs/2026-09-05-023803.md) |
| 2026-08-29 | PASSED | 0.5.0 to 0.5.1 | 0 | 1h01m15s | [runs/2026-08-29-023417.md](runs/2026-08-29-023417.md) |
| 2026-08-24 | PASSED | 0.3.0 to 0.4.0 | 0 | 1h00m11s | [runs/2026-08-24-142623.md](runs/2026-08-24-142623.md) |
| 2026-08-24 | FAILED | 0.3.0 to 0.4.0 | 1 | 2m01s | [runs/2026-08-24-141709.md](runs/2026-08-24-141709.md) |
| 2026-08-22 | PASSED | 0.3.0 to 0.4.0 | 0 | 1h00m09s | [runs/2026-08-22-024655.md](runs/2026-08-22-024655.md) |
| 2026-08-21 | PASSED | 0.2.0 to 0.3.0 | 0 | 59m57s | [runs/2026-08-21-154407.md](runs/2026-08-21-154407.md) |
| 2026-08-21 | PASSED | 0.2.0 to 0.3.0 | 0 | 57m58s | [runs/2026-08-21.md](runs/2026-08-21.md) |
| 2026-08-20 | PASSED | 0.2.0 to dev (bosh-pve-cpi-dev-20260821012107.tgz) | 0 | 56m19s | [runs/2026-08-20.md](runs/2026-08-20.md) |
| 2026-08-19 | PASSED | 0.1.2 to bosh-pve-cpi-dev-20260819230911.tgz | 0 | 16m24s | [runs/2026-08-19.md](runs/2026-08-19.md) |
