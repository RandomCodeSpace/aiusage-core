# Hermes v1.1.1 live session evidence

Captured on Linux amd64 on 2026-12-26 from the official [v1.1.1 release](https://github.com/NousResearch/hermes-agent/releases/tag/v1.1.1) of `NousResearch/hermes-agent`, commit `4f19896848cf7d09d934ec99c12f1c2e6c7de6ec` (tag object `434000ac3d9fd14eb6ee118aba841528da4fc382`). PyPI holds `hermes-agent` 0.19.0 as its newest file, so the capture used the GitHub commit archive (SHA-256 `018c7c0aee59ede8bed8221986fb76b87ed570129ae4f72966211402e6f279ef`).

The archive was installed with `uv sync --frozen --no-dev --no-default-groups --no-python-downloads` and Python 3.14.11 (the lockfile supports only 3.14). The environment, caches and HOME were temporary. A source install has no release stamp: `hermes --version` printed `vunknown (2026.9.24)`.

## Capture

The model route was `provider: custom` through a local proxy to Ollama that records only usage counters. The model was `glm-5.3-flash:cloud`. Only the file toolset was enabled. Each process had a 120-second limit.

1. `hermes chat --oneshot --quiet --ignore-rules --toolsets file --max-turns 3` read a planted one-line file with `read_file`.
2. `hermes chat --cli --resume <id>` continued that session on a terminal with one short prompt.
3. `hermes profile create work --no-skills`, then one short prompt with `hermes -p work chat --cli` on a terminal. An interactive session makes a title, so this one has an auxiliary call. A one-shot session makes none.

Each database was frozen with SQLite's backup API (WAL included): the default home after step 1 and after step 2, and the `work` profile after step 3.

## Counters

The server counters, per request (prompt, cached, completion):

| Request | Prompt | Cached | Output |
| --- | ---: | ---: | ---: |
| Default, turn 1a | 3295 | 0 | 66 |
| Default, turn 1b | 3415 | 3072 | 20 |
| Default, turn 2 | 3444 | 3200 | 29 |
| Profile, main | 3752 | 0 | 23 |
| Profile, title generation | 242 | 0 | 13 |

The adapter values agree with these sums:

| Cell | Input | Output | Cache read | Total |
| --- | ---: | ---: | ---: | ---: |
| Default before | 3638 | 86 | 3072 | 6796 |
| Default after | 3882 | 115 | 6272 | 10269 |
| Profile main | 3752 | 23 | 0 | 3775 |
| Profile title generation | 242 | 13 | 0 | 255 |

The stored total is 14299. The adapter before this change read only the default home: 10269. It missed the profile database and the title call (4030 tokens).

## Writer contract

State schema version 35. Source links are at the pinned commit.

- [persistence/sqlite/conversation/_store/usage.py](https://github.com/NousResearch/hermes-agent/blob/4f19896848cf7d09d934ec99c12f1c2e6c7de6ec/persistence/sqlite/conversation/_store/usage.py): each main-loop call adds to the `sessions` counters and to a `session_model_usage` row with an empty `task`. An auxiliary call adds only to a `session_model_usage` row with its task name. The `voice_chat` route is a main-loop call: it is in both.
- [agent/aux_accounting.py](https://github.com/NousResearch/hermes-agent/blob/4f19896848cf7d09d934ec99c12f1c2e6c7de6ec/agent/aux_accounting.py) records auxiliary calls. MoA advisor calls are excluded, because the main loop counts them.
- [agent/usage_pricing.py](https://github.com/NousResearch/hermes-agent/blob/4f19896848cf7d09d934ec99c12f1c2e6c7de6ec/agent/usage_pricing.py): input excludes cache read and write. Reasoning is a part of output.
- A named profile has its own `<home>/profiles/<name>/state.db` (profiles start in release v2026.3.30, 0.6.0). `--clone-all` copied `state.db` until release v2026.6.19 (0.17.0) left history out. `sessions.profile_name` cannot name the original of a copy: the column is newer than those copies, and Hermes fills an empty value with the name of the database that holds the row. So one source reads a home and its profiles, and merges the copies of a session: the highest value of each counter, never lower after that. The package comment states the limits.

The `task` column and auxiliary recording are in release v2026.7.20 (0.19.0) and not in v2026.7.7.2 (0.18.2).

Known limit: `sessions` holds one model and provider. After a model switch, the adapter attributes the session counters to the stored pair.

This capture has no reasoning tokens, cache writes or vendor cost. The `voice_chat` values in the replay test are constructed.

## Reasoning writer proof

`writer-1.1.1-reasoning.sql` is not live evidence. The same installed Hermes 1.1.1 ran one one-shot prompt in a new temporary HOME against a local stub. The stub streamed `prompt_tokens` 1000, `cached_tokens` 600, `completion_tokens` 500, `reasoning_tokens` 120 and `total_tokens` 1500. The writer stored input 400, output 500, cache read 600 and reasoning 120. So reasoning is inside output, and the total is 1500. The fixture was frozen and sanitized as above. `TestWriter111ReasoningInsideOutput` checks it.

## Writer hashes

SHA-256 of the files in the installed source:

| File | Hash |
| --- | --- |
| hermes_state.py | ef08e894e9604eea3f23ad179e95b9a51aecbae5a0ec2ccf55279fb94a05ac1f |
| persistence/sqlite/_schema_ddl.py | cee0bbde0b8455041518b524d0a92f791aa903cb9803b01ccc895dacc5770a4d |
| persistence/sqlite/conversation/_store/usage.py | 040998b874541f464e9287e3a0f31b588e3e85da60ed8cf7ec22a21a4ef13cbd |
| agent/usage_pricing.py | f0d1be24ef61d40ca85c350457b6b006de51d8d06c3f6f4d47f65aa2b7c9e281 |
| agent/turn_usage.py | d7ee235b530358120930ee5ff9c610d0d64594cd1bcb10944061ff82e5d1e41e |
| agent/aux_accounting.py | d50329eb9b7da043cb4013057f65875810f1862e610e807cdb689fd6b88b3944 |
| hermes_cli/profiles.py | e463b77cee1b73501203c7afcfe82d058415f3b4d1410269ec17bf2df97a6c72 |
| uv.lock | 82157d14896c0cbef8887584ad78fc2972513415ea4abfb7d3c5778e9714e695 |

## Sanitization

The SQL fixtures hold the captured `CREATE TABLE` statements and every row of `sessions` and `session_model_usage`. Text with content, paths, URLs or local identity is `redacted`; `cwd` is `/workspace/project`. No other table is included. Session ids, models, providers, profile names, timestamps, counters and NULL states are original. The adapter columns were compared with the backups and are equal.

SHA-256 (fixture; compact Python JSON of the adapter columns):

- before: `47d60248cffd3b611d33d126f042b964b532ff974ef8ade9f7ece84455e84bcd`; `b0accfa6f634f1152bb081cee1c34c6a9af1a2c1c431accf8236f474ad4945fe`
- after: `09c23735c3d6bc2cb0297e787a08078777629e221a5cc21dec5ce632a7cbd3aa`; `c90ad491c554f7300ebdfbe9a7a9984c292ab3a8e451cf90ede35597f8877661`
- profile: `6c3b04ef93d757251171bdf5a7c3a668e55d3dbc3e06147ffbbe5f8a6ba4673a`; `7241a5a8e308c2f7f73ab24c91f4071f667fe86afc3c6fe3874d7d5cad0febfe`
