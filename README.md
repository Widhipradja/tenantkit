# tenantkit

Tenant isolation for GORM services, switchable per service with `TENANT_ENFORCEMENT=off|log|on`
(default `off`: nothing is registered, behaviour is unchanged).

```go
// once, after gorm.Open
if err := tenantkit.Register(db, tenantkit.ModeFromEnv()); err != nil { ... }

// per query, from the tenant resolved in your auth middleware
db.Scopes(tenantkit.Scope(tenantID)).Find(&rows)

// or per request, for code that passes a context to GORM
tkgin.Set(c, tenantID)                       // in the auth middleware
db.WithContext(c.Request.Context()).Find(&rows)

// deliberate cross-tenant work (migrations, cron, platform admin)
tenantkit.Unscoped(db).Find(&rows)

// child rows of a parent you already fetched through a tenant scope
tenantkit.ViaParent(db).Where("debt_id = ?", debt.ID).Find(&payments)
```

Child tables that are tenant-owned only through a parent row (join tables, line items) get their
own `tenant_id`, filled from the parent, with one call at startup after AutoMigrate:

```go
tenantkit.BackfillFromParent(db, []tenantkit.ChildTable{
    {Table: "sys_user_roles", Parent: "sys_users", On: "p.id = c.user_id", Model: &domain.UserRole{}},
})
```

Rollout per service: `off` -> `log` (read the `[tenantkit]` lines: each is a call site missing a
scope) -> fix those -> `on`. `tenantkit.TablesMissingTenantColumn(db)` lists tables still needing
a `tenant_id` column.

`Scan`, `Row` and `Rows` on a model (`db.Model(&T{}).Scopes(...).Scan(&x)`) are scoped like `Find`.
Behaviour change in `on`: without a scope they are now rejected too. `Scan`/`Rows` return
`ErrTenantRequired`. `Row()` cannot carry an error (gorm would hand back a nil `*sql.Row` and the
caller's `Scan` would panic), so it fails closed instead: a `1 = 0` condition is added, the caller
gets `sql.ErrNoRows`, and the violation is logged. (An aggregate such as `count(*)` still returns one
row, with 0.) In `log` nothing changes and only the violation is logged. Without `Model`
(`Table(...)`, `Raw(...)`) nothing is injected.

Raw SQL (`Raw(...).Scan`, `Exec`) and the joined side of `Joins()` are not scoped. Raw SQL is never
rewritten and never fails; it is logged once per call site as `raw SQL is not tenant-scoped` (kind
and call site only, never the SQL or its values). Mark intentional cases with `Unscoped`/`ViaParent`
to silence it. Limit: `Raw(...).Find/First` go through the query callback, so they are neither
rewritten nor recorded as raw.

Tests need a MySQL: `TEST_DB_HOST=127.0.0.1 TEST_DB_PORT=<port> TEST_DB_USER=<non-root user> TEST_DB_PASS=<password> TEST_DB_NAME=tk go test ./...`. The database must be `tk` or `tk_test` and the user must not be root (the tests drop and recreate tables); the three variables are set together. With only `TEST_DB_HOST`/`TEST_DB_PORT` set, the old local default is kept for compatibility.
