package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
)

func TestCatalogueSchemaRegistry(t *testing.T) {
	const want = "3238519eb24538e1a13e8c016060c10cbd8ddb7b6fa17c7aff97b6f0b03d139b"
	ctx := context.Background()
	got, err := buildExpectedSchemaDigest(ctx, catalogueVersion)
	catMust(t, err)
	if got != want {
		t.Fatalf("canonical schema identity changed: %s", got)
	}
	r, _, _ := syntheticArchive(t)
	catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
		got, err := schemaDigest(ctx, q)
		if err != nil || got != want {
			t.Fatalf("initialized schema differs: %s %v", got, err)
		}
		return nil
	}))
	catMust(t, r.catalogue.fullIntegrity(ctx))
	for _, version := range []int{-1, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, catalogueVersion + 1} {
		if _, err := buildExpectedSchemaDigest(ctx, version); !errors.Is(err, errCatalogue) {
			t.Fatalf("unsupported schema %d: %v", version, err)
		}
		if err := applyCatalogueSchema(ctx, nil, version); !errors.Is(err, errCatalogue) {
			t.Fatalf("unsupported initialization %d: %v", version, err)
		}
		if _, err := catalogueUpgradeBackupName(version, version+1); !errors.Is(err, errUpgradeSchema) {
			t.Fatalf("invalid upgrade source %d: %v", version, err)
		}
	}
	name, err := catalogueUpgradeBackupName(catalogueVersion, catalogueVersion+1)
	catMust(t, err)
	if name != fmt.Sprintf("catalogue-v%d-to-v%d", catalogueVersion, catalogueVersion+1) {
		t.Fatal(name)
	}
}

func TestAcquisitionPolicySQLConstraints(t *testing.T) {
	ctx := context.Background()
	r, _, _ := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	// Exercise the actual SQL constraints, not only management validation.
	const rule = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO acquisition_rules VALUES(?,?,0,'synthetic')`, rule, testPodcastID)
		return e
	}))
	for _, statement := range []string{
		`UPDATE podcasts SET retired=1`,
		`UPDATE podcasts SET strict_metadata=2`,
		`UPDATE podcasts SET download_after=1`,
		`INSERT INTO acquisition_rules VALUES('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','00000000000000000000000000000001',0,'duplicate position')`,
		`INSERT INTO acquisition_rules VALUES('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','00000000000000000000000000000001',32,'out of bounds')`,
		`INSERT INTO acquisition_rules VALUES('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','ffffffffffffffffffffffffffffffff',0,'orphan')`,
		`INSERT INTO acquisition_rules VALUES('invalid','00000000000000000000000000000001',1,'invalid identifier')`,
		`UPDATE acquisition_rules SET pattern=''`,
	} {
		catMust(t, r.catalogue.read(ctx, func(conn *sql.Conn) error {
			tx, e := conn.BeginTx(ctx, nil)
			if e != nil {
				return e
			}
			defer tx.Rollback()
			if _, e = tx.ExecContext(ctx, statement); e == nil {
				t.Errorf("SQL accepted %s", statement)
			}
			return nil
		}))
	}
	catalogueCount(t, r.catalogue, "acquisition_rules", 1)
}
