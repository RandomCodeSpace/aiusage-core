# OpenClaw 2026.12.21 live agent database evidence

Captured on Linux amd64 on 2026-12-26 with `openclaw` 2026.12.21 (65b513a) from npm and Node 26.15.1. The package integrity is `sha512-+Yx0FFD8/CSCXBvWAU6N4GCFBD1w7L0tQYNkcWv0u7vsW2CzVFXrcsRVI7HdeLxSYA4rhm/M/apg41J0r+bCjQ==`. The home, state and working directories were temporary. No channel and no daemon were used.

## Capture

The provider `ollama` pointed at a local proxy in front of Ollama that records only usage counters. The model was `deepseek-v4.1-flash:cloud`.

1. `openclaw agent --local` ran turns in one session. The first two turns read a small file.
2. A temporary gateway on a loopback port ran two operations that the local mode does not have: a fork of the session and a compaction.
3. One more local turn asked for a long answer. OpenClaw stored that row as zstd.
4. For the cold archive, the times in a copy of the database were moved back by 40 days, and the archive age was set to 2 days. The gateway then wrote the archive itself.

Each state was saved with the SQLite backup API, WAL included.

## Counters

Ollama reported 24286 tokens for 7 requests. The adapter counts the same 24286 tokens in 7 rows: the prompt count of Ollama equals input plus cache read, and the output is equal. The fork copies four rows with the same entry ids, so it adds nothing.

The adapter before this change found no source for this version and counted 0 tokens.

## Writer contract

- OpenClaw 2026.8.1 and later writes no JSONL transcripts. They are in `agents/<id>/agent/openclaw-agent.sqlite`, table `transcript_events`.
- 2026.9.5 adds cold archives and 2026.9.6 adds the column `event_zstd`.
- 2026.9.5 to 2026.11.9 delete the rows of an archived session. 2026.11.10 and later keep them without content. The archive table stores the size, hash, number of entries and last entry, and the writer checks them. No archive is larger than 64 MiB after decompression.
- A fork copies the visible branch with its entry ids. After a rewrite this is the copy, not the original. A fork stays in the database of its agent.
- A compaction entry has no usage. 2026.11.10 and later writes it in a `custom` entry, `openclaw.compaction-attempt`.
- 2026.11.5 and later marks an entry that a rewrite copied with `supersedesEntryId`. 2026.10.10 writes no mark.

These version limits come from the published packages. The capture shows no rewrite copy, no divided archive, no archive without rows, no `usageReport` with the state `unavailable`, and no nested tool message. Their tests use constructed rows.

## Sanitization

The table statements, ids, order, times, models and counters are original. All text, tool arguments and tool results are `redacted-content`, and paths are placeholders. The sizes in `event_utf8_bytes` are those of the changed rows. The zstd row and the archive were compressed again after this step. The long answer is filled with repeated placeholders. Search records and other tables are not included. The archive has a new hash, thus a new name.

| Fixture | Content | SHA-256 |
| --- | --- | --- |
| schema.sql | four tables, schema 48 | `484f872da32c86d73568929c4c1b6bc9c027bcbf511389d249c4eba39fa85c41` |
| before.sql | session after the first turn | `1a95b84eaff3aef4ccdedcae7a05f0181636afb95a90f0346e88e5e45e6dc386` |
| growth.sql | later turns and the compaction | `4e0c127e7f0f83e955faaf65a77a596264aba7b3e740d99d107d319b1a2638da` |
| fork.sql | the fork | `bf1431aea5df6ee620ccdb13304a65886ff9d420dc12d7fcfe7980b48d8b06a5` |
| compressed.sql | the turn with the zstd row | `861da5333440f182791101ef2d9f966c894d16224982432de48c865e59f8c5d7` |
| cold.sql | the same session after the archive step | `8fc3bc366753588c0df980cd8f4284202da636e5abbe93bdf474d0c5665b2de5` |

The raw databases have the SHA-256 values `c7ffe2992e7293c81c86a2c9a3154773b6c68a6e283c5600268621285d1551d8` (first turn), `a08676cfe14c76e7e2bf824e3ec133a5e0965285cb955a76420d4352a78449bb` (all turns and the fork) and `ff87775b67bd72787915f19b0ceb82200b74197f6001c8ae84b1301776c75f31` (after the archive step).

Reasoning, cache write and cost were zero or absent in the live capture.

## Reasoning proof with stub counters

Live reasoning was zero or absent, because Ollama reports no reasoning count. OpenClaw 2026.12.21 was therefore run one more time, isolated in the same way, against a local stub with the `openai-completions` API. **The counters in `writer-2026.12.21-reasoning.sql` are stub values, not provider usage.** The program and the file format are real.

| Stub field | Value | Stored field | Value |
| --- | ---: | --- | ---: |
| prompt_tokens | 1000 | input | 300 |
| prompt_tokens_details.cached_tokens | 600 | cacheRead | 600 |
| prompt_tokens_details.cache_write_tokens | 100 | cacheWrite | 100 |
| completion_tokens | 500 | output | 500 |
| completion_tokens_details.reasoning_tokens | 120 | reasoningTokens | 120 |
| total_tokens | 1500 | totalTokens | 1500 |

Reasoning is inside output: the stored total is 1500, not 1620. `TestWriter20261221ReasoningIsInsideOutput` checks these values. The fixture needs `schema.sql`.

SHA-256 of the raw database: `162a9cb41c0c5088834a9007dd3a4eb179bf9a21060193994c1d246d251c4865`. SHA-256 of the fixture: `c67b43a609b5ac79dd9191b0cb641ada792ad391899366ca82f4389b07da0af6`.
