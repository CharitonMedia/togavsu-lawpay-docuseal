package lawpaydocuseal

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// Deleting a core record the module's rows point at fails, and the error names the
// module table (ON DELETE RESTRICT).
func TestPGRestrictForeignKeys(t *testing.T) {
	e := newEnv(t)
	e.sent()
	_, err := e.db.Exec(`DELETE FROM core.matters WHERE id = $1`, e.matter.ID)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "23503" || !strings.Contains(pe.Detail+pe.Message, "signings") {
		t.Fatalf("delete: %v", err)
	}
}

// Every foreign key to a core table is ON DELETE RESTRICT, and the published views exist.
func TestPGMigrationsShape(t *testing.T) {
	e := newEnv(t)
	rows, err := e.db.Query(`SELECT c.conname, c.confdeltype, n.nspname FROM pg_constraint c
		JOIN pg_class t ON t.oid = c.confrelid JOIN pg_namespace n ON n.oid = t.relnamespace
		WHERE c.contype = 'f' AND c.conrelid::regclass::text NOT LIKE 'core.%' AND c.connamespace = (SELECT oid FROM pg_namespace WHERE nspname = current_schema())`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	core := 0
	for rows.Next() {
		var name, del, ns string
		if err := rows.Scan(&name, &del, &ns); err != nil {
			t.Fatal(err)
		}
		if del != "r" {
			t.Errorf("%s: on delete %s, want restrict", name, del)
		}
		if ns == "core" {
			core++
		}
	}
	if core == 0 {
		t.Fatal("no foreign keys to core found")
	}
	// 0006 holds back the fee agreement keys 0004 adds: the core doesn't write
	// core.fee_agreements, so they would refuse every draft.
	for _, k := range []string{"agreement_details_fee_agreement_id_fkey", "signings_fee_agreement_id_fkey"} {
		if n := e.count(`SELECT count(*) FROM pg_constraint WHERE conname = $1 AND connamespace = (SELECT oid FROM pg_namespace WHERE nspname = current_schema())`, k); n != 0 {
			t.Errorf("foreign key %s is still there", k)
		}
	}
	if n := e.count(`SELECT count(*) FROM information_schema.views WHERE table_schema = current_schema() AND table_name = 'signature_requests'`); n != 1 {
		t.Error("view signature_requests missing")
	}
}

// Migration 0007 drops the payment half: its tables, its views and the payment columns
// of exceptions, and keeps the signing records and one open exception per signing kind.
func TestPGDropPayments(t *testing.T) {
	e := newEnv(t)
	for _, tbl := range []string{"lawpay_charges", "lawpay_refunds", "lawpay_webhook_receipts", "processor_grants", "module_state",
		"payable_invoices", "matter_deposits", "invoice_payability", "matter_payability"} {
		if n := e.count(`SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1`, tbl); n != 0 {
			t.Errorf("%s is still there", tbl)
		}
	}
	for _, col := range []string{"charge_id", "refund_id"} {
		if n := e.count(`SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'exceptions' AND column_name = $1`, col); n != 0 {
			t.Errorf("exceptions.%s is still there", col)
		}
	}
	for _, tbl := range []string{"signings", "agreement_details", "docuseal_webhook_receipts", "exceptions", "received_events"} {
		if n := e.count(`SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1`, tbl); n != 1 {
			t.Errorf("%s is gone", tbl)
		}
	}
	if n := e.count(`SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'exceptions_one_open_signing'`); n != 1 {
		t.Fatal("exceptions_one_open_signing missing")
	}
	ins := `INSERT INTO exceptions (id, kind, signing_id, transaction_id, detail, status, created_at) VALUES ($1, 'signed_pdf_failed', 's1', '', 'x', 'open', now())`
	if _, err := e.db.Exec(ins, "e1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(ins, "e2"); err == nil {
		t.Fatal("a second open exception for the same signing was stored")
	}
}

var statementRe = regexp.MustCompile(`(?s)^((CREATE TABLE|CREATE INDEX|CREATE UNIQUE INDEX|CREATE VIEW|ALTER TABLE \w+ ADD CONSTRAINT \w+\s+FOREIGN KEY)\s|(ALTER TABLE \w+ DROP (CONSTRAINT|COLUMN) IF EXISTS|DROP (TABLE|VIEW|INDEX) IF EXISTS) \w+$|` +
	`ALTER TABLE \w+ ADD COLUMN \w+ [A-Z]+ NOT NULL DEFAULT (?:\w+|'')$|ALTER TABLE \w+ ALTER COLUMN \w+ TYPE [A-Z]+\s+USING \([^;]*\)$)`)

// addColumnRe and usingRe name the table and column of an ADD COLUMN and of an ALTER
// COLUMN ... USING.
var (
	addColumnRe = regexp.MustCompile(`^ALTER TABLE (\w+) ADD COLUMN (\w+) `)
	usingRe     = regexp.MustCompile(`^ALTER TABLE (\w+) ALTER COLUMN (\w+) TYPE `)
)

// migrationProblems checks one migration file's statements and gives each one not
// allowed. An ALTER COLUMN ... USING may fill only a column an ADD COLUMN added earlier
// in the same file, never one on signings: rewriting an existing column's rows is a
// row write by another name. No ADD COLUMN on signings either: the rule allows no
// ALTER of signings. Names are compared in lower case, as Postgres folds them.
func migrationProblems(name, text string) []string {
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "--") {
			lines = append(lines, l)
		}
	}
	var out []string
	added := map[string]bool{}
	for _, stmt := range strings.Split(strings.Join(lines, "\n"), ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if !statementRe.MatchString(stmt) {
			out = append(out, fmt.Sprintf("%s: statement not allowed: %.60s", name, stmt))
			continue
		}
		// Postgres folds unquoted names to lower case, so Signings is signings.
		if m := addColumnRe.FindStringSubmatch(stmt); m != nil {
			tbl, col := strings.ToLower(m[1]), strings.ToLower(m[2])
			if tbl == "signings" {
				out = append(out, fmt.Sprintf("%s: no ADD COLUMN on signings: %.60s", name, stmt))
			}
			added[tbl+"."+col] = true
		}
		if m := usingRe.FindStringSubmatch(stmt); m != nil {
			tbl, col := strings.ToLower(m[1]), strings.ToLower(m[2])
			if tbl == "signings" || !added[tbl+"."+col] {
				out = append(out, fmt.Sprintf("%s: USING may fill only a column this file added, never on signings: %.60s", name, stmt))
			}
		}
		if strings.Contains(stmt, "REFERENCES core.") && strings.Count(stmt, "REFERENCES") != strings.Count(stmt, "ON DELETE RESTRICT") {
			out = append(out, fmt.Sprintf("%s: a foreign key without ON DELETE RESTRICT in %.60s", name, stmt))
		}
	}
	return out
}

// Migrations hold only CREATE TABLE, INDEX and VIEW statements, the foreign keys to
// core records that wait on a core item, added in their own trailing migration
// (package/pending.yaml), the drop of such a key the core can't back yet, the plain
// drops (no CASCADE, no row writes) that take the payment half out in 0007, and a
// column with a plain default that a USING clause fills from each row's own columns
// (0010's mark on signers; the core's install check refuses INSERT and UPDATE). The
// USING clause is allowed only on a column the same file added.
func TestMigrationsOnlyCreate(t *testing.T) {
	files, err := Files()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for name, b := range files {
		if !strings.HasPrefix(name, "migrations/") {
			continue
		}
		n++
		for _, p := range migrationProblems(name, string(b)) {
			t.Error(p)
		}
	}
	if n == 0 {
		t.Fatal("no migrations")
	}
}

// The checker refuses a USING clause that rewrites an existing column, one that fills a
// column added in another file or later in the same file, any on signings in any case,
// and an ADD COLUMN on signings.
func TestMigrationCheckerRefusesUsing(t *testing.T) {
	good := "ALTER TABLE signers ADD COLUMN mark BOOLEAN NOT NULL DEFAULT false;\n" +
		"ALTER TABLE signers ALTER COLUMN mark TYPE BOOLEAN USING (status = 'sent');"
	if p := migrationProblems("good.sql", good); len(p) != 0 {
		t.Fatalf("a USING on a column the file added: %v", p)
	}
	mixed := "ALTER TABLE Signers ADD COLUMN Mark BOOLEAN NOT NULL DEFAULT false;\n" +
		"ALTER TABLE signers ALTER COLUMN mark TYPE BOOLEAN USING (status = 'sent');"
	if p := migrationProblems("mixed.sql", mixed); len(p) != 0 {
		t.Fatalf("a USING on a column the file added in another case: %v", p)
	}
	for name, text := range map[string]string{
		"existing column": "ALTER TABLE signers ALTER COLUMN status TYPE TEXT USING ('signed');",
		"other table":     "ALTER TABLE signers ADD COLUMN mark BOOLEAN NOT NULL DEFAULT false;\nALTER TABLE signer_deliveries ALTER COLUMN mark TYPE BOOLEAN USING (true);",
		"added after":     "ALTER TABLE signers ALTER COLUMN mark TYPE BOOLEAN USING (true);\nALTER TABLE signers ADD COLUMN mark BOOLEAN NOT NULL DEFAULT false;",
		"signings":        "ALTER TABLE signings ADD COLUMN mark BOOLEAN NOT NULL DEFAULT false;\nALTER TABLE signings ALTER COLUMN mark TYPE BOOLEAN USING (true);",
		"signings column": "ALTER TABLE signings ALTER COLUMN state TYPE TEXT USING ('executed');",
		"mixed-case":      "ALTER TABLE Signings ADD COLUMN mark BOOLEAN NOT NULL DEFAULT false;\nALTER TABLE Signings ALTER COLUMN mark TYPE BOOLEAN USING (true);",
		"mixed-case only": "ALTER TABLE SIGNINGS ALTER COLUMN State TYPE TEXT USING ('executed');",
		"add on signings": "ALTER TABLE signings ADD COLUMN mark BOOLEAN NOT NULL DEFAULT false;",
		"add mixed-case":  "ALTER TABLE Signings ADD COLUMN mark BOOLEAN NOT NULL DEFAULT false;",
	} {
		if p := migrationProblems(name+".sql", text); len(p) == 0 {
			t.Errorf("%s: the checker let it through", name)
		}
	}
	// A column added in one file doesn't open a USING in the next.
	_ = migrationProblems("first.sql", "ALTER TABLE signers ADD COLUMN mark BOOLEAN NOT NULL DEFAULT false;")
	if p := migrationProblems("second.sql", "ALTER TABLE signers ALTER COLUMN mark TYPE BOOLEAN USING (true);"); len(p) == 0 {
		t.Error("a USING on a column another file added was let through")
	}
}
