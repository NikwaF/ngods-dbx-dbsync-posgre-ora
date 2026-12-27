package ddl

import (
	"strings"
	"testing"
)

func pathOf(r ObjectRef, clashes map[string]string) string {
	return AddPathSuffix(RelativePath(r, "", false, false, true), clashes[r.Key()])
}

func clashesOf(refs ...ObjectRef) map[string]string {
	return PathClashes(func(visit func(ObjectRef)) {
		for _, r := range refs {
			visit(r)
		}
	})
}

func TestTriggerPaths(t *testing.T) {
	pg := ObjectRef{Schema: "app", Type: TypeTrigger, Name: "trg_audit", Signature: "Orders"}
	if got := pathOf(pg, nil); got != "app/triggers/orders__trg_audit.sql" {
		t.Fatal(got)
	}
	ora := ObjectRef{Schema: "HR", Type: TypeTrigger, Name: "TRG_AUDIT"}
	if got := RelativePath(ora, "", false, false, false); got != "HR/triggers/TRG_AUDIT.sql" {
		t.Fatal(got)
	}
	if pg.LegacyTriggerKey() != "app/triggers/trg_audit" || pg.Key() == pg.LegacyTriggerKey() {
		t.Fatalf("keys: %s %s", pg.Key(), pg.LegacyTriggerKey())
	}
}

func TestPathClashes(t *testing.T) {
	ref := func(typ ObjectType, name, sig string) ObjectRef {
		return ObjectRef{Database: "db", Schema: "app", Type: typ, Name: name, Signature: sig}
	}
	lower, upper, other := ref(TypeTable, "users", ""), ref(TypeTable, "Users", ""), ref(TypeTable, "USERS", "")

	// A name is only marked when it really clashes, within the same type.
	if c := clashesOf(upper, ref(TypeTable, "orders", ""), ref(TypeView, "users", "")); len(c) != 0 {
		t.Fatalf("no clash expected, got %v", c)
	}
	c := clashesOf(lower, upper)
	if r := clashesOf(upper, lower); r[upper.Key()] != c[upper.Key()] || r[lower.Key()] != "" {
		t.Fatalf("result depends on order: %v %v", c, r)
	}
	if got := pathOf(lower, c); got != "app/tables/users.sql" {
		t.Fatal(got)
	}
	got := pathOf(upper, c)
	base := strings.TrimSuffix(strings.TrimPrefix(got, "app/tables/"), ".sql")
	if !reClashSuffix.MatchString(base) || TrimPathSuffix(base) != "users" {
		t.Fatal(got)
	}

	for name, group := range map[string][]ObjectRef{
		"all uppercase":     {upper, other},
		"three members":     {lower, upper, other},
		"trigger underline": {ref(TypeTrigger, "c", "a__b"), ref(TypeTrigger, "b__c", "a")},
		"trigger edge":      {ref(TypeTrigger, "b", "a_"), ref(TypeTrigger, "_b", "a")},
		"trigger table":     {ref(TypeTrigger, "t", "Users"), ref(TypeTrigger, "t", "users")},
		"routines":          {ref(TypeFunction, "f", "a integer"), ref(TypeFunction, "F", "a integer")},
		"invalid chars":     {ref(TypeView, "a?b", ""), ref(TypeView, "a_b", "")},
	} {
		c := clashesOf(group...)
		seen := map[string]bool{}
		for _, r := range group {
			seen[pathOf(r, c)] = true
		}
		if len(c) != len(group) || len(seen) != len(group) {
			t.Errorf("%s: paths %v, clashes %v", name, seen, c)
		}
	}
	if c := clashesOf(ref(TypeFunction, "f", "a integer"), ref(TypeFunction, "F", "a text")); len(c) != 0 {
		t.Fatalf("overloads already have different files, got %v", c)
	}
}

func TestParsePGTrigger(t *testing.T) {
	for sql, want := range map[string][3]string{
		"CREATE TRIGGER trg BEFORE INSERT OR UPDATE OF a, b ON app.orders FOR EACH ROW EXECUTE FUNCTION f()": {"trg", "app", "orders"},
		"create or replace trigger Trg\n  after delete\n  on Orders for each row execute procedure f()":      {"trg", "", "orders"},
		`CREATE CONSTRAINT TRIGGER "My ON trg" AFTER INSERT ON "App"."Order ""x""" DEFERRABLE`:               {"My ON trg", "App", `Order "x"`},
		"/* on x */ CREATE TRIGGER t -- on y\n INSTEAD OF INSERT ON v EXECUTE FUNCTION f()":                  {"t", "", "v"},
		"DROP TRIGGER IF EXISTS trg ON app.orders CASCADE;":                                                  {"trg", "app", "orders"},
		"DROP TRIGGER trg ON orders;":                 {"trg", "", "orders"},
		"ALTER TRIGGER trg ON orders RENAME TO trg2":  {"trg", "", "orders"},
		"COMMENT ON TRIGGER trg ON app.orders IS 'x'": {"trg", "app", "orders"},
		`CREATE TRIGGER t BEFORE UPDATE OF "on" ON tbl FOR EACH ROW WHEN (old.on_hand IS DISTINCT FROM 1) EXECUTE f`: {"t", "", "tbl"},
	} {
		name, schema, table, ok := ParsePGTrigger(sql)
		if got := [3]string{name, schema, table}; !ok || got != want {
			t.Errorf("%s\n got %q ok=%v, want %q", sql, got, ok, want)
		}
	}
	p := ParseDDLStatement("DROP TRIGGER trg ON sales.orders", "public")
	p.ResolvePGTrigger("DROP TRIGGER trg ON sales.orders")
	if r := p.Ref("db"); r.Key() != "db.sales/triggers/trg(orders)" || p.NeedsSchemaReconcile {
		t.Fatalf("%+v", p)
	}
}
