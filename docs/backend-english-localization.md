# Reviewed English backend localization

This optional English-source variant translates selected first-party backend
strings, including MCP tool descriptions and parameter schemas, built-in
assistant and workspace instructions, approval and delegation guidance, node
gate/rework prompts, read-only Knowledge Base connector rules, preview
building, and evaluation and notification prompts.

It is based on upstream commit `ba54c5f644f83ef7908f31aa4f1dffefd0542a5d`
and the separate source-localization audit contribution. It preserves tool
identifiers, route fields, structured parameters, permission checks, and
the upstream connector model. User-visible response instructions use the
current user's language with English as the fallback. The exact internal
handoff acknowledgement and compatibility checks are intentionally retained.

This is not a complete localization of every backend string, persisted asset,
or third-party tool. The current reviewed catalog has 543 scoped entries
covering 552 literal occurrences across 39 Go files. Source-only inventories
include protocol values and non-user-facing strings: candidate totals are
not counts of UI defects.

## Reapply on an upstream update

Use a separate, pristine upstream checkout, preserving these audit/replay
tools and the reviewed catalog:

```sh
python3 scripts/audit-backend-localization.py --output .local/backend-before.json
python3 scripts/apply-backend-english.py --inventory .local/backend-before.json --report .local/backend-plan.json --strict
python3 scripts/apply-backend-english.py --inventory .local/backend-before.json --report .local/backend-plan.json --strict --apply
python3 scripts/test_backend_localization.py
go test ./scripts/i18n-backend-audit
```

The catalog matches exact source text in a file and AST scope, not stale
line numbers. Strict mode stops on unmatched or ambiguous entries. The
applier checks the source-file hash, format directives, template placeholders
and JSON schema shape before applying source edits. Review updated prompt
contracts manually; do not blindly translate permissions, identifiers or
scripts. On this update, 27 old catalog entries needed scope or semantic
reconciliation; two retired split knowledge-rule fragments were consolidated.

The source variant also contains a few necessary compatibility edits beyond
string substitutions: accept old and new script-omission markers, preserve
error classification, and keep the composed artifact path well formed.
Port these changes and language-aware assertions when updating the source
variant. Do not remove behavioral assertions. The native browser regression
fixture explicitly selects the native sandbox it is simulating.

## Validation

- The frontend localization audit tests and Go AST scanner tests pass.
- Strict replay matches all 543 catalog entries (552 occurrences).
- The selected affected-package regression suite passes in HTTP API, engine,
  knowledge, runtime, domain, runeval, evolution, notification and repo.
- The upstream native chat production build succeeds.

A later upstream revision must be independently revalidated; this catalog is
not an assertion that any future upstream changes are already translated.
