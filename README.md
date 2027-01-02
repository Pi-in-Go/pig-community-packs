<p align="center">
  <img src="https://raw.githubusercontent.com/Pi-in-Go/pig-community-packs/main/assets/card.webp" alt="pig-community-packs — PiG Piglet" width="100%">
</p>

<h1 align="center">pig-community-packs</h1>

<p align="center">
  Go ports of community Pi extensions (pig-sleep, pig-plan-mode, pig-btw) for PiG.
</p>

<p align="center">
  <a href="https://github.com/Pi-in-Go/pig-community-packs/actions/workflows/ci.yml"><img src="https://github.com/Pi-in-Go/pig-community-packs/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <img src="https://img.shields.io/badge/Go-1.26+-00ADD8" alt="Go: 1.26+">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-blue" alt="License: MIT"></a>
  <br>
  <a href="https://github.com/Pi-in-Go/pig-community-packs"><img src="https://img.shields.io/badge/Packages-3%20extensions-8A2BE2" alt="Packages: 3 extensions"></a>
  <a href="https://pi-in-go.dev"><img src="https://img.shields.io/badge/PiG-pi--in--go.dev-25c99b" alt="PiG: pi-in-go.dev"></a>
</p>

---

`pig-community-packs` packages three community Pi extensions ported to Go for [PiG](https://github.com/Pi-in-Go/PiG), installable individually or fused into one Piglet binary.

## Packages

| Package | Upstream | Purpose |
| --- | --- | --- |
| `components/pig-sleep` | `pi-sleep-agent` | Three-tier reviewable memory lifecycle (`t0-capture`, `t1-provisional`, `t2-approved`), `/sleep`, and `sleep_remember` |
| `components/pig-plan-mode` | `@narumitw/pi-plan-mode` | Read-only `/plan [on\|off\|toggle\|status\|clear]` mode with reviewed read-only Bash commands, `PI_PLAN_MODE` startup, and structured questions |
| `components/pig-btw` | `pi-btw` | Isolated side-question commands (`/btw`, `/btw:ask`, `/btw:tangent`, `/btw:history`, `/btw:inject`, `/btw:clear`) and remappable shortcut bindings |

## Upstream pins and target

Ported for `PiG 1.0.0` against `Pi-in-Go/PiG` `main` commit `0bb694b81fec37c898384b1b33948f79711cb67d` and Go SDK `github.com/Pi-in-Go/PiG/extensions/sdk` `v0.9.6`.

| Package | Upstream version | Upstream commit |
| --- | --- | --- |
| `components/pig-sleep` | `pi-sleep-agent@0.8.31` | `95d741dd138feef47906c4af081597985a5403f4` |
| `components/pig-plan-mode` | `@narumitw/pi-plan-mode@0.70.0` | `cd65882abdf70456c5bbc434dbcd2ac9d65f1ffc` |
| `components/pig-btw` | `pi-btw@0.11.1` | `fbee10879d6d186ae18cb502511ce27c8c35d650` |

## Install a single package

```sh
pig install ./components/pig-sleep
pig install ./components/pig-plan-mode
pig install ./components/pig-btw
```

## Test

```sh
go -C components/pig-sleep/extensions/pig-sleep test -count=1 ./...
go -C components/pig-plan-mode/extensions/pig-plan-mode test -count=1 ./...
go -C components/pig-btw/extensions/pig-btw test -count=1 ./...
```

## Upstream and license

Licensed under [MIT](LICENSE). Upstream references and parity records are in [`piglets/pig-community-packs/provenance.json`](piglets/pig-community-packs/provenance.json) and [`piglets/pig-community-packs/PARITY.md`](piglets/pig-community-packs/PARITY.md).

## Trademark

Pig is an independent project inspired by Pi. Pi is a trademark of Earendil Inc. Pig is not affiliated with, endorsed by, or sponsored by Earendil Inc.
