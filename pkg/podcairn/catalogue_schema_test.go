package podcairn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
)

func TestCatalogueSchemaRegistry(t *testing.T) {
	const want = "d1115c1063642fe40ea188ac01af11dbc5978ccf1b149477c5d5e75abe7caa67"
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
	for _, version := range []int{-1, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, catalogueVersion + 1} {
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
