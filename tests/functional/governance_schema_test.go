package functional

// GDPR erase and schema branches (SDK-21, 22).

import (
	"errors"
	"strings"
	"testing"
	"time"

	relata "github.com/relatadb/sdk-go/v3/relata"
)

// SDK-21 GDPR erase: the subject is a detectable identifier (email), not _pk.
func TestSDK21_GDPRErase(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)
	ty := "Person" + typeName(t)
	email := "gdpr-" + runID + "@x.io"
	syncIngest(t, c, ty, []map[string]any{{"_pk": "p1", "id": "p1", "email": email, "name": "Erin"}})
	waitOracle(t, "SELECT _pk FROM "+ty, 1)

	g := relata.NewGovernanceClient(c)
	er, err := g.Erase(ctx, email, &relata.EraseOptions{Reason: "sdk functional SDK-21"})
	var re *relata.RelataError
	if errors.As(err, &re) && (re.StatusCode == 401 || re.StatusCode == 403) {
		t.Fatalf("data key refused for erase (pin the required role in the server step): %v", err)
	}
	must(t, err, "erase")
	op := str(er["operation_id"])
	if op == "" || op == "<nil>" {
		t.Fatalf("erase returned no operation_id: %v", er)
	}

	pending := map[string]bool{"": true, "pending": true, "queued": true, "running": true, "in_progress": true, "accepted": true}
	st := waitFor(30*time.Second, func() map[string]any {
		s, err := g.DeletionStatus(ctx, op)
		must(t, err, "deletion status")
		return s
	}, func(s map[string]any) bool { return !pending[strings.ToLower(str(s["status"]))] })
	state := strings.ToLower(str(st["status"]))
	if pending[state] || strings.Contains(state, "fail") {
		t.Fatalf("deletion %s did not reach a successful terminal state: %v", op, st)
	}
	if rows := waitFor(15*time.Second, func() []map[string]any { return oracleQuery(t, "SELECT _pk FROM "+ty) },
		func(r []map[string]any) bool { return len(r) == 0 }); len(rows) != 0 {
		t.Fatalf("oracle still finds the erased subject's rows: %v", rows)
	}

	if receipt, ok := er["receipt"].(map[string]any); ok {
		v, err := g.VerifyReceipt(ctx, receipt)
		must(t, err, "verify receipt")
		if v["verified"] != true {
			t.Fatalf("the server's own receipt does not verify: %v", v)
		}
	} else {
		t.Logf("erase response carries no receipt object (pin on first run): %v", er)
	}

	t.Run("sql_erase_subject", func(t *testing.T) {
		sty := ty + "Sql"
		semail := "gdpr-sql-" + runID + "@x.io"
		syncIngest(t, c, sty, []map[string]any{{"_pk": "s1", "id": "s1", "email": semail}})
		waitOracle(t, "SELECT _pk FROM "+sty, 1)
		out, err := c.EraseSubject(ctx, purpose, semail, "sdk functional SDK-21 sql")
		must(t, err, "ERASE SUBJECT")
		if out["logical_erasure_complete"] != true {
			t.Errorf("sql erase result: %v", out)
		}
		if rows := waitFor(15*time.Second, func() []map[string]any { return oracleQuery(t, "SELECT _pk FROM "+sty) },
			func(r []map[string]any) bool { return len(r) == 0 }); len(rows) != 0 {
			t.Fatalf("oracle still finds the SQL-erased subject's rows: %v", rows)
		}
	})
}

// SDK-22 schema branch create/delete (schema-admin key; the data key's 403 is SDK-02b).
func TestSDK22_SchemaBranches(t *testing.T) {
	needSchemaAdmin(t)
	sa := schemaAdminClient(t)
	ctx := ctxT(t)
	name := "b" + runID

	_, err := sa.CreateSchemaBranch(ctx, name, "main")
	must(t, err, "create branch")
	_, err = sa.DeleteSchemaBranch(ctx, name)
	must(t, err, "delete branch")
	_, err = sa.DeleteSchemaBranch(ctx, name)
	var re *relata.RelataError
	if !errors.Is(err, relata.ErrNotFound) || !errors.As(err, &re) || re.StatusCode != 404 {
		t.Fatalf("second delete: want ErrNotFound 404, got %T %v", err, err)
	}
}
