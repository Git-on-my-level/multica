# Conditional metadata deletion

When a task retires a value after archiving it, use the exact archived JSON
value as the delete condition:

```bash
multica issue metadata delete <issue-id> --key <key> --expect-value '"waiting_review"'
multica issue metadata delete <issue-id> --key <key> --expect-value 3
```

`--expect-value` takes a raw JSON string, number, or boolean. The server uses
JSONB equality and removes the key only when its current value still matches.
A mismatch leaves the issue unchanged and returns the current value, metadata,
current state, and issue revision in the same response. The CLI prints a
greppable `metadata conflict` message with the stored value and exits with code
6. A missing key remains a successful no-op. The command fails closed when the
server does not support conditional delete; it sends a dedicated POST action to
`POST /api/issues/{id}/metadata/{key}/conditional-delete`. The response must
be HTTP 200 with `conditional_delete: true`; the CLI does not follow redirects
or fall back to an unconditional DELETE.

Omitting `--expect-value` keeps the existing unconditional delete behavior. For
archive-before-delete work, do not omit it: first persist and read back the
complete archived value, then pass that exact value to this command.
