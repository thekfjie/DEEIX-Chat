## Summary

Fix default-branch context truncation after a canceled assistant response is followed by another user message. This is a separate case from the successful-assistant-retry recovery in #498.

- Keep the active ancestor chain intact until the new message's path is resolved.
- Exclude canceled, failed, and pending *historical* messages only after building the path; retain the current still-pending user message.
- Preserve the existing successful-retry recovery and blocked-message filter. Canceled partial output is not sent to the model, and adjacent user turns are merged before the upstream request.

## Reproduction

1. Start with a conversation containing successful turns.
2. Send a user message, then stop its assistant response so it is persisted as `canceled` (possibly with partial content).
3. Continue the same conversation with another user message on the default branch.

The active path is now:

```text
successful history
  -> user (success)
    -> assistant (canceled)
      -> user (new follow-up, pending)
```

### Actual behavior

The new request's model context contains only the new user message. All history before the canceled response disappears, even though it belongs to the same active branch.

### Expected behavior

Earlier valid history and the new user message remain available for the prompt and its dependent context processing; the canceled assistant's partial output remains excluded.

## Root cause and approach

`normalizeDefaultBranchContext` treats `canceled` as a hard boundary and removes it *before* `buildMessagePath` walks parent IDs. The follow-up user row still points to that canceled assistant, so the lookup stops at the missing parent. A failed middle message can break the path in the same way.

The fix separates parent-chain traversal from prompt eligibility: load the full active ancestor path, recover valid assistant-retry user states, apply blocked-message filtering, then exclude unusable historical messages for default-branch model context. This is read-only normalization of existing conversations; stored parent links and message statuses are unchanged.

## Change type

- [x] Bug fix
- [ ] Feature
- [ ] Documentation
- [ ] Refactor
- [ ] Configuration / deployment
- [ ] Security hardening
- [ ] Other

## Affected areas

- [ ] Frontend / UI
- [x] Backend / API
- [ ] Authentication / authorization
- [x] Conversations / streaming
- [x] Files / RAG / extraction
- [ ] Model routing / providers
- [ ] MCP / tools
- [ ] Billing / payments
- [ ] Admin console
- [ ] Deployment / Docker / configuration
- [ ] Documentation

## Verification

- [x] The new regression test fails on unmodified upstream with only the follow-up user message, and passes with this fix. It also verifies outbound roles, adjacent-user merging, and exclusion of canceled partial output.
- [x] Existing successful-retry, failed-tail, and same-role-merge tests pass.
- [x] `cd backend && CGO_CFLAGS=-I/tmp go test ./internal/application/conversation -count=1`.
- [x] `cd backend && CGO_CFLAGS=-I/tmp go test -race ./internal/application/conversation -count=1`.
- [x] `cd backend && CGO_CFLAGS=-I/tmp go test ./... -count=1` (local SQLite header directory).
- [x] `cd backend && CGO_CFLAGS=-I/tmp go vet ./...`.
- [x] `git diff --check origin/dev...HEAD`.

## Screenshots, API examples, or logs

No UI change or user data included. The reproduction above is synthetic.

## Configuration, migration, and compatibility notes

- No database migration or data rewrite. Stored messages and parent links remain unchanged.
- No configuration, API contract, billing, routing, or deployment change.
- Existing affected conversations recover on their next default-branch send because filtering happens when the context is assembled.

## Documentation

- [x] Documentation is not needed for this internal bug fix.
- [ ] Documentation was updated.
- [ ] Documentation still needs to be updated.

## Security and privacy

- [x] No secrets, tokens, credentials, local config, or personal data are included.
- [x] User data access remains scoped by authenticated user context unless an admin-only path explicitly requires broader access.
- [x] Branch resolution and blocked-message filtering are preserved; canceled and failed assistant output is not sent to the model.

## Checklist

- [x] I searched existing issues and pull requests; the related successful-retry fix does not address canceled generations.
- [x] Changes are focused and do not include unrelated refactors.
- [x] Tests or static verification were run where practical.
- [x] User-facing behavior, deployment steps, API contracts, or configuration changes are documented.
- [x] Generated artifacts are included only when this project explicitly requires them.
- [x] Caches, build output, `.pyc` files, `.env` files, and local storage data are not committed.
