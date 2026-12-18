package tenantkit_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/Widhipradja/tenantkit"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type Invoice struct {
	ID       uint `gorm:"primaryKey"`
	TenantID string
	Name     string
	Lines    []Line `gorm:"foreignKey:InvoiceID"`
}
type Line struct {
	ID        uint `gorm:"primaryKey"`
	TenantID  string
	InvoiceID uint
	Label     string
}
type Global struct { // no tenant_id: shared table, must be untouched
	ID   uint `gorm:"primaryKey"`
	Name string
}

const (
	A   = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	B   = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	Def = tenantkit.DefaultTenantID
)

func open(t *testing.T, mode tenantkit.Mode) *gorm.DB {
	t.Helper()
	host := os.Getenv("TEST_DB_HOST")
	if host == "" {
		t.Skip("TEST_DB_HOST not set")
	}
	user, pass, name := os.Getenv("TEST_DB_USER"), os.Getenv("TEST_DB_PASS"), os.Getenv("TEST_DB_NAME")
	if user == "" && pass == "" && name == "" {
		// Backward compatibility only: the old fixed login, allowed when none of the three is set.
		// The Kualifikasi environment sets all three and uses a non-root user.
		user, pass, name = "root", "pw", "tk"
	} else {
		if user == "" || pass == "" || name == "" {
			t.Fatal("TEST_DB_USER, TEST_DB_PASS and TEST_DB_NAME must be set together")
		}
		if strings.EqualFold(user, "root") {
			t.Fatal("TEST_DB_USER must not be root: the tests drop and recreate tables")
		}
		if name != "tk" && name != "tk_test" {
			t.Fatal("TEST_DB_NAME must be tk or tk_test: the tests drop and recreate tables")
		}
		// the values are put into a DSN string, so characters that would change its structure are refused
		if strings.ContainsAny(user, ":@/?") || strings.ContainsAny(pass, "/?") {
			t.Fatal("TEST_DB_USER/TEST_DB_PASS contain a character this test helper cannot place in a DSN")
		}
	}
	dsn := user + ":" + pass + "@tcp(" + host + ":" + os.Getenv("TEST_DB_PORT") + ")/" + name + "?charset=utf8mb4&parseTime=True"
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		// never print the DSN; scrub the password in case the driver echoes it
		msg := err.Error()
		if pass != "" {
			msg = strings.ReplaceAll(msg, pass, "***")
		}
		t.Fatalf("cannot connect to the test database (TEST_DB_HOST/PORT/USER/NAME): %s", msg)
	}
	if err := db.Migrator().DropTable(&Line{}, &Invoice{}, &Global{}); err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&Invoice{}, &Line{}, &Global{}); err != nil {
		t.Fatal(err)
	}
	// seed BEFORE registering, so seeding is not subject to enforcement
	seed := []Invoice{{TenantID: A, Name: "a1"}, {TenantID: A, Name: "a2"}, {TenantID: B, Name: "b1"}, {TenantID: Def, Name: "d1"}, {TenantID: "", Name: "legacy-empty"}}
	for i := range seed {
		if err := db.Create(&seed[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	db.Exec("INSERT INTO invoices (name, tenant_id) VALUES ('legacy-null', NULL)")
	db.Create(&Line{TenantID: A, InvoiceID: 1, Label: "a-line"})
	db.Create(&Line{TenantID: B, InvoiceID: 1, Label: "b-line-on-a-invoice"})
	db.Create(&Global{Name: "g"})
	if err := tenantkit.Register(db, mode); err != nil {
		t.Fatal(err)
	}
	return db
}

func names(rows []Invoice) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.Name)
	}
	return out
}

func TestModeOn(t *testing.T) {
	db := open(t, tenantkit.ModeOn)

	t.Run("scoped query only sees its tenant", func(t *testing.T) {
		var rows []Invoice
		if err := db.Scopes(tenantkit.Scope(A)).Find(&rows).Error; err != nil || len(rows) != 2 {
			t.Fatalf("rows=%v err=%v", names(rows), err)
		}
		rows = nil
		db.Scopes(tenantkit.Scope(B)).Find(&rows)
		if len(rows) != 1 || rows[0].Name != "b1" {
			t.Fatalf("B sees %v", names(rows))
		}
	})
	t.Run("default tenant owns unassigned rows, other tenants never see them", func(t *testing.T) {
		var rows []Invoice
		db.Scopes(tenantkit.Scope(Def)).Find(&rows)
		if len(rows) != 3 { // d1, legacy-empty, legacy-null
			t.Fatalf("default sees %v", names(rows))
		}
		rows = nil
		db.Scopes(tenantkit.Scope("")).Find(&rows) // empty normalises to default
		if len(rows) != 3 {
			t.Fatalf("empty scope sees %v", names(rows))
		}
		rows = nil
		db.Scopes(tenantkit.Scope(A)).Find(&rows)
		for _, r := range rows {
			if r.Name == "legacy-empty" || r.Name == "legacy-null" {
				t.Fatalf("tenant A leaked unassigned row %s", r.Name)
			}
		}
	})
	t.Run("unscoped statement is rejected", func(t *testing.T) {
		var rows []Invoice
		if err := db.Find(&rows).Error; !errors.Is(err, tenantkit.ErrTenantRequired) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("hand-written tenant condition counts as scoped", func(t *testing.T) {
		var rows []Invoice
		if err := db.Where("tenant_id = ?", A).Find(&rows).Error; err != nil || len(rows) != 2 {
			t.Fatalf("rows=%v err=%v", names(rows), err)
		}
		if err := db.Where(&Invoice{TenantID: B}).Find(&rows).Error; err != nil {
			t.Fatalf("struct cond: %v", err)
		}
	})
	t.Run("shared table without tenant_id is untouched", func(t *testing.T) {
		var g []Global
		if err := db.Find(&g).Error; err != nil || len(g) != 1 {
			t.Fatalf("g=%v err=%v", g, err)
		}
	})
	t.Run("context tenant is injected", func(t *testing.T) {
		var rows []Invoice
		ctx := tenantkit.WithTenant(context.Background(), B)
		if err := db.WithContext(ctx).Find(&rows).Error; err != nil || len(rows) != 1 {
			t.Fatalf("rows=%v err=%v", names(rows), err)
		}
	})
	t.Run("create stamps tenant, rejects mismatch and missing scope", func(t *testing.T) {
		inv := Invoice{Name: "new"}
		if err := db.Scopes(tenantkit.Scope(A)).Create(&inv).Error; err != nil || inv.TenantID != A {
			t.Fatalf("stamp: %+v err=%v", inv, err)
		}
		if err := db.Scopes(tenantkit.Scope(A)).Create(&Invoice{Name: "x", TenantID: B}).Error; !errors.Is(err, tenantkit.ErrTenantMismatch) {
			t.Fatalf("mismatch err=%v", err)
		}
		if err := db.Create(&Invoice{Name: "x"}).Error; !errors.Is(err, tenantkit.ErrTenantRequired) {
			t.Fatalf("unscoped create err=%v", err)
		}
		batch := []Invoice{{Name: "b1"}, {Name: "b2"}}
		if err := db.Scopes(tenantkit.Scope(B)).Create(&batch).Error; err != nil || batch[0].TenantID != B || batch[1].TenantID != B {
			t.Fatalf("batch: %+v err=%v", batch, err)
		}
	})
	t.Run("update and delete cannot touch another tenant's rows", func(t *testing.T) {
		var b Invoice
		db.Scopes(tenantkit.Scope(B)).First(&b, "name = ?", "b1")
		res := db.Scopes(tenantkit.Scope(A)).Model(&Invoice{}).Where("id = ?", b.ID).Update("name", "hacked")
		if res.Error != nil || res.RowsAffected != 0 {
			t.Fatalf("cross-tenant update: rows=%d err=%v", res.RowsAffected, res.Error)
		}
		res = db.Scopes(tenantkit.Scope(A)).Delete(&Invoice{}, b.ID)
		if res.Error != nil || res.RowsAffected != 0 {
			t.Fatalf("cross-tenant delete: rows=%d err=%v", res.RowsAffected, res.Error)
		}
		res = db.Scopes(tenantkit.Scope(B)).Model(&b).Update("name", "b1-renamed")
		if res.Error != nil || res.RowsAffected != 1 {
			t.Fatalf("own update: rows=%d err=%v", res.RowsAffected, res.Error)
		}
	})
	t.Run("blanket update is still refused by gorm", func(t *testing.T) {
		err := db.Scopes(tenantkit.Scope(A)).Model(&Invoice{}).Update("name", "all").Error
		if !errors.Is(err, gorm.ErrMissingWhereClause) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("preload of a tenant table is scoped", func(t *testing.T) {
		var inv Invoice
		if err := db.Scopes(tenantkit.Scope(A)).Preload("Lines").First(&inv, 1).Error; err != nil {
			t.Fatal(err)
		}
		if len(inv.Lines) != 1 || inv.Lines[0].Label != "a-line" {
			t.Fatalf("lines=%+v", inv.Lines)
		}
	})
	t.Run("Unscoped is the explicit escape hatch", func(t *testing.T) {
		var rows []Invoice
		if err := tenantkit.Unscoped(db).Find(&rows).Error; err != nil || len(rows) < 6 {
			t.Fatalf("rows=%d err=%v", len(rows), err)
		}
	})
}

func TestModeLogChangesNothing(t *testing.T) {
	db := open(t, tenantkit.ModeLog)
	var rows []Invoice
	if err := db.Find(&rows).Error; err != nil || len(rows) != 6 {
		t.Fatalf("unscoped query altered: rows=%d err=%v", len(rows), err)
	}
	rows = nil
	if err := db.Scopes(tenantkit.Scope(A)).Find(&rows).Error; err != nil || len(rows) != 6 {
		t.Fatalf("log mode must not inject: rows=%d err=%v", len(rows), err)
	}
	inv := Invoice{Name: "x"}
	if err := db.Create(&inv).Error; err != nil || inv.TenantID != "" {
		t.Fatalf("log mode must not stamp or reject: %+v err=%v", inv, err)
	}
}

func TestModeOffRegistersNothing(t *testing.T) {
	db := open(t, tenantkit.ModeOff)
	if db.Callback().Query().Get("tenantkit:query") != nil {
		t.Fatal("off mode registered a callback")
	}
	var rows []Invoice
	if err := db.Find(&rows).Error; err != nil || len(rows) != 6 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
}

func TestAuditAndEnv(t *testing.T) {
	db := open(t, tenantkit.ModeOff)
	missing, err := tenantkit.TablesMissingTenantColumn(db)
	if err != nil || len(missing) != 1 || missing[0] != "globals" {
		t.Fatalf("missing=%v err=%v", missing, err)
	}
	for in, want := range map[string]tenantkit.Mode{"": "off", "ON": "on", " log ": "log", "enabled": "off", "tru": "off"} {
		t.Setenv("TENANT_ENFORCEMENT", in)
		if got := tenantkit.ModeFromEnv(); got != want {
			t.Errorf("ModeFromEnv(%q)=%q want %q", in, got, want)
		}
	}
}

func TestViaParentSkipsTheGuard(t *testing.T) {
	db := open(t, tenantkit.ModeOn)
	var lines []Line
	if err := db.Find(&lines).Error; !errors.Is(err, tenantkit.ErrTenantRequired) {
		t.Fatalf("unscoped read should be rejected, err=%v", err)
	}
	if err := tenantkit.ViaParent(db).Where("invoice_id = ?", 1).Find(&lines).Error; err != nil || len(lines) != 2 {
		t.Fatalf("ViaParent read: n=%d err=%v", len(lines), err)
	}
}

// NoteLine is a child table that gets its tenant from its parent invoice.
type NoteLine struct {
	ID        uint   `gorm:"primaryKey"`
	TenantID  string `gorm:"type:varchar(100);index;default:''"`
	InvoiceID uint
}

func TestBackfillFromParent(t *testing.T) {
	db := open(t, tenantkit.ModeOff) // seeds invoices: id 1,2 -> A, 3 -> B, 4 -> default, 5 -> '' (empty)
	if err := db.Migrator().DropTable(&NoteLine{}); err != nil {
		t.Fatal(err)
	}
	// a pre-tenant_id child table: created without the column, then given rows
	db.Exec("CREATE TABLE note_lines (id INT AUTO_INCREMENT PRIMARY KEY, invoice_id INT)")
	db.Exec("INSERT INTO note_lines (invoice_id) VALUES (1), (3), (5)")
	specs := []tenantkit.ChildTable{{Table: "note_lines", Parent: "invoices", On: "p.id = c.invoice_id", Model: &NoteLine{}}}

	for i := 0; i < 2; i++ { // second run must be a no-op
		if err := tenantkit.BackfillFromParent(db, specs); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	if !db.Migrator().HasColumn(&NoteLine{}, "tenant_id") || !db.Migrator().HasIndex(&NoteLine{}, "idx_note_lines_tenant_id") {
		t.Fatal("column or index was not added")
	}
	want := map[uint]string{1: A, 3: B, 5: ""} // invoice 5's parent has no tenant: child left empty
	for inv, tenant := range want {
		var got string
		db.Raw("SELECT COALESCE(tenant_id,'') FROM note_lines WHERE invoice_id = ?", inv).Scan(&got)
		if got != tenant {
			t.Errorf("invoice %d line: tenant_id=%q want %q", inv, got, tenant)
		}
	}
	db.Exec("UPDATE note_lines SET tenant_id = 'KEEP' WHERE invoice_id = 1")
	if err := tenantkit.BackfillFromParent(db, specs); err != nil {
		t.Fatal(err)
	}
	var kept string
	db.Raw("SELECT tenant_id FROM note_lines WHERE invoice_id = 1").Scan(&kept)
	if kept != "KEEP" {
		t.Errorf("backfill overwrote an existing tenant_id: %q", kept)
	}
}

// captureLog collects the standard logger's output for the rest of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

type joinedRow struct {
	Name  string
	Label string
}

func TestRowCallbacksModeOn(t *testing.T) {
	db := open(t, tenantkit.ModeOn)

	t.Run("Scan with Model and Scope sees only its tenant", func(t *testing.T) {
		var rows []Invoice
		if err := db.Model(&Invoice{}).Scopes(tenantkit.Scope(A)).Scan(&rows).Error; err != nil || len(rows) != 2 {
			t.Fatalf("rows=%v err=%v", names(rows), err)
		}
		var ns []string
		if err := db.Model(&Invoice{}).Scopes(tenantkit.Scope(B)).Select("name").Where("name <> ?", "none").Scan(&ns).Error; err != nil || len(ns) != 1 || ns[0] != "b1" {
			t.Fatalf("B names=%v err=%v", ns, err)
		}
	})
	t.Run("injected predicate is qualified and appears once", func(t *testing.T) {
		var rows []Invoice
		stmt := db.ToSQL(func(tx *gorm.DB) *gorm.DB {
			return tx.Model(&Invoice{}).Scopes(tenantkit.Scope(A)).Scan(&rows)
		})
		if n := strings.Count(stmt, "`invoices`.`tenant_id`"); n != 1 {
			t.Fatalf("want one qualified predicate, got %d in %s", n, stmt)
		}
	})
	t.Run("Rows is scoped", func(t *testing.T) {
		rows, err := db.Model(&Invoice{}).Scopes(tenantkit.Scope(A)).Select("name").Rows()
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			n++
		}
		if n != 2 {
			t.Fatalf("A rows=%d", n)
		}
	})
	t.Run("Row is scoped", func(t *testing.T) {
		var n int
		if err := db.Model(&Invoice{}).Scopes(tenantkit.Scope(A)).Select("count(*)").Row().Scan(&n); err != nil || n != 2 {
			t.Fatalf("A count=%d err=%v", n, err)
		}
		if err := db.Model(&Invoice{}).Scopes(tenantkit.Scope(B)).Select("count(*)").Row().Scan(&n); err != nil || n != 1 {
			t.Fatalf("B count=%d err=%v", n, err)
		}
		var name string
		if err := db.Model(&Invoice{}).Scopes(tenantkit.Scope(B)).Select("name").Row().Scan(&name); err != nil || name != "b1" {
			t.Fatalf("B row name=%q err=%v", name, err)
		}
	})
	t.Run("Scan with Joins is scoped and not ambiguous", func(t *testing.T) {
		var res []joinedRow
		err := db.Model(&Invoice{}).Scopes(tenantkit.Scope(A)).
			Joins("JOIN `lines` ON `lines`.invoice_id = invoices.id").
			Select("invoices.name AS name, `lines`.label AS label").
			Where("`lines`.label <> ?", "").Scan(&res).Error
		if err != nil || len(res) != 2 {
			t.Fatalf("A joined=%+v err=%v", res, err)
		}
		res = nil
		err = db.Model(&Invoice{}).Scopes(tenantkit.Scope(B)).
			Joins("LEFT JOIN `lines` ON `lines`.invoice_id = invoices.id").
			Select("invoices.name AS name, COALESCE(`lines`.label, '') AS label").Scan(&res).Error
		if err != nil || len(res) != 1 || res[0].Name != "b1" {
			t.Fatalf("B joined=%+v err=%v", res, err)
		}
	})
	t.Run("hand-written tenant condition counts as scoped", func(t *testing.T) {
		var rows []Invoice
		if err := db.Model(&Invoice{}).Where("tenant_id = ?", A).Scan(&rows).Error; err != nil || len(rows) != 2 {
			t.Fatalf("rows=%v err=%v", names(rows), err)
		}
	})
	t.Run("context tenant is injected", func(t *testing.T) {
		var rows []Invoice
		ctx := tenantkit.WithTenant(context.Background(), B)
		if err := db.WithContext(ctx).Model(&Invoice{}).Scan(&rows).Error; err != nil || len(rows) != 1 {
			t.Fatalf("rows=%v err=%v", names(rows), err)
		}
	})
	t.Run("Unscoped and ViaParent are not filtered", func(t *testing.T) {
		var rows []Invoice
		if err := tenantkit.Unscoped(db).Model(&Invoice{}).Scan(&rows).Error; err != nil || len(rows) != 6 {
			t.Fatalf("unscoped rows=%d err=%v", len(rows), err)
		}
		var lines []Line
		if err := tenantkit.ViaParent(db).Model(&Line{}).Where("invoice_id = ?", 1).Scan(&lines).Error; err != nil || len(lines) != 2 {
			t.Fatalf("via parent lines=%d err=%v", len(lines), err)
		}
	})
	t.Run("no scope on a tenant model is rejected", func(t *testing.T) {
		var rows []Invoice
		if err := db.Model(&Invoice{}).Scan(&rows).Error; !errors.Is(err, tenantkit.ErrTenantRequired) {
			t.Fatalf("Scan err=%v", err)
		}
		if _, err := db.Model(&Invoice{}).Rows(); !errors.Is(err, tenantkit.ErrTenantRequired) {
			t.Fatalf("Rows err=%v", err)
		}
	})
	t.Run("model without tenant_id is untouched", func(t *testing.T) {
		var g []Global
		if err := db.Model(&Global{}).Scan(&g).Error; err != nil || len(g) != 1 {
			t.Fatalf("g=%v err=%v", g, err)
		}
	})
	t.Run("Table without Model is not changed", func(t *testing.T) {
		var ns []string
		if err := db.Table("invoices").Select("name").Scan(&ns).Error; err != nil || len(ns) != 6 {
			t.Fatalf("names=%v err=%v", ns, err)
		}
		ns = nil
		if err := db.Table("invoices").Scopes(tenantkit.Scope(A)).Select("name").Scan(&ns).Error; err != nil || len(ns) != 6 {
			t.Fatalf("scoped Table must not be rewritten: names=%v err=%v", ns, err)
		}
	})
}

func TestRowWithoutScopeFailsClosed(t *testing.T) {
	db := open(t, tenantkit.ModeOn)
	buf := captureLog(t)

	// Row() cannot carry an error (gorm returns a nil *sql.Row for one), so it must not panic.
	var name string
	row := db.Model(&Invoice{}).Select("name").Row()
	if row == nil {
		t.Fatal("Row() returned nil: the caller's Scan would panic")
	}
	if err := row.Scan(&name); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("name=%q err=%v, want sql.ErrNoRows", name, err)
	}
	if !strings.Contains(buf.String(), "[tenantkit] mode=on query on Invoice") {
		t.Fatalf("violation not logged: %q", buf.String())
	}
	// the same finisher with a scope still returns that tenant's row
	if err := db.Model(&Invoice{}).Scopes(tenantkit.Scope(B)).Select("name").Row().Scan(&name); err != nil || name != "b1" {
		t.Fatalf("scoped Row name=%q err=%v", name, err)
	}
	// Rows() and Scan keep returning ErrTenantRequired
	if _, err := db.Model(&Invoice{}).Rows(); !errors.Is(err, tenantkit.ErrTenantRequired) {
		t.Fatalf("Rows err=%v", err)
	}
	var ns []string
	if err := db.Model(&Invoice{}).Select("name").Scan(&ns).Error; !errors.Is(err, tenantkit.ErrTenantRequired) {
		t.Fatalf("Scan err=%v", err)
	}
	// a hand-written tenant condition, Unscoped and a model without tenant_id are not closed
	if err := db.Model(&Invoice{}).Select("name").Where("tenant_id = ?", B).Row().Scan(&name); err != nil || name != "b1" {
		t.Fatalf("manual condition name=%q err=%v", name, err)
	}
	if err := tenantkit.Unscoped(db).Model(&Invoice{}).Select("name").Row().Scan(&name); err != nil {
		t.Fatalf("Unscoped Row err=%v", err)
	}
	var g string
	if err := db.Model(&Global{}).Select("name").Row().Scan(&g); err != nil || g != "g" {
		t.Fatalf("Global Row g=%q err=%v", g, err)
	}
}

func TestRowCallbacksModeLog(t *testing.T) {
	db := open(t, tenantkit.ModeLog)
	buf := captureLog(t)

	var rows []Invoice
	if err := db.Model(&Invoice{}).Scan(&rows).Error; err != nil || len(rows) != 6 {
		t.Fatalf("log mode must not fail or filter: rows=%d err=%v", len(rows), err)
	}
	if !strings.Contains(buf.String(), "[tenantkit] mode=log query on Invoice") {
		t.Fatalf("violation not logged: %q", buf.String())
	}
	rows = nil
	if err := db.Model(&Invoice{}).Scopes(tenantkit.Scope(A)).Scan(&rows).Error; err != nil || len(rows) != 6 {
		t.Fatalf("log mode must not inject: rows=%d err=%v", len(rows), err)
	}
	// Row() in log mode is left alone too: it still finds a row
	var name string
	if err := db.Model(&Invoice{}).Select("name").Row().Scan(&name); err != nil || name == "" {
		t.Fatalf("log mode Row must not fail closed: name=%q err=%v", name, err)
	}
}

func TestRawAndExecAreOnlyRecorded(t *testing.T) {
	db := open(t, tenantkit.ModeOn)
	buf := captureLog(t)
	const marker = "pii-value-123"

	// Raw SQL is returned untouched and never fails, even for a tenant model with no scope.
	var ns []string
	if err := db.Raw("SELECT name FROM invoices").Scan(&ns).Error; err != nil || len(ns) != 6 {
		t.Fatalf("Raw Scan names=%v err=%v", ns, err)
	}
	ns = nil
	if err := db.Model(&Invoice{}).Raw("SELECT name FROM invoices WHERE name <> ?", marker).Scan(&ns).Error; err != nil || len(ns) != 6 {
		t.Fatalf("Model+Raw Scan names=%v err=%v", ns, err)
	}
	// Exec reaches another tenant's row: nothing is injected.
	res := db.Exec("UPDATE invoices SET name = ? WHERE id = ?", marker, 3)
	if res.Error != nil || res.RowsAffected != 1 {
		t.Fatalf("Exec rows=%d err=%v", res.RowsAffected, res.Error)
	}
	var got string
	if err := tenantkit.Unscoped(db).Raw("SELECT name FROM invoices WHERE id = 3").Scan(&got).Error; err != nil || got != marker {
		t.Fatalf("Exec was altered: name=%q err=%v", got, err)
	}

	out := buf.String()
	if !strings.Contains(out, "[tenantkit] mode=on raw SQL is not tenant-scoped: exec") ||
		!strings.Contains(out, "[tenantkit] mode=on raw SQL is not tenant-scoped: raw") {
		t.Fatalf("raw/exec not recorded: %q", out)
	}
	if strings.Contains(out, marker) || strings.Contains(out, "UPDATE") || strings.Contains(out, "SELECT") {
		t.Fatalf("log leaks SQL or values: %q", out)
	}

	t.Run("recorded once per call site", func(t *testing.T) {
		buf.Reset()
		for i := 0; i < 3; i++ {
			db.Exec("UPDATE invoices SET name = name WHERE id = 1")
		}
		if n := strings.Count(buf.String(), "raw SQL is not tenant-scoped: exec"); n != 1 {
			t.Fatalf("logged %d times: %q", n, buf.String())
		}
	})
	t.Run("Unscoped and ViaParent are not recorded", func(t *testing.T) {
		buf.Reset()
		tenantkit.Unscoped(db).Exec("UPDATE invoices SET name = name WHERE id = 1")
		tenantkit.ViaParent(db).Raw("SELECT name FROM invoices").Scan(&ns)
		if buf.Len() != 0 {
			t.Fatalf("unexpected log: %q", buf.String())
		}
	})
}

func TestAuditAndBackfillAddNoRawRecords(t *testing.T) {
	db := open(t, tenantkit.ModeOn)
	un := tenantkit.Unscoped(db)
	if err := un.Migrator().DropTable(&NoteLine{}); err != nil {
		t.Fatal(err)
	}
	un.Exec("CREATE TABLE note_lines (id INT AUTO_INCREMENT PRIMARY KEY, invoice_id INT)")
	un.Exec("INSERT INTO note_lines (invoice_id) VALUES (1), (3)")
	buf := captureLog(t)

	specs := []tenantkit.ChildTable{{Table: "note_lines", Parent: "invoices", On: "p.id = c.invoice_id", Model: &NoteLine{}}}
	if err := tenantkit.BackfillFromParent(db, specs); err != nil {
		t.Fatal(err)
	}
	if _, err := tenantkit.TablesMissingTenantColumn(db); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "raw SQL is not tenant-scoped") {
		t.Fatalf("audit/backfill produced raw records: %q", buf.String())
	}
}

func TestRegisterTwiceIsHarmless(t *testing.T) {
	db := open(t, tenantkit.ModeOn)
	// gorm only warns about a duplicated callback name (and runs the latest one); it neither errors
	// nor panics, so a second Register must succeed and enforcement must stay correct.
	if err := tenantkit.Register(db, tenantkit.ModeOn); err != nil {
		t.Fatalf("second Register: %v", err)
	}
	var rows []Invoice
	if err := db.Model(&Invoice{}).Scopes(tenantkit.Scope(A)).Scan(&rows).Error; err != nil || len(rows) != 2 {
		t.Fatalf("scoped Scan rows=%v err=%v", names(rows), err)
	}
	if err := db.Model(&Invoice{}).Scan(&rows).Error; !errors.Is(err, tenantkit.ErrTenantRequired) {
		t.Fatalf("unscoped Scan err=%v", err)
	}
}

func TestModeOffRegistersNoRowOrRawCallbacks(t *testing.T) {
	db := open(t, tenantkit.ModeOff)
	if db.Callback().Row().Get("tenantkit:row") != nil || db.Callback().Raw().Get("tenantkit:raw") != nil {
		t.Fatal("off mode registered a row/raw callback")
	}
}
