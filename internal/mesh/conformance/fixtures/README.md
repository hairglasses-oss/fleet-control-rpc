# Inbox-protocol conformance fixtures

One directory per Claude Code version. Only key names and JSON value types are compared, never values; every
value that could identify a host, session, process, path or credential is a fixed placeholder.

| Version | File | Source |
| --- | --- | --- |
| 2.1.317 | `native-frame.jsonl` | The auth line and the user frame a native `SendMessage` wrote, read with strace on 2026-11-07. Token, pid, msg_id and body replaced. |
| 2.1.317 | `status-frame.jsonl` | The `peer_message_status` frame a hold receiver sent. Ids and pid replaced; the reason text is the measured text. |
| 2.1.317 | `registry-row.json` | The field list of a live `~/.claude/sessions/<pid>.json` row. The raw row was not preserved, so this file is built from the listed fields; the types of `pidDomain` and `peerFeatures` come from the 2.1.322 rows. |
| 2.1.322 | `registry-row.json` | key/type union of the 40 newest live registry rows on one host, 2026-11-10 12:55 PM PST (read with `jq` as `key:type`, no values). Frames were not re-measured on this version. |

Adding a version: measure the changed case on a probe session (never a working session), add
`fixtures/<version>/` with `VERSION` and the changed files, and regenerate `SHA256SUMS`
(`sha256sum` of every other file, sorted by name). Keep the old directories: every test iterates all of them.
