# Context management and compaction, shipped

Every stage below has shipped, and so has the automatic compaction this plan
put off. What follows this section is the plan as written, kept for its
reasoning; where it and the code disagree, the code and the README (the
`/compact`, `/trim` and `/autocompact` rows and the paragraph after the
commands table) are right.

## How it turned out

- **Stage 1, `/trim`.** As planned: `/trim [bytes]` is the mechanical trim,
  `/compact [note]` the summary (`98486b7`, `7847eae`).
- **Stage 2, derived ceiling.** As planned, with `ContextWindow` defaulting to
  128 000 (`ee5d2dc`, `da5e76c`). A model's window now comes first from the
  provider's `contextWindows`, then the provider's model list (`GET /models`),
  then `contextWindow` (`1bb01c8`).
- **Automatic tool trimming is off by default** (`7e05570`): done on its own it
  took output the model still needed. The request-view trim described under
  "What exists today" runs on `/trim`, or always with
  `"trimToolOutput": true`.
- **Stage 3, gauge.** Shipped as window fill, not tool share (`ee5d2dc`).
- **Stage 4, `/compact`.** Shipped as planned in its shape: tau's `compaction`
  entry with `first_kept_entry_id`, a direct provider call with no tools,
  written only once accepted, and printed into the transcript (`b7ab8dc` and
  the October 5 fixes). The summary also lists the files changed and read
  (`2e13457`). Two departures:
  - *Validation warns rather than retries.* `validateSummary` checks length,
    headings and the names the session kept returning to (`cafb102`,
    `52181a3`); a summary that misses them is kept and its warnings shown.
    The only retry is a larger output budget when the summary hits the
    output limit, and one still cut short is refused (`2173641`, `004d412`).
    The ledger fallback went with the ledger (`3128ec4`).
  - *The full-replay escape hatch* is `session.ReplayAll`, but no command
    exposes it yet.
- **Stage 5, progress.** Named phases (`summarizing`, `validating`,
  `writing`) with a running byte count while summarizing, not a percentage:
  a summary has no length it must reach (`1518a02`).
- **Stage 6.** Superseded, as noted below.
- **Stage 7, overflow recovery.** A request the provider rejects for size
  compacts and retries once (`38510d4`).
- **Automatic compaction**, listed below under "Explicitly not doing", shipped
  once stage 2 supplied the window. It runs after a turn that leaves the
  conversation past the window less a reserve (an eighth of the window, at
  least 16 000 tokens, capped at half), keeping that room for the next turn
  (`38510d4`, `e44923b`, `28b7f57`). The reserve is
  `"autoCompactReserveTokens"`, `/autocompact` for one session, and
  `set_auto_compact_reserve` over RPC (`ab5d52a`, `274a095`, `3ec1789`).
  A prompt sent during a manual compaction is held and sent after it
  (`288c314`, `eb799e5`).

The rest of this document is the plan as it was written.

---

Where the request view, the transcript, and the session file stood, and what
still had to be built. Written after microcompaction shipped (`809320e`),
observability landed (`2d36eaf`), and context measurement landed (`7401383`).

## What existed then

Two independent mechanisms, both deliberate:

1. **Request-view tool trim** (`coding/context.go`). Before every provider
   request, tool results older than the newest are replaced with
   `[trimmed <tool> tool output: N bytes; <outcome>]` markers, where the
   outcome is the exit code, first changed line or first error line (the
   call's own arguments are already beside it). Trims are sticky and,
   once the ceiling is exceeded, go down to half of it, so the request prefix
   (and the provider's prompt cache) changes only when more is trimmed. This
   replaced a separate ledger of the newest tool calls, which mostly described
   output that was still visible and moved on every request. Copy-on-write:
   the transcript and the session file are untouched, so the history on disk
   stays complete and tau-compatible.
2. **Context measurement** (`coding/context_stats.go`). Each finished assistant
   message pairs the provider's reported input tokens with the tool bytes that
   request carried; the median of the deltas between consecutive requests is
   the measured tokens-per-byte for tool output on that model. `/ctx` reports
   it, `ctx_sample` records go to the diagnostics log.

## What is still true of the gaps

- **The ceiling is a fixed byte count** (64 kB), which assumes a conversion
  rate. Measurement now supplies the real one; the ceiling should use it and
  scale with the model's window.
- **The transcript and session file grow without bound.** Disk is not the
  problem — RAM is, worst on resume, where `Replay` rebuilds everything
  including base64 images. Only a *persisted* summary bounds this.
- **Compaction is user-triggered.** Auto-trigger needs both a window to
  measure against and a trigger policy, so it comes after those.

## Stage 1 — free up `/compact`

`/compact [bytes]` currently means the mechanical tool trim, which is not what
the word means everywhere else in the agent world.

- `/trim [bytes]` — the mechanical tool-output trim (today's `/compact`)
- `/compact [instructions…]` — the agent summary (stage 4)
- `/ctx` — measured context, unchanged

Pure rename plus help text. The byte-argument form moves to `/trim`.

## Stage 2 — derive the ceiling from the measurement

Add `ContextWindow int` (tokens) to `ProviderConfig`, defaulting to 128 000
when unset, matching tau's conservative default. Then:

```
otherTokens = last reported input tokens − tool tokens in that request
budget      = clamp(contextWindow − reserve − otherTokens, floor, ceiling)
budgetBytes = budget / measuredTokensPerByte
```

`reserve` covers the next response; tau uses 16 000 and so will we, as a named
constant. Before anything is measured, keep the 64 kB default rather than
guessing from characters.

Two properties to preserve:

- **Observation first, config as a bound.** A wrong `ContextWindow` should make
  the ceiling smaller or larger, never catastrophic.
- **One writer.** The session recomputes the ceiling after each request, when
  the measurement updates, and pushes it into the preparer. The forced-override
  for `/trim` still wins, and still applies to a single request.

## Stage 3 — context gauge

In the status bar, beside `ctx`: `ctx 12.3k ▓▓▓░░░░ 18%`, built from
`bubbles/v2/progress` with `WithoutPercentage` (the numeric part is already
shown) and a fixed width. It drops as one part when the bar is narrow, which
the existing part-dropping logic handles for free.

Worth noting: an alternative needs no config and is available today — show
*tool share* ("60% of your context is tool output") instead of window fill.
Less satisfying, honest immediately.

The gauge is the first line of defence against needing stage 4: being able to
see the window filling is the reason to reach for `/compact` deliberately.

## Stage 4 — agent-based `/compact`

**What the summary replaces.** Not tool output: the ledger already owns tool
facts, exactly and for free. The summary replaces the *conversation prefix* —
user turns, assistant text, thinking. One representation per span. After a
summary compaction the ledger's records are truncated to the retained tail, or
you carry two accounts of the same history.

**Persistence.** Write a real `compaction` entry in tau's shape: `summary`,
`first_kept_entry_id`, `tokens_before`, `usage`, `provider`, `model`. The read
path already exists (`TypeCompaction`, `session.Replay`,
`CompactionSummaryMessage`), and this is the only thing that bounds memory on
resume. Two consequences:

- `first_kept_entry_id` requires `Session` to map a message index to an entry
  id, which it can do since it writes one entry per message. If the kept tail
  has not been persisted yet, omit the field: `Replay` keeps everything after
  the entry, which is the tail for an append-only file.
- A **full-replay escape hatch** is required, not optional. `Replay` takes the
  last compaction entry; add a mode that ignores compaction entries entirely,
  so a transcript the summary lost stays recoverable from disk. Ten lines, and
  the difference between compaction and data loss.

**The call.** `coding/compact.go`, `Provider.Stream` directly, `tools: []`,
not through the harness — the summarizer's own conversation must not land in
the transcript or the session. Capture its usage onto the entry, and produce
an `agent.CompactionSummaryMessage` for the model-facing side as tau does.

**Prompt.** Tau's structured template (Goal, Constraints & Preferences,
Progress split into Done / In Progress / Blocked, Key Decisions, Next Steps,
Critical Context), plus the user's instructions when given, plus any previous
summary folded in for a repeat compaction. State explicitly that tool facts
come from the ledger, and that exact paths, function names and error messages
must be preserved — those are what weaker models flatten.

**Validation gate**, before anything is mutated:

- summary non-empty and above a floor length
- section headers present
- identifiers and paths from the dropped span survive a spot check

Fail → retry once with a stricter instruction → fall back to the deterministic
ledger. Never leave the session worse off than before.

**Atomicity.** Write the entry only after the summary is accepted, so an
interrupt or crash leaves the session untouched. `esc` cancels. Then **print
the summary into the transcript**: seeing what the model now believes is the
whole debuggability win, and it is the difference between "it forgot
something" and "I can see it forgot the auth constraint".

## Stage 5 — summarization progress

In the live area, where `working…` already lives. Named phases, because only
one is determinate:

```
compact · summarizing ▓▓▓▓▓░░░░░  54%
compact · validating
compact · writing
```

`bubbles/v2/progress` is available; its `ViewAs(percent)` can be driven from
outside, which matters because the work happens on the harness goroutine and
the UI only reads state. Streaming is determinate (output tokens against a
target: the previous summary's length, else ~2k). The other phases use the
existing spinner with the phase named. A percentage that is not real is worse
than a spinner.

## Stage 6 — ledger consistency after a summary

Superseded: the ledger was removed, and each trim marker now carries its own
call's outcome, so there is no separate account of tool history to reconcile.

## Sequencing

| stage | what | blocked on | size |
|---|---|---|---|
| 1 | `/trim` rename | — | tiny |
| 2 | `ContextWindow` + derived ceiling | — | ~40 lines |
| 3 | context gauge | 2 | ~30 lines |
| 4 | summarizer + validation + entry + ids | — | ~200 lines |
| 5 | phase progress | 4 | ~60 lines |
| 6 | ledger truncation | 4 | small |
| 7 | overflow recovery (`isContextLimit` already exists) | 2 | ~40 lines |

Stages 1–3 are small and unblock the gauge. Stage 7 is last because it is a
safety net for a wrong `ContextWindow`, and stages 2–3 make that less likely;
`isContextLimit` in `coding/context_stats.go` is already the classifier.

## Explicitly not doing

- **Rewriting the session file** to drop old entries. Breaks append-only,
  breaks tau compatibility, destroys what makes resume debuggable. Disk is
  cheap; keep the history.
- **Auto-trigger** until there is a window and a policy. Guessing a threshold
  before stage 2 produced the numbers to justify it is how sessions end up
  mysteriously forgetting things. *(Since done, once stage 2 supplied the
  window: see "How it turned out" above.)*
- **A second representation of tool facts.** The ledger is exact and free; a
  model rewriting it would only add error.