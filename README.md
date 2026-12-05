# pig-community-packs

Pure-Go multi-extension PiG repository packaging the top 3 high-impact community Pi extensions as fused Go extensions with zero Python/Node runtime dependencies:

1. **`pig-sleep`** (`components/pig-sleep/extensions/pig-sleep`) — Go port of `pi-sleep-agent`:
   - 3-tier reviewable memory lifecycle stored under `<pigHome>/sleep/`:
     - **T0** (`t0-capture.jsonl`): automatic observation capture on `EventTurnEnd` with built-in secret redaction (API keys, Bearer tokens, PEM private keys, credential assignments).
     - **T1** (`t1-provisional.json`): distilled provisional memories with kind (`fact`, `preference`, `procedure`, `warning`), confidence, deduplication, and contradiction detection.
     - **T2** (`t2-approved.json`): human-approved permanent memories injected into `EventBeforeAgentStart`.
   - Slash commands: `/sleep status`, `/sleep dream`, `/sleep approve <id>`, `/sleep reject <id>`, `/sleep list [t0|t1|t2]`.
   - Tool: `sleep_remember`.

2. **`pig-plan-mode`** (`components/pig-plan-mode/extensions/pig-plan-mode`) — Go port of `@narumitw/pi-plan-mode`:
   - Read-only `/plan [on|off|toggle|status|clear]` collaboration mode backed by a cooperative `<pigHome>/workflow-mutex.json` lock.
   - Blocks mutating tools (`write`, `edit`, `bash`, `apply_patch`, `exec_command`, etc.) in `EventToolCall` while active, injects structured planning guidance in `EventBeforeAgentStart`, and tracks plan steps via `update_plan`.

3. **`pig-btw`** (`components/pig-btw/extensions/pig-btw`) — Go port of `pi-btw`:
   - Parallel side-question / tangent workflow: `/btw <question>`, `/btw:ask <question>` (read-only), `/btw:tangent <question>` (contextless), `/btw:history`, `/btw:inject`, `/btw:clear`.
   - Keeps side-thread history isolated from the main conversation context via `EventContext` filtering until explicitly promoted with `/btw:inject`.

## Build & Verify

```bash
PIG_SOURCE_ROOT=/path/to/PiG pig piglet build \
  piglets/pig-community-packs/piglet.yaml \
  --out ~/.local/bin/pig-community-packs
```
