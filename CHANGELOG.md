# Changelog

## Unreleased (v0.3.0)

- `Scan`, `Row` and `Rows` on a model are now tenant-scoped (new `tenantkit:row` callback). In `on`,
  a `Scan`/`Rows` without a scope returns `ErrTenantRequired`; a `Row()` without a scope fails closed
  (`sql.ErrNoRows`, no nil `*sql.Row`). `log` only records. Behaviour change for `on`.
- `Raw(...).Scan` and `Exec` are recorded once per call site (new `tenantkit:raw` callback); the SQL
  is never changed, never fails, and neither SQL nor values are logged.
- `TablesMissingTenantColumn` and `BackfillFromParent` are marked `Unscoped`, so they add no raw
  records.
- `Raw(...).Find/First` still go through the query callback and are not recorded.
- No public API removed or changed.
